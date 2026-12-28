package rowlaw

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	mostRows    = 200       // rows given back by one statement
	mostBytes   = 100 << 10 // and their size
	mostMessage = 8 << 20   // the largest single row accepted from the server
	timeLimit   = time.Minute
)

// Gate runs SQL from someone you don't fully trust, such as an AI agent. Reads
// cannot write, and a change is saved only if it breaks no rule.
//
// Every call opens its own connection, so nothing an earlier call did to its
// session can affect a later one.
type Gate struct {
	DB    *pgx.ConnConfig
	Rules Rules
	// MaxRows is how many rows one change may touch before a person has to
	// agree, counting cascades and triggers. Zero means no limit.
	MaxRows int64
}

// Result is what one statement gave back. Values are in Postgres's text form,
// and nil is NULL.
type Result struct {
	Columns []string    `json:"columns,omitempty"`
	Rows    [][]*string `json:"rows,omitempty"`
	// More is set when there were more rows than are shown.
	More bool `json:"more,omitempty"`
}

// Touched counts the rows of one table that a change wrote to.
type Touched struct {
	Table                      string
	Inserted, Updated, Deleted int64
}

// Change is what a change did, or would have done if Saved is false.
type Change struct {
	Saved   bool
	Results []Result
	Touched []Touched
	// Broken lists the rules that more rows break than before.
	Broken []Broken
	// TooMany is set when the change touched more rows than the gate allows.
	TooMany bool
}

// Rows is how many rows the change touched.
func (c *Change) Rows() int64 {
	var n int64
	for _, t := range c.Touched {
		n += t.Inserted + t.Updated + t.Deleted
	}
	return n
}

// covers says whether agreeing to c also means agreeing to d.
func (c *Change) covers(d *Change) bool {
	if d.TooMany && (c == nil || !c.TooMany || d.Rows() > c.Rows()) {
		return false
	}
	for _, b := range d.Broken {
		if c == nil || !slices.ContainsFunc(c.Broken, func(a Broken) bool {
			return a.Rule.Name == b.Rule.Name && b.Count-b.Before <= a.Count-a.Before
		}) {
			return false
		}
	}
	return true
}

// Query runs one statement that only reads.
func (g *Gate) Query(ctx context.Context, sql string) (Result, error) {
	if err := startsWith(sql, "SELECT", "WITH", "TABLE", "VALUES", "SHOW", "EXPLAIN"); err != nil {
		return Result{}, err
	}
	var res Result
	err := g.connect(ctx, func(ctx context.Context, conn *pgx.Conn) error {
		return readOnly(ctx, conn, func(pgx.Tx) (err error) {
			res, err = exec(ctx, conn, sql, false)
			return err
		})
	})
	return res, err
}

// Change runs the statements in one transaction and saves them only if no rule
// is broken by more rows than before. Otherwise everything is undone.
//
// To save such a change anyway, call it again with the Change that a person
// agreed to. If it would now do more harm than that one, it is undone again.
func (g *Gate) Change(ctx context.Context, statements []string, agreed *Change) (*Change, error) {
	if len(statements) == 0 {
		return nil, errors.New("no statements")
	}
	// The list is short on purpose. It keeps out COMMIT, which would save the
	// change before the rules are checked, and anything that alters the schema.
	for _, sql := range statements {
		if err := startsWith(sql, "INSERT", "UPDATE", "DELETE", "MERGE", "WITH"); err != nil {
			return nil, err
		}
	}
	c := &Change{}
	err := g.connect(ctx, func(ctx context.Context, conn *pgx.Conn) error {
		// Serializable, so that two changes at the same time cannot break a
		// rule together that neither breaks alone.
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
		if err != nil {
			return err
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		var before string
		if err := tx.QueryRow(ctx, "SELECT pg_export_snapshot()").Scan(&before); err != nil {
			return err
		}
		for i, sql := range statements {
			res, err := exec(ctx, conn, sql, true)
			if err != nil {
				return fmt.Errorf("statement %d: %w", i+1, err)
			}
			c.Results = append(c.Results, res)
		}
		// Run what would otherwise wait for the commit, and undo any setting
		// the statements changed, so the rules see what will really be saved.
		for _, sql := range []string{"SET CONSTRAINTS ALL IMMEDIATE", "RESET SESSION AUTHORIZATION", "RESET ROLE", "RESET ALL"} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return err
			}
		}
		if c.Touched, err = touched(ctx, tx); err != nil {
			return err
		}
		c.TooMany = g.MaxRows > 0 && c.Rows() > g.MaxRows
		if c.Broken, err = g.Rules.broken(ctx, tx); err != nil {
			return err
		}
		if len(c.Broken) > 0 {
			if c.Broken, err = g.worse(ctx, before, c.Broken); err != nil {
				return err
			}
		}
		if !agreed.covers(c) {
			return nil
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		c.Saved = true
		return nil
	})
	if pg := (*pgconn.PgError)(nil); errors.As(err, &pg) && pg.Code == "40001" {
		return nil, fmt.Errorf("nothing was saved, because someone else changed the same data at that moment; try again: %w", err)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// worse drops the rules that were broken just as much before the change. It
// counts on a second connection, which still sees the old rows.
func (g *Gate) worse(ctx context.Context, snapshot string, after []Broken) ([]Broken, error) {
	var worse []Broken
	err := g.connect(ctx, func(ctx context.Context, conn *pgx.Conn) error {
		return readOnly(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET TRANSACTION SNAPSHOT '"+snapshot+"'"); err != nil {
				return err
			}
			for _, b := range after {
				if err := tx.QueryRow(ctx, b.Rule.countBroken()).Scan(&b.Before); err != nil {
					return fmt.Errorf("rule %q: %w", b.Rule.Name, err)
				}
				if b.Count > b.Before {
					worse = append(worse, b)
				}
			}
			return nil
		})
	})
	return worse, err
}

func (g *Gate) connect(ctx context.Context, f func(context.Context, *pgx.Conn) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeLimit)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, g.DB.Copy())
	if err != nil {
		return err
	}
	conn.PgConn().Frontend().SetMaxBodyLen(mostMessage)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn.Close(ctx)
	}()
	return f(ctx, conn)
}

// exec runs exactly one statement. It uses the extended protocol directly,
// because there the server itself refuses "UPDATE ...; COMMIT".
//
// With finish unset it stops the statement as soon as it has enough rows, and
// the connection cannot be used after that.
func exec(ctx context.Context, conn *pgx.Conn, sql string, finish bool) (Result, error) {
	var res Result
	rr := conn.PgConn().ExecParams(ctx, sql, nil, nil, nil, nil)
	for _, f := range rr.FieldDescriptions() {
		res.Columns = append(res.Columns, f.Name)
	}
	size := 0
	for rr.NextRow() {
		for _, v := range rr.Values() {
			size += len(v)
		}
		if res.More = res.More || len(res.Rows) == mostRows || size > mostBytes; res.More {
			if finish {
				continue
			}
			return res, conn.PgConn().CancelRequest(ctx)
		}
		row := make([]*string, len(res.Columns))
		for i, v := range rr.Values() {
			if v != nil {
				s := string(v)
				row[i] = &s
			}
		}
		res.Rows = append(res.Rows, row)
	}
	_, err := rr.Close()
	return res, err
}

func touched(ctx context.Context, tx pgx.Tx) ([]Touched, error) {
	rows, err := tx.Query(ctx, `
		SELECT relid::regclass::text, n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_xact_user_tables
		WHERE n_tup_ins + n_tup_upd + n_tup_del > 0 ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Touched])
}

// startsWith allows a statement by its first word. A comment in front is
// refused too: guessing where it ends is how a filter like this gets fooled.
func startsWith(sql string, allowed ...string) error {
	sql = strings.TrimSpace(sql)
	end := strings.IndexFunc(sql, func(r rune) bool { return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') })
	if end < 0 {
		end = len(sql)
	}
	if !slices.Contains(allowed, strings.ToUpper(sql[:end])) {
		return fmt.Errorf("a statement here has to start with %s", strings.Join(allowed, ", "))
	}
	return nil
}
