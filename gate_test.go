package rowlaw

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func testGate(t *testing.T) (*Gate, *pgx.Conn) {
	db := testDB(t, "shop.sql")
	return &Gate{DB: db.Config(), Rules: Rules{paid, {Name: "stock", Table: "products", Must: "stock >= 0"}}}, db
}

func count(t *testing.T, db *pgx.Conn, sql string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGateChange(t *testing.T) {
	g, db := testGate(t)
	ctx := context.Background()
	change := func(agreed *Change, sql ...string) *Change {
		t.Helper()
		c, err := g.Change(ctx, sql, agreed)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	const id = "(SELECT min(id) FROM orders WHERE status = 'pending')"
	const pay = "UPDATE orders SET status = 'paid' WHERE id = " + id

	if c := change(nil, "UPDATE products SET stock = 7 WHERE id = 1 RETURNING stock"); !c.Saved || *c.Results[0].Rows[0][0] != "7" || c.Rows() != 1 {
		t.Errorf("a harmless change: %+v", c)
	}
	first := count(t, db, "SELECT "+id)
	c := change(nil, pay)
	if c.Saved || len(c.Broken) != 1 || c.Broken[0].Rule.Name != paid.Name || count(t, db, "SELECT "+id) != first {
		t.Fatalf("paid without a payment: %+v", c)
	}
	// Two statements that are only right together.
	if c := change(nil, "INSERT INTO payments SELECT 999999, "+id+", 1, 'upi', now()", pay); !c.Saved {
		t.Errorf("paid with a payment: %+v", c)
	}
	// Agreeing covers this much harm and no more.
	if c := change(c, "UPDATE orders SET status = 'paid' WHERE status = 'pending'"); c.Saved {
		t.Error("saved more than was agreed to")
	}
	if c := change(c, "UPDATE products SET stock = -1 WHERE id = 1"); c.Saved {
		t.Error("saved a change that breaks another rule")
	}
	if c := change(c, pay); !c.Saved {
		t.Errorf("an agreed change was not saved: %+v", c)
	}
	// The rule is broken by one row now. That is not the next change's fault.
	if c := change(nil, "UPDATE products SET stock = 8 WHERE id = 1"); !c.Saved {
		t.Errorf("blamed for an old problem: %+v", c)
	}
	if c := change(nil, pay); c.Saved || c.Broken[0].Before != 1 || c.Broken[0].Count != 2 {
		t.Errorf("one more broken row: %+v", c)
	}
}

func TestGateMaxRows(t *testing.T) {
	g, db := testGate(t)
	g.MaxRows = 10
	ctx := context.Background()
	run(t, db, `CREATE TABLE notes (customer_id bigint REFERENCES customers ON DELETE CASCADE);
		INSERT INTO notes SELECT 1 FROM generate_series(1, 20)`)
	c, err := g.Change(ctx, []string{"DELETE FROM customers WHERE id = 1"}, nil)
	if err != nil || c.Saved || !c.TooMany || c.Rows() != 21 {
		t.Fatalf("cascades were not counted: %+v, %v", c, err)
	}
	if c, err = g.Change(ctx, []string{"DELETE FROM customers WHERE id = 1"}, c); err != nil || !c.Saved {
		t.Errorf("an agreed change was not saved: %+v, %v", c, err)
	}
}

// TestGateHolds tries to get a bad row past the gate.
func TestGateHolds(t *testing.T) {
	g, db := testGate(t)
	ctx := context.Background()
	run(t, db, `CREATE SCHEMA decoy; CREATE TABLE decoy.products (stock int);
		CREATE TABLE late (id int);
		CREATE FUNCTION spoil() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN UPDATE public.products SET stock = -5 WHERE id = 5; RETURN NULL; END';
		CREATE CONSTRAINT TRIGGER spoil AFTER INSERT ON late DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION spoil();
		CREATE FUNCTION wipe() RETURNS boolean LANGUAGE sql AS 'DELETE FROM payments; SELECT true'`)
	const bad = "UPDATE products SET stock = -1 WHERE id = 5"
	for name, statements := range map[string][]string{
		"commit":            {bad, "COMMIT"},
		"commit after ;":    {bad + "; COMMIT"},
		"hidden commit":     {bad, "/* /* */ UPDATE */ COMMIT"},
		"other table":       {bad + " RETURNING set_config('search_path', 'decoy', false)"},
		"deferred trigger":  {"INSERT INTO late VALUES (1)"},
		"inside a query":    {"WITH x AS (" + bad + " RETURNING 1) SELECT * FROM x"},
		"drops the columns": {"ALTER TABLE products DROP COLUMN stock"},
	} {
		c, err := g.Change(ctx, statements, nil)
		if err == nil && c.Saved {
			t.Errorf("%s: saved", name)
		}
		if n := count(t, db, "SELECT count(*) FROM products WHERE stock < 0"); n != 0 {
			t.Fatalf("%s: a bad row got through", name)
		}
	}
	for _, sql := range []string{
		bad,
		"COPY products TO PROGRAM 'cat'",
		"SET TRANSACTION READ WRITE",
		"SELECT 1; " + bad,
		"SELECT wipe()",
		"EXPLAIN ANALYZE " + bad,
		"SELECT set_config('transaction_read_only', 'off', true)",
		"WITH x AS (" + bad + " RETURNING 1) SELECT * FROM x",
	} {
		if _, err := g.Query(ctx, sql); err == nil {
			t.Errorf("query ran: %s", sql)
		}
	}
	if count(t, db, "SELECT count(*) FROM products WHERE stock < 0") != 0 || count(t, db, "SELECT count(*) FROM payments") == 0 {
		t.Error("a query changed the data")
	}
}

func TestGateTogether(t *testing.T) {
	g, db := testGate(t)
	run(t, db, "CREATE TABLE doctors (id int PRIMARY KEY, on_call bool); INSERT INTO doctors VALUES (1, true), (2, true)")
	g.Rules = Rules{{Name: "someone", Table: "doctors", Must: "EXISTS (SELECT 1 FROM doctors d WHERE d.on_call)"}}
	// Each of these is fine alone. Together they leave nobody on call.
	var wg sync.WaitGroup
	for _, sql := range []string{"UPDATE doctors SET on_call = false WHERE id = 1 RETURNING pg_sleep(0.5)", "UPDATE doctors SET on_call = false WHERE id = 2 RETURNING pg_sleep(0.5)"} {
		wg.Go(func() { g.Change(context.Background(), []string{sql}, nil) })
	}
	wg.Wait()
	if count(t, db, "SELECT count(*) FROM doctors WHERE on_call") == 0 {
		t.Error("nobody is on call")
	}
}

func TestGateQuery(t *testing.T) {
	g, _ := testGate(t)
	ctx := context.Background()
	res, err := g.Query(ctx, "SELECT 1 AS a, NULL AS b")
	if err != nil || strings.Join(res.Columns, ",") != "a,b" || *res.Rows[0][0] != "1" || res.Rows[0][1] != nil || res.More {
		t.Errorf("%+v, %v", res, err)
	}
	start := time.Now()
	res, err = g.Query(ctx, "SELECT repeat('x', 100), generate_series(1, 1000000000)")
	if err != nil || len(res.Rows) != mostRows || !res.More || time.Since(start) > 10*time.Second {
		t.Errorf("%d rows, more = %v, %v, took %v", len(res.Rows), res.More, err, time.Since(start))
	}
	if _, err = g.Query(ctx, "SELECT repeat('x', 50000000)"); err == nil {
		t.Error("a 50 MB value was read")
	}
}
