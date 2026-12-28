package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
)

// testDB makes an empty database for one test and runs sql in it.
func testDB(t *testing.T, sql string) *pgx.Conn {
	t.Helper()
	server := os.Getenv("ROWLAW_TEST_DB")
	if server == "" {
		t.Skip("ROWLAW_TEST_DB is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, admin, "DROP DATABASE IF EXISTS rowlaw_cmd WITH (FORCE)")
	exec(t, admin, "CREATE DATABASE rowlaw_cmd")
	cfg := admin.Config().Copy()
	cfg.Database = "rowlaw_cmd"
	db, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close(ctx)
		admin.Exec(ctx, "DROP DATABASE rowlaw_cmd WITH (FORCE)")
		admin.Close(ctx)
	})
	exec(t, db, sql)
	return db
}

func exec(t *testing.T, db *pgx.Conn, sql string) {
	t.Helper()
	if _, err := db.PgConn().Exec(context.Background(), sql).ReadAll(); err != nil {
		t.Fatal(err)
	}
}

const products = "CREATE TABLE products (id int PRIMARY KEY, price int); INSERT INTO products SELECT i, i FROM generate_series(1, 50) i"

func TestLearnThenCheck(t *testing.T) {
	ctx := context.Background()
	db := testDB(t, products)
	path := filepath.Join(t.TempDir(), "rules.yaml")
	if err := learn(ctx, db, path); err != nil {
		t.Fatal(err)
	}
	if err := learn(ctx, db, path); err == nil {
		t.Error("learn replaced a rules file that was already there")
	}
	if err := check(ctx, db, path); err != nil {
		t.Errorf("check right after learn: %v", err)
	}
	exec(t, db, "UPDATE products SET price = -5 WHERE id = 7")
	if err := check(ctx, db, path); !errors.Is(err, errBroken) {
		t.Errorf("err = %v, want errBroken", err)
	}
}
