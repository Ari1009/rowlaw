package rowlaw

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// DB is what rowlaw needs from a connection. *pgx.Conn and *pgxpool.Pool both
// have it.
type DB interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Broken is a rule that some rows do not follow.
type Broken struct {
	Rule  Rule
	Count int64
}

// Check returns the rules that are broken. It never changes the database.
func (rs Rules) Check(ctx context.Context, db DB) ([]Broken, error) {
	var broken []Broken
	err := readOnly(ctx, db, func(tx pgx.Tx) error {
		for _, r := range rs {
			var n int64
			if err := tx.QueryRow(ctx, r.countBroken()).Scan(&n); err != nil {
				return fmt.Errorf("rule %q: %w", r.Name, err)
			}
			if n > 0 {
				broken = append(broken, Broken{r, n})
			}
		}
		return nil
	})
	return broken, err
}

func (r Rule) countBroken() string {
	q := "SELECT count(*) FROM " + r.Table + " WHERE (" + r.Must + ") IS FALSE"
	if r.When != "" {
		q += " AND (" + r.When + ")"
	}
	return q
}

// readOnly runs f on one snapshot of the database, so that every query sees
// the same rows even while others are writing.
func readOnly(ctx context.Context, db DB, f func(pgx.Tx) error) error {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	return f(tx)
}
