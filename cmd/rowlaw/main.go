// Command rowlaw finds and checks the rules a Postgres database follows.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"slices"

	"github.com/Ari1009/rowlaw"
	"github.com/jackc/pgx/v5"
)

const usage = `rowlaw finds the rules your Postgres database already follows.

  rowlaw learn [-o rules.yaml] [DATABASE_URL]   find rules and save them
  rowlaw check [-rules rules.yaml] [DATABASE_URL]   see if any rule is broken
  rowlaw serve [-rules rules.yaml] [-max-rows 100] [DATABASE_URL]
                                                let an AI agent in, and stop changes that break a rule

DATABASE_URL can also be an environment variable. learn and check only read.
`

// errBroken means the check worked and found broken rules.
var errBroken = errors.New("some rules are broken")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := run(ctx, os.Args[1:])
	switch {
	case errors.Is(err, errBroken):
		os.Exit(1)
	case err != nil:
		fmt.Fprintln(os.Stderr, "rowlaw:", err)
		os.Exit(2)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || !slices.Contains([]string{"learn", "check", "serve"}, args[0]) {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("say learn, check or serve")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	name := "rules"
	if args[0] == "learn" {
		name = "o"
	}
	path := flags.String(name, "rules.yaml", "the rules file")
	var maxRows int64
	if args[0] == "serve" {
		flags.Int64Var(&maxRows, "max-rows", 100, "ask a person before changing more rows than this, 0 for no limit")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	url := flags.Arg(0)
	if url == "" {
		url = os.Getenv("DATABASE_URL")
	}
	if url == "" {
		return errors.New("no database: give its address or set DATABASE_URL")
	}
	if args[0] == "serve" {
		return serve(ctx, url, *path, maxRows)
	}
	db, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer db.Close(context.Background())
	if args[0] == "learn" {
		return learn(ctx, db, *path)
	}
	return check(ctx, db, *path)
}

func learn(ctx context.Context, db *pgx.Conn, path string) error {
	// The file may have been edited by hand, so never replace it.
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists: move it or choose another name with -o", path)
	}
	rules, err := rowlaw.Learn(ctx, db)
	if err != nil {
		return err
	}
	for _, r := range rules {
		fmt.Printf("%-14s %s  (%d rows)\n", r.Table, r.Says, r.Rows)
	}
	if err := rules.Save(path); err != nil {
		return err
	}
	fmt.Printf("\nSaved %d rules to %s. Delete the ones that are only true by chance.\n", len(rules), path)
	return nil
}

func check(ctx context.Context, db *pgx.Conn, path string) error {
	rules, err := rowlaw.LoadRules(path)
	if err != nil {
		return err
	}
	broken, err := rules.Check(ctx, db)
	if err != nil {
		return err
	}
	for _, b := range broken {
		fmt.Printf("BROKEN  %s: %s  (%d rows)\n", b.Rule.Table, b.Rule.Says, b.Count)
	}
	fmt.Printf("%d of %d rules hold\n", len(rules)-len(broken), len(rules))
	if len(broken) > 0 {
		return errBroken
	}
	return nil
}
