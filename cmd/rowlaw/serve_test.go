package main

import (
	"context"
	"strings"
	"testing"

	"github.com/Ari1009/rowlaw"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestServe(t *testing.T) {
	ctx := context.Background()
	db := testDB(t, products)
	gate := &rowlaw.Gate{DB: db.Config(), MaxRows: 10, Rules: rowlaw.Rules{
		{Name: "price", Says: "price is above zero", Table: "products", Must: "price > 0"},
	}}
	bad := changeArgs{Statements: []string{"UPDATE products SET price = -5 WHERE id = 7"}, Why: "a discount"}

	// Newer clients call again with the answer, older ones are asked midway.
	for _, protocol := range []string{"2026-07-28", "2025-06-18"} {
		for name, test := range map[string]struct {
			reply *mcp.ElicitResult // nil if the app cannot ask
			saved bool
			says  string
		}{
			"yes":        {&mcp.ElicitResult{Action: "accept", Content: map[string]any{"save": true}}, true, "the person agreed"},
			"unticked":   {&mcp.ElicitResult{Action: "accept", Content: map[string]any{"save": false}}, false, "did not agree"},
			"no":         {&mcp.ElicitResult{Action: "decline"}, false, "did not agree"},
			"cannot ask": {nil, false, "cannot ask"},
		} {
			t.Run(protocol+" "+name, func(t *testing.T) {
				exec(t, db, "UPDATE products SET price = id")
				asked := ""
				opts := &mcp.ClientOptions{}
				if test.reply != nil {
					opts.ElicitationHandler = func(_ context.Context, r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
						asked = r.Params.Message
						return test.reply, nil
					}
				}
				client := connect(t, gate, protocol, opts)
				text, failed := call(t, client, "change", bad)
				var price int
				if err := db.QueryRow(ctx, "SELECT price FROM products WHERE id = 7").Scan(&price); err != nil {
					t.Fatal(err)
				}
				if (price == -5) != test.saved || failed == test.saved || !strings.Contains(text, test.says) {
					t.Errorf("price = %d, failed = %v, answer: %s", price, failed, text)
				}
				if test.reply != nil && (!strings.Contains(asked, "price is above zero (1 row)") || !strings.Contains(asked, bad.Statements[0])) {
					t.Errorf("the person was shown: %s", asked)
				}
			})
		}
	}

	exec(t, db, "UPDATE products SET price = id")
	client := connect(t, gate, "", nil)
	if text, failed := call(t, client, "change", changeArgs{Statements: []string{"UPDATE products SET price = 70 WHERE id = 7"}}); failed || !strings.Contains(text, "products: 1 row updated") {
		t.Errorf("a good change: %s", text)
	}
	if text, failed := call(t, client, "query", queryArgs{"SELECT price FROM products WHERE id = 7"}); failed || text != `{"columns":["price"],"rows":[["70"]]}` {
		t.Errorf("query: %s", text)
	}
	if text, failed := call(t, client, "query", queryArgs{"SELECT nope"}); !failed || !strings.Contains(text, "nope") {
		t.Errorf("a wrong query: %s", text)
	}
	if text, _ := call(t, client, "rules", struct{}{}); text != "products: price is above zero\n" {
		t.Errorf("rules: %s", text)
	}
}

// TestServeForgedAnswer sends an answer to a question nobody was asked.
func TestServeForgedAnswer(t *testing.T) {
	db := testDB(t, products)
	client := connect(t, &rowlaw.Gate{DB: db.Config()}, "", nil)
	res, err := client.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "change", Arguments: changeArgs{Statements: []string{"DELETE FROM products"}}, RequestState: "made-up",
		InputResponses: mcp.InputResponseMap{"answer": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"save": true}}},
	})
	if err == nil && !res.IsError {
		t.Error("a made-up answer was accepted")
	}
}

func connect(t *testing.T, gate *rowlaw.Gate, protocol string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	there, here := mcp.NewInMemoryTransports()
	if _, err := newServer(gate).Connect(ctx, there, nil); err != nil {
		t.Fatal(err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, opts).Connect(ctx, here, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func call(t *testing.T, client *mcp.ClientSession, tool string, args any) (text string, failed bool) {
	t.Helper()
	res, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}
