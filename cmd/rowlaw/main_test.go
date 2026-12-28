package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestLearnThenCheck(t *testing.T) {
	server := os.Getenv("ROWLAW_TEST_DB")
	if server == "" {
		t.Skip("ROWLAW_TEST_DB is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	exec := func(db *pgx.Conn, sql string) {
		t.Helper()
		if _, err := db.PgConn().Exec(ctx, sql).ReadAll(); err != nil {
			t.Fatal(err)
		}
	}
	exec(admin, "DROP DATABASE IF EXISTS rowlaw_cmd WITH (FORCE)")
	exec(admin, "CREATE DATABASE rowlaw_cmd")
	defer admin.Exec(ctx, "DROP DATABASE rowlaw_cmd WITH (FORCE)")

	cfg := admin.Config().Copy()
	cfg.Database = "rowlaw_cmd"
	db, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	exec(db, "CREATE TABLE products (id int PRIMARY KEY, price int); INSERT INTO products SELECT i, i FROM generate_series(1, 50) i")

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
	exec(db, "UPDATE products SET price = -5 WHERE id = 7")
	if err := check(ctx, db, path); !errors.Is(err, errBroken) {
		t.Errorf("err = %v, want errBroken", err)
	}
}
