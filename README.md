# rowlaw

Finds the rules your Postgres database already follows, and stops an AI agent from breaking them.

![Claude Code tries to mark an order as paid. rowlaw stops it because the order has no payment, asks the person, and undoes the change.](.github/demo.gif)

<sub>A real session in Claude Code on the test shop, with the waiting shortened.</sub>

Most rules about data never make it into the schema. "A paid order has a payment" or "the total is the sum of its lines" lives in the application, or in someone's head. rowlaw reads the data, works out rules like these, and writes them to a file you can edit. After that it can check them whenever you like, or stand between an agent and the database.

```
$ rowlaw learn postgres://localhost/shop
order_items    line_total is quantity times unit_price  (12500 rows)
orders         total is the sum of line_total in order_items  (5000 rows)
payments       amount is the total of its row in orders  (2999 rows)
orders         shipped_at is set exactly when status is delivered or shipped  (5000 rows)
orders         it has a row in payments exactly when status is delivered, paid or shipped  (5000 rows)
...

$ psql shop -c "UPDATE orders SET status = 'paid' WHERE id = 6"
$ rowlaw check postgres://localhost/shop
BROKEN  orders: it has a row in payments exactly when status is delivered, paid or shipped  (1 rows)
```

It is early, and the rules file may still change.

## Install

```
go install github.com/Ari1009/rowlaw/cmd/rowlaw@latest
```

It needs Go 1.25 or newer and is tested on Postgres 14 and 18.

## Use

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

### With an AI agent

`rowlaw serve` is an [MCP](https://modelcontextprotocol.io) server. Give it to the agent instead of the database address. In Claude Code:

```
claude mcp add rowlaw -e DATABASE_URL=postgres://agent:secret@localhost/shop -- rowlaw serve -rules /path/to/rules.yaml
```

The agent gets three tools: `query` only reads, `rules` lists the rules, and `change` writes. A change runs in a transaction, every rule is checked, and only then is it saved. If a rule would break, everything is undone and you are asked:

```
The agent wants to change your database. Nothing is saved yet.

Breaks a rule on orders: it has a row in payments exactly when status is delivered, paid or shipped (1 row)
orders: 1 row updated

It says: The customer says they paid.

UPDATE orders SET status = 'paid' WHERE id = 6
```

You are also asked when a change touches more than 100 rows, cascades included, because deleting everything breaks few rules. Set another limit with `-max-rows`. If the app cannot ask you, the change is refused.

Some things to know before you rely on it:

- **Give it its own database user**, with rights only on the tables it needs, and never a superuser. rowlaw judges the data, not which functions are called, and a function can do things a transaction cannot undo.
- **Keep the database password away from the agent.** If it can run shell commands and find the password, it can go around rowlaw.
- Rules are read once, at the start. An agent that can edit `rules.yaml` could loosen them for the next start.
- Every change checks every rule, which reads whole tables. That takes about a quarter of a second on the 5,000-order test shop, and longer on a large database.
- Only `INSERT`, `UPDATE`, `DELETE` and `MERGE` are let through, so the agent cannot alter the schema.
- Two changes through rowlaw cannot break a rule together. A change through rowlaw and one from your own application, at the same moment, still can.

### In Go tests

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

## What it cannot do

- It only knows what the data shows. In Chinook every quantity is 1, so it says an invoice is the sum of the unit prices and misses the quantity.
- If the data already has one bad row, the rule that row breaks is not found.
- It compares columns in one table, or in two linked tables. Longer chains are not tried.
- Links without a foreign key are found by name, like `customer_id` for `customers`.

## Tests

```
docker run -d -p 5432:5432 -e POSTGRES_PASSWORD=rowlaw postgres:18
ROWLAW_TEST_DB=postgres://postgres:rowlaw@localhost:5432/postgres go test ./...
```

## License

MIT
