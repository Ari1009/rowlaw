package rowlaw

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

type kind int

const (
	other kind = iota
	number
	text
	moment // a date or a timestamp
	flag
)

type column struct {
	name     string // as the database spells it
	sql      string // quoted if it has to be
	typ      string
	kind     kind
	required bool // NOT NULL in the schema
	key      bool // part of a primary, foreign or unique key, or named like one
}

type table struct {
	name    string
	sql     string // quoted, and with its schema unless that is on the search path
	alias   string // how a condition refers to the table's own columns
	columns []*column
	primary []string
	unique  [][]string
	foreign map[string]bool // columns that already have a foreign key
	links   []link
}

// link says that a column holds the primary key of another table.
type link struct {
	column   *column
	parent   *table
	parentID *column
}

func (t *table) column(name string) *column {
	for _, c := range t.columns {
		if c.name == name {
			return c
		}
	}
	return nil
}

func (t *table) isUnique(col string) bool {
	return slices.ContainsFunc(append(t.unique, t.primary), func(k []string) bool {
		return len(k) == 1 && k[0] == col
	})
}

const readColumns = `
SELECT c.oid, c.relname, c.oid::regclass::text, quote_ident(c.relname),
       a.attname, quote_ident(a.attname), format_type(a.atttypid, NULL), t.typcategory::text, a.attnotnull
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
JOIN pg_type t ON t.oid = a.atttypid
WHERE c.relkind IN ('r', 'p') AND NOT c.relispartition
  AND n.nspname NOT IN ('pg_catalog', 'information_schema') AND n.nspname !~ '^pg_'
  AND has_table_privilege(c.oid, 'SELECT')
  AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.objid = c.oid AND d.deptype = 'e')
ORDER BY n.nspname, c.relname, a.attnum`

const readKeys = `
SELECT conrelid, contype::text, confrelid,
       ARRAY(SELECT attname::text FROM unnest(conkey) WITH ORDINALITY k(num, i)
             JOIN pg_attribute ON attrelid = conrelid AND attnum = num ORDER BY i)
FROM pg_constraint WHERE contype IN ('p', 'u', 'f')
UNION ALL
SELECT indrelid, 'u', 0,
       ARRAY(SELECT attname::text FROM unnest(indkey::int2[]) k(num) JOIN pg_attribute ON attrelid = indrelid AND attnum = num)
FROM pg_index WHERE indisunique AND indpred IS NULL AND indexprs IS NULL`

// readSchema lists the tables this user can read, with their keys and links.
func readSchema(ctx context.Context, tx pgx.Tx) ([]*table, error) {
	rows, err := tx.Query(ctx, readColumns)
	if err != nil {
		return nil, err
	}
	var tables []*table
	byID := map[uint32]*table{}
	var id uint32
	var name, sql, alias, category string
	var c column
	_, err = pgx.ForEachRow(rows, []any{&id, &name, &sql, &alias, &c.name, &c.sql, &c.typ, &category, &c.required}, func() error {
		t := byID[id]
		if t == nil {
			t = &table{name: name, sql: sql, alias: alias, foreign: map[string]bool{}}
			byID[id] = t
			tables = append(tables, t)
		}
		col := c
		col.kind = map[string]kind{"N": number, "S": text, "E": text, "D": moment, "B": flag}[category]
		col.key = strings.HasSuffix(strings.ToLower(c.name), "id")
		t.columns = append(t.columns, &col)
		return nil
	})
	if err != nil {
		return nil, err
	}

	rows, err = tx.Query(ctx, readKeys)
	if err != nil {
		return nil, err
	}
	type foreignKey struct {
		t, parent *table
		col       string
	}
	var foreign []foreignKey
	var parent uint32
	var typ string
	var cols []string
	_, err = pgx.ForEachRow(rows, []any{&id, &typ, &parent, &cols}, func() error {
		t := byID[id]
		if t == nil {
			return nil
		}
		for _, name := range cols {
			t.column(name).key = true
		}
		switch typ {
		case "p":
			t.primary = slices.Clone(cols)
		case "u":
			t.unique = append(t.unique, slices.Clone(cols))
		case "f":
			if len(cols) == 1 {
				t.foreign[cols[0]] = true
				foreign = append(foreign, foreignKey{t, byID[parent], cols[0]})
			}
		}
		return nil
	})
	for _, f := range foreign {
		if f.parent != nil && len(f.parent.primary) == 1 {
			f.t.links = append(f.t.links, link{f.t.column(f.col), f.parent, f.parent.column(f.parent.primary[0])})
		}
	}
	return tables, err
}

// guessLinks lists the tables a column could point to, going by its name:
// customer_id, or billing_customer_id, for a table called customers.
func guessLinks(t *table, tables []*table) []link {
	var found []link
	for _, c := range t.columns {
		if t.foreign[c.name] || len(t.primary) == 1 && t.primary[0] == c.name {
			continue
		}
		name := strings.ToLower(c.name)
		for _, p := range tables {
			if len(p.primary) != 1 {
				continue
			}
			id := p.column(p.primary[0])
			same := name == strings.ToLower(id.name) && name != "id"
			if stem, ok := strings.CutSuffix(name, "id"); ok && !same {
				stem = strings.TrimSuffix(stem, "_")
				for _, one := range singular(strings.ToLower(p.name)) {
					same = same || stem == one || strings.HasSuffix(stem, "_"+one)
				}
			}
			if same && id.kind == c.kind {
				found = append(found, link{c, p, id})
			}
		}
	}
	return found
}

func singular(name string) []string {
	forms := []string{name}
	if s, ok := strings.CutSuffix(name, "ies"); ok {
		forms = append(forms, s+"y")
	}
	if s, ok := strings.CutSuffix(name, "es"); ok {
		forms = append(forms, s)
	}
	if s, ok := strings.CutSuffix(name, "s"); ok {
		forms = append(forms, s)
	}
	return forms
}
