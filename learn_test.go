package rowlaw

import (
	"context"
	"strings"
	"testing"
)

// hidden are the rules testdata/shop.sql follows without telling anyone.
var hidden = []string{
	"customers: no two rows have the same email",
	"customers: always filled in: email",
	"products: price is above zero",
	"products: stock is never negative",
	"orders: status is cancelled, delivered, paid, pending or shipped",
	"orders: customer_id is a row in customers",
	"orders: for every row, it has a row in order_items",
	"order_items: order_id is a row in orders",
	"order_items: line_total is quantity times unit_price",
	"orders: total is the sum of line_total in order_items",
	"orders: it has a row in payments exactly when status is delivered, paid or shipped",
	"payments: amount is the total of its row in orders",
	"payments: no two rows have the same order_id",
	"orders: shipped_at is set exactly when status is delivered or shipped",
	"orders: placed_at is never after shipped_at",
}

func TestLearnFindsHiddenRules(t *testing.T) {
	db := testDB(t, "shop.sql")
	rules, err := Learn(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, r := range rules {
		said = append(said, r.Table+": "+r.Says)
	}
	all := strings.Join(said, "\n") + "\n"
	for _, h := range hidden {
		if !strings.Contains(all, h) {
			t.Errorf("not found: %s", h)
		}
	}
	if t.Failed() {
		t.Log("found:\n" + all)
	}

	broken, err := rules.Check(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range broken {
		t.Errorf("learned a rule that does not hold: %s: %s (%d rows)", b.Rule.Table, b.Rule.Says, b.Count)
	}
}

func TestLearnIgnoresWhatTheSchemaEnforces(t *testing.T) {
	db := testDB(t, "shop.sql")
	run(t, db, `ALTER TABLE customers ALTER email SET NOT NULL, ADD UNIQUE (email);
		ALTER TABLE orders ADD FOREIGN KEY (customer_id) REFERENCES customers`)
	rules, err := Learn(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if r.Name == "customers-email-unique" || r.Name == "orders-customer-id-exists" ||
			r.Name == "customers-filled-in" && strings.Contains(r.Must, "email") {
			t.Errorf("the schema already says this: %s: %s", r.Table, r.Says)
		}
	}
}

func TestLearnBigNumbers(t *testing.T) {
	db := testDB(t, "shop.sql")
	run(t, db, `CREATE TABLE tracks (id int PRIMARY KEY, bytes int, millis int, plays int);
		INSERT INTO tracks SELECT i, 2000000000 + i, 1900000000 + i * 7 % 50, i % 9 FROM generate_series(1, 100) i`)
	if _, err := Learn(context.Background(), db); err != nil {
		t.Fatal(err)
	}
}
