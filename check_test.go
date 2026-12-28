package rowlaw

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var paid = Rule{
	Name: "paid-orders-have-a-payment", Says: "a paid order has a payment", Table: "orders",
	When: "status = 'paid'", Must: "EXISTS (SELECT 1 FROM payments p WHERE p.order_id = orders.id)",
}

func TestCheck(t *testing.T) {
	db := testDB(t, "shop.sql")
	rules := Rules{paid, {Name: "stock", Table: "products", Must: "stock >= 0"}}
	check := func(want map[string]int64) {
		t.Helper()
		broken, err := rules.Check(context.Background(), db)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]int64{}
		for _, b := range broken {
			got[b.Rule.Name] = b.Count
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("broken = %v, want %v", got, want)
		}
	}
	check(map[string]int64{})
	run(t, db, "UPDATE products SET stock = NULL WHERE id = 1")
	check(map[string]int64{})
	run(t, db, "UPDATE products SET stock = -1 WHERE id IN (2, 3)")
	run(t, db, "UPDATE orders SET status = 'paid' WHERE id = (SELECT min(id) FROM orders WHERE status = 'pending')")
	check(map[string]int64{"stock": 2, paid.Name: 1})
}

func TestCheckCannotWrite(t *testing.T) {
	db := testDB(t, "shop.sql")
	run(t, db, "CREATE FUNCTION wipe() RETURNS boolean LANGUAGE sql AS 'DELETE FROM payments; SELECT true'")
	_, err := Rules{{Name: "sneaky", Table: "orders", Must: "wipe()"}}.Check(context.Background(), db)
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("err = %v, want a read-only error", err)
	}
}

func TestRulesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.yaml")
	want := Rules{paid}
	if err := want.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRules(path)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	for _, bad := range []string{
		"rules: [{table: a, must: b}]",
		"rules: [{name: a, table: b}]",
		"rules: [{name: a, table: b, must: c}, {name: a, table: b, must: c}]",
		"rules: [{name: a, table: b, must: c, wehn: d}]",
	} {
		os.WriteFile(path, []byte(bad), 0o644)
		if _, err := LoadRules(path); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
