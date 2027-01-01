![rowlaw: your Postgres data already follows rules. Don't let an AI agent break them.](.github/banner.png)

[![test](https://github.com/Ari1009/rowlaw/actions/workflows/test.yml/badge.svg)](https://github.com/Ari1009/rowlaw/actions/workflows/test.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/Ari1009/rowlaw.svg)](https://pkg.go.dev/github.com/Ari1009/rowlaw)
[![MIT license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

AI agents write valid SQL that leaves your data wrong: an order marked paid with no payment, a total that no longer matches its lines. Postgres accepts it, because nobody ever wrote those rules down.

rowlaw works the rules out from the data you already have. Then it stands between the agent and the database, and **undoes any change that breaks one, unless you say yes**.

**[Try to break a shop in your browser](https://rowlaw-site.vercel.app)**. You play the careless agent, against the real rowlaw on a real Postgres. Nothing to install.

![Claude Code tries to mark an order as paid. rowlaw stops it because the order has no payment, asks the person, and undoes the change.](.github/demo.gif)

<sub>A real session in Claude Code on the test shop, with the waiting shortened.</sub>

- **No rules to write.** It finds "a paid order has a payment" by itself. You delete what is only true by chance.
- **Nothing half-saved.** Every change is tried in a transaction and checked first.
- **You decide.** If a rule would break, or more than 100 rows would change, you are asked.
- **One small program.** Nothing to install in Postgres, no account, and no AI model of its own.

It also works without an agent: run `rowlaw check` in CI, or use it as a [Go package](#in-go-tests).

## Install

```
go install github.com/Ari1009/rowlaw/cmd/rowlaw@latest
```

It needs Go 1.25 or newer and is tested on Postgres 14 and 18. It is early, and the rules file may still change.

## Try it in two minutes

Start a throwaway Postgres and fill it with the test shop:

```
docker run -d --rm --name rowlaw-try -p 5439:5432 -e POSTGRES_PASSWORD=rowlaw postgres:18
sleep 8
curl -s https://raw.githubusercontent.com/Ari1009/rowlaw/main/testdata/shop.sql | docker exec -i rowlaw-try psql -q -U postgres
export DATABASE_URL=postgres://postgres:rowlaw@localhost:5439/postgres
```

Find its rules:

```
$ rowlaw learn
order_items    line_total is quantity times unit_price  (12500 rows)
orders         total is the sum of line_total in order_items  (5000 rows)
payments       amount is the total of its row in orders  (2999 rows)
orders         shipped_at is set exactly when status is delivered or shipped  (5000 rows)
orders         it has a row in payments exactly when status is delivered, paid or shipped  (5000 rows)
...
```

Break one and check again:

```
$ docker exec rowlaw-try psql -U postgres -c "UPDATE orders SET status = 'paid' WHERE id = (SELECT min(id) FROM orders WHERE status = 'pending')"
$ rowlaw check
BROKEN  orders: it has a row in payments exactly when status is delivered, paid or shipped  (1 rows)
36 of 37 rules hold
```

`docker stop rowlaw-try` removes it all.

## Put it in front of an agent

`rowlaw serve` is an [MCP](https://modelcontextprotocol.io) server. Give it to the agent instead of the database address. In Claude Code:

```
claude mcp add rowlaw -e DATABASE_URL=postgres://agent:secret@localhost/shop -- rowlaw serve -rules /path/to/rules.yaml
```

Many other apps take the same thing as JSON:

```json
{
  "mcpServers": {
    "rowlaw": {
      "command": "rowlaw",
      "args": ["serve", "-rules", "/path/to/rules.yaml"],
      "env": { "DATABASE_URL": "postgres://agent:secret@localhost/shop" }
    }
  }
}
```

I have tried it in Claude Code. If you use it somewhere else, tell me how it went.

```mermaid
flowchart LR
  A[AI agent] -->|change| T[Try it in a transaction]
  T --> C{Every rule holds?}
  C -->|yes| S[Save]
  C -->|no| P{Ask you}
  P -->|yes| S
  P -->|no| U[Undo everything]
```

The agent gets three tools: `query` only reads, `rules` lists the rules, and `change` writes. You are also asked when a change touches more than 100 rows, cascades included, because deleting everything breaks few rules. Set another limit with `-max-rows`. If the app cannot ask you, the change is refused.

### Before you rely on it

- **Give it its own database user**, with rights only on the tables it needs, and never a superuser. rowlaw judges the data, not which functions are called, and a function can do things a transaction cannot undo.
- **Keep the database password away from the agent.** If it can run shell commands and find the password, it can go around rowlaw.
- Rules are read once, at the start. An agent that can edit `rules.yaml` could loosen them for the next start.
- Every change checks every rule, which reads whole tables. That takes about a quarter of a second on the 5,000-order test shop, and longer on a large database.
- Only `INSERT`, `UPDATE`, `DELETE` and `MERGE` are let through, so the agent cannot alter the schema.
- Two changes through rowlaw cannot break a rule together. A change through rowlaw and one from your own application, at the same moment, still can.

## The rules file

`rowlaw learn` saves what it finds in `rules.yaml`. **Read that file and delete the rules that are only true by chance.** The database cannot know that all your customers being from five cities is a coincidence.

```yaml
rules:
  - name: orders-status-payments
    says: it has a row in payments exactly when status is delivered, paid or shipped
    table: orders
    must: (EXISTS (SELECT 1 FROM payments child WHERE child.order_id = orders.id)) = (status IN ('delivered', 'paid', 'shipped'))
    rows: 5000
```

`must` is plain SQL about one row of the table, so you can write your own rules too. Add `when` to limit a rule to some rows. A condition that comes out as NULL counts as kept, as in a CHECK constraint.

`rowlaw check` exits with 1 if a rule is broken and 2 if it could not run, so it fits in CI or a cron job. `learn` and `check` work in a read-only transaction. `learn` scans whole tables several times, so point it at a copy or a replica if the database is large and busy.

## In Go tests

```go
rules, err := rowlaw.LoadRules("rules.yaml")
// ... run the code you want to test ...
broken, err := rules.Check(ctx, db) // db is a *pgx.Conn or *pgxpool.Pool
for _, b := range broken {
	t.Errorf("%s: %s (%d rows)", b.Rule.Table, b.Rule.Says, b.Count)
}
```

## What it looks for

| | Example |
|---|---|
| Sums and copies | a total is the sum of its lines, an amount matches the order |
| States | `shipped_at` is set exactly when the status is shipped |
| Order | nothing is shipped before it was placed |
| Links | `customer_id` is always a customer, every order has a line |
| Values | a price is above zero, a status is one of five |
| Blanks | the email is always filled in |

Rules the schema already enforces are left out.

To tell a rule from luck, rowlaw compares each guess with shuffled rows. "Placed before shipped" fails often when the two dates come from different orders, so it means something when it never fails for the same order. "The year is larger than the quantity" holds either way, so it is dropped.

## How well does it work?

I removed the foreign keys from three public sample databases and ran `rowlaw learn` on them.

| Database | Foreign keys found again |
|---|---|
| [Pagila](https://github.com/devrimgunduz/pagila) | 17 of 18 |
| [Chinook](https://github.com/lerocha/chinook-database) | 9 of 11 |
| [Northwind](https://github.com/pthom/northwind_psql) | 9 of 13 |

Three of the seven it missed are on columns with no data. The other four have names that do not mention the table, such as `reports_to`.

## What `learn` cannot do

- It only knows what the data shows. In Chinook every quantity is 1, so it says an invoice is the sum of the unit prices and misses the quantity.
- If the data already has one bad row, the rule that row breaks is not found.
- It compares columns in one table, or in two linked tables. Longer chains are not tried.
- Links without a foreign key are found by name, like `customer_id` for `customers`.

## Contributing

Found a rule it should have learned, or one it made up? [Open an issue](https://github.com/Ari1009/rowlaw/issues) with a few rows that show it. That is the most useful thing you can send.

To run the tests:

```
docker run -d -p 5432:5432 -e POSTGRES_PASSWORD=rowlaw postgres:18
ROWLAW_TEST_DB=postgres://postgres:rowlaw@localhost:5432/postgres go test ./...
```

## Support

rowlaw is free and stays free. If it saved your data, you can [sponsor my work](https://github.com/sponsors/Ari1009).

## License

MIT
