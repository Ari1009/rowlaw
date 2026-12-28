package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/Ari1009/rowlaw"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const instructions = `This is a Postgres database that keeps a set of rules about its data.
Read with query. Write with change, and put everything that belongs together in one call: the rules are checked after the last statement.
If a change is not saved, tell the person why. Do not look for another way around the rule.`

// serve speaks MCP on standard input and output until the agent hangs up.
func serve(ctx context.Context, url, path string, maxRows int64) error {
	rules, err := rowlaw.LoadRules(path)
	if err != nil {
		return err
	}
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return err
	}
	// Fail now rather than at the agent's first question.
	db, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	var super bool
	err = db.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&super)
	db.Close(ctx)
	if err != nil {
		return err
	}
	if super {
		fmt.Fprintf(os.Stderr, "rowlaw: %s is a superuser, which can run programs and read files on the server through SQL functions. Use an ordinary user for an agent.\n", cfg.User)
	}
	fmt.Fprintf(os.Stderr, "rowlaw: guarding %s with %d rules\n", cfg.Database, len(rules))
	return newServer(&rowlaw.Gate{DB: cfg, Rules: rules, MaxRows: maxRows}).Run(ctx, &mcp.StdioTransport{})
}

type queryArgs struct {
	SQL string `json:"sql" jsonschema:"one statement that reads, such as a SELECT"`
}

type changeArgs struct {
	Statements []string `json:"statements" jsonschema:"INSERT, UPDATE, DELETE or MERGE statements, run in order in one transaction"`
	Why        string   `json:"why" jsonschema:"one plain sentence for the person who may have to approve this"`
}

// question is a change that waits for a person's answer.
type question struct {
	statements []string
	change     *rowlaw.Change
}

type server struct {
	gate *rowlaw.Gate
	mu   sync.Mutex
	open map[string]question
}

func newServer(gate *rowlaw.Gate) *mcp.Server {
	s := &server{gate: gate, open: map[string]question{}}
	version := "dev"
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		version = info.Main.Version
	}
	m := mcp.NewServer(&mcp.Implementation{Name: "rowlaw", Version: version}, &mcp.ServerOptions{Instructions: instructions})
	mcp.AddTool(m, &mcp.Tool{
		Name:        "query",
		Description: "Run one SQL statement that reads. Long results are cut off, so select only what you need.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.query)
	mcp.AddTool(m, &mcp.Tool{
		Name:        "change",
		Description: "Change rows. The change is saved only if every rule still holds. Otherwise all of it is undone, or the person is asked.",
	}, s.change)
	mcp.AddTool(m, &mcp.Tool{
		Name:        "rules",
		Description: "List the rules the data has to follow. Read them before writing a change.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, s.rules)
	return m
}

func (s *server) query(ctx context.Context, _ *mcp.CallToolRequest, args queryArgs) (*mcp.CallToolResult, any, error) {
	res, err := s.gate.Query(ctx, args.SQL)
	if err != nil {
		return nil, nil, err
	}
	return say(toJSON(res)), nil, nil
}

func (s *server) rules(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
	var b strings.Builder
	for _, r := range s.gate.Rules {
		fmt.Fprintf(&b, "%s: %s\n", r.Table, r.Says)
	}
	return say(b.String()), nil, nil
}

func (s *server) change(ctx context.Context, req *mcp.CallToolRequest, args changeArgs) (*mcp.CallToolResult, any, error) {
	if req.Params.RequestState != "" {
		return s.answer(ctx, req, args)
	}
	c, err := s.gate.Change(ctx, args.Statements, nil)
	if err != nil {
		return nil, nil, err
	}
	if c.Saved {
		return saved(c), nil, nil
	}
	if caps := req.ClientCapabilities(); caps == nil || caps.Elicitation == nil || caps.Elicitation.Form == nil && caps.Elicitation.URL != nil {
		return refuse(c, "This app cannot ask the person for you, so tell them what you wanted to do."), nil, nil
	}
	// The change is already undone, so no row stays locked while they think.
	id := rand.Text()
	s.mu.Lock()
	s.open[id] = question{args.Statements, c}
	s.mu.Unlock()
	return &mcp.CallToolResult{
		RequestState: id,
		InputRequests: mcp.InputRequestMap{"answer": &mcp.ElicitParams{
			Message: describe(args, c),
			RequestedSchema: json.RawMessage(`{"type": "object", "required": ["save"], "properties": {
				"save": {"type": "boolean", "title": "Save it anyway", "default": false}}}`),
		}},
	}, nil, nil
}

// answer finishes a change the person was asked about. What runs is what they
// were shown, and only once.
func (s *server) answer(ctx context.Context, req *mcp.CallToolRequest, args changeArgs) (*mcp.CallToolResult, any, error) {
	s.mu.Lock()
	q, ok := s.open[req.Params.RequestState]
	delete(s.open, req.Params.RequestState)
	s.mu.Unlock()
	if !ok || !slices.Equal(q.statements, args.Statements) {
		return nil, nil, fmt.Errorf("nobody was asked about this change")
	}
	reply, _ := req.Params.InputResponses["answer"].(*mcp.ElicitResult)
	if reply == nil || reply.Action != "accept" || reply.Content["save"] != true {
		return refuse(q.change, "The person was asked and did not agree."), nil, nil
	}
	c, err := s.gate.Change(ctx, q.statements, q.change)
	if err != nil {
		return nil, nil, err
	}
	if !c.Saved {
		return refuse(c, "The person agreed, but the data has changed since and this would now do more harm."), nil, nil
	}
	return saved(c), nil, nil
}

// describe puts the harm first, so that a long statement cannot push it out of
// sight.
func describe(args changeArgs, c *rowlaw.Change) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The agent wants to change your database. Nothing is saved yet.\n\n%s\n", problems(c))
	if args.Why != "" {
		fmt.Fprintf(&b, "It says: %s\n\n", args.Why)
	}
	for _, sql := range args.Statements {
		fmt.Fprintln(&b, strings.TrimSpace(sql))
	}
	return b.String()
}

func problems(c *rowlaw.Change) string {
	var b strings.Builder
	for _, x := range c.Broken {
		fmt.Fprintf(&b, "Breaks a rule on %s: %s (%s)\n", x.Rule.Table, x.Rule.Says, rows(x.Count-x.Before))
	}
	if c.TooMany {
		b.WriteString("Changes a lot of rows.\n")
	}
	for _, t := range c.Touched {
		var did []string
		for _, d := range []struct {
			n    int64
			verb string
		}{{t.Inserted, "added"}, {t.Updated, "updated"}, {t.Deleted, "deleted"}} {
			if d.n > 0 {
				did = append(did, fmt.Sprintf("%s %s", rows(d.n), d.verb))
			}
		}
		fmt.Fprintf(&b, "%s: %s\n", t.Table, strings.Join(did, ", "))
	}
	return b.String()
}

func rows(n int64) string {
	if n == 1 {
		return "1 row"
	}
	return fmt.Sprintf("%d rows", n)
}

func saved(c *rowlaw.Change) *mcp.CallToolResult {
	text := "Saved.\n"
	if c.TooMany || len(c.Broken) > 0 {
		text = "Saved, because the person agreed to it.\n"
	}
	text += problems(c)
	for _, r := range c.Results {
		if len(r.Rows) > 0 {
			text += toJSON(r) + "\n"
		}
	}
	return say(text)
}

func refuse(c *rowlaw.Change, why string) *mcp.CallToolResult {
	res := say("Not saved, everything was undone. " + why + "\n" + problems(c))
	res.IsError = true
	return res
}

func say(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func toJSON(r rowlaw.Result) string {
	b, _ := json.Marshal(r) // strings only, so it cannot fail
	return string(b)
}
