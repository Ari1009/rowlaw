package rowlaw

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

const (
	// fewest is how many rows have to follow a rule before it is believed.
	fewest = 20
	// fewestUnique is the same for text without duplicates. In a short table
	// even the cities can all be different.
	fewestUnique = 100
	// mostValues is how many different values a column can have and still look
	// like a fixed list, such as a status.
	mostValues = 12
)

// Learn finds rules that every row follows today and that the schema does not
// already enforce. It only reads. The most telling rules come first.
//
// A rule that happens to be true is not always a rule that has to be true, so
// have someone who knows the data go through the result.
func Learn(ctx context.Context, db DB) (Rules, error) {
	var rules Rules
	err := readOnly(ctx, db, func(tx pgx.Tx) error {
		tables, err := readSchema(ctx, tx)
		if err != nil {
			return err
		}
		l := &learner{ctx: ctx, tx: tx, facts: map[*column]*facts{}, rows: map[*table]int64{}}
		steps := []func(*table) error{
			l.columns,
			func(t *table) error { return l.links(t, tables) },
			l.withinRow,
			l.byValue,
			l.acrossLinks,
		}
		for _, step := range steps {
			for _, t := range tables {
				if err := step(t); err != nil {
					return fmt.Errorf("table %s: %w", t.sql, err)
				}
			}
		}
		rules = l.sorted()
		return nil
	})
	return rules, err
}

type learner struct {
	ctx   context.Context
	tx    pgx.Tx
	facts map[*column]*facts
	rows  map[*table]int64
	found []scored
}

// facts is what one column looks like.
type facts struct {
	filled   int64
	distinct int64
	low      float64  // smallest value of a number
	values   []string // set when the column looks like a fixed list
}

type scored struct {
	Rule
	weight int
}

// How much a kind of rule tells you, best first.
const (
	aboutTotals = iota
	aboutStates
	aboutOrder
	aboutLinks
	aboutValues
	aboutBlanks
)

func (l *learner) add(weight int, t *table, rows int64, name, says, must string) {
	name = strings.ReplaceAll(strings.ToLower(t.name+"-"+name), "_", "-")
	l.found = append(l.found, scored{Rule{Name: name, Says: says, Table: t.sql, Must: must, Rows: rows}, weight})
}

func (l *learner) sorted() Rules {
	slices.SortStableFunc(l.found, func(a, b scored) int { return a.weight - b.weight })
	var rules Rules
	used := map[string]int{}
	for _, s := range l.found {
		if used[s.Name]++; used[s.Name] > 1 {
			s.Name = fmt.Sprintf("%s-%d", s.Name, used[s.Name])
		}
		rules = append(rules, s.Rule)
	}
	return rules
}

// counts runs a query that returns one row of whole numbers.
func (l *learner) counts(from string, exprs []string) ([]int64, error) {
	var out []int64
	// Postgres allows 1664 columns in a result.
	for part := range slices.Chunk(exprs, 1000) {
		nums := make([]int64, len(part))
		dest := make([]any, len(part))
		for i := range nums {
			dest[i] = &nums[i]
		}
		if err := l.tx.QueryRow(l.ctx, "SELECT "+strings.Join(part, ", ")+" FROM "+from).Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, nums...)
	}
	return out, nil
}

// lucky reports whether n rows could all pass by chance, when a row that has
// nothing to do with the rule passes with the given probability.
func lucky(n int64, chance float64) bool {
	return n < fewest || chance > 0 && float64(n)*math.Log(chance) > -20
}

// columns looks at each column on its own.
func (l *learner) columns(t *table) error {
	exprs := []string{"count(*)"}
	for _, c := range t.columns {
		exprs = append(exprs, "count("+c.sql+")")
		switch c.kind {
		case number, text, moment, flag:
			exprs = append(exprs, "count(DISTINCT "+c.sql+")")
		default:
			exprs = append(exprs, "0")
		}
		if c.kind == number {
			exprs = append(exprs, "coalesce(sign(min("+c.sql+"))::int, 0)")
		} else {
			exprs = append(exprs, "0")
		}
	}
	n, err := l.counts(t.sql, exprs)
	if err != nil {
		return err
	}
	l.rows[t] = n[0]
	var filled []*column
	for i, c := range t.columns {
		f := &facts{filled: n[1+i*3], distinct: n[2+i*3], low: float64(n[3+i*3])}
		l.facts[c] = f
		if f.filled < fewest {
			continue
		}
		if !c.required && f.filled == n[0] {
			filled = append(filled, c)
		}
		if c.kind == number && !c.key && f.distinct > 1 {
			if f.low > 0 {
				l.add(aboutValues, t, f.filled, c.name+"-above-zero", c.name+" is above zero", c.sql+" > 0")
			} else if f.low == 0 {
				l.add(aboutValues, t, f.filled, c.name+"-not-negative", c.name+" is never negative", c.sql+" >= 0")
			}
		}
		if f.distinct == f.filled && !t.isUnique(c.name) && (c.key || c.kind == text && f.filled >= fewestUnique) {
			l.add(aboutLinks, t, f.filled, c.name+"-unique", "no two rows have the same "+c.name,
				fmt.Sprintf("%s NOT IN (SELECT %[1]s FROM %s WHERE %[1]s IS NOT NULL GROUP BY 1 HAVING count(*) > 1)", c.sql, t.sql))
		}
		if c.kind == text && f.distinct > 1 && f.distinct <= mostValues && f.filled/f.distinct >= fewest {
			if err := l.list(t, c, f); err != nil {
				return err
			}
		}
	}
	if len(filled) > 0 {
		var names, must []string
		for _, c := range filled {
			names = append(names, c.name)
			must = append(must, c.sql+" IS NOT NULL")
		}
		l.add(aboutBlanks, t, n[0], "filled-in", "always filled in: "+strings.Join(names, ", "), strings.Join(must, " AND "))
	}
	return nil
}

func (l *learner) list(t *table, c *column, f *facts) error {
	rows, err := l.tx.Query(l.ctx, fmt.Sprintf("SELECT DISTINCT %s::text FROM %s WHERE %[1]s IS NOT NULL ORDER BY 1", c.sql, t.sql))
	if err != nil {
		return err
	}
	if f.values, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return err
	}
	if c.typ == "text" || strings.HasPrefix(c.typ, "character") {
		l.add(aboutValues, t, f.filled, c.name+"-known", c.name+" is "+either(f.values), in(c, f.values))
	}
	return nil
}

func in(c *column, values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	if len(quoted) == 1 {
		return c.sql + " = " + quoted[0]
	}
	return c.sql + " IN (" + strings.Join(quoted, ", ") + ")"
}

func either(values []string) string {
	if len(values) == 1 {
		return values[0]
	}
	last := len(values) - 1
	return strings.Join(values[:last], ", ") + " or " + values[last]
}

// links finds columns that point to another table without a foreign key.
func (l *learner) links(t *table, tables []*table) error {
	for _, k := range guessLinks(t, tables) {
		if l.facts[k.column].filled < fewest {
			continue
		}
		exists := fmt.Sprintf("EXISTS (SELECT 1 FROM %s parent WHERE parent.%s = %s.%s)", k.parent.sql, k.parentID.sql, t.alias, k.column.sql)
		n, err := l.counts(t.sql, []string{fmt.Sprintf("count(*) FILTER (WHERE %s IS NOT NULL AND NOT %s)", k.column.sql, exists)})
		if err != nil {
			return err
		}
		if n[0] == 0 {
			t.links = append(t.links, k)
			l.add(aboutLinks, t, l.facts[k.column].filled, k.column.name+"-exists", k.column.name+" is a row in "+k.parent.name,
				k.column.sql+" IS NULL OR "+exists)
		}
	}
	return nil
}

// comparison is a guess that left and right compare the same way in all rows.
type comparison struct {
	left, op, right string
	keep            func(rows int64)
}

// compare keeps the guesses that hold in every row, unless they would hold
// just as well with right taken from some other row. That is what separates
// shipped_at >= placed_at from year > quantity.
func (l *learner) compare(from string, guesses []comparison) error {
	if len(guesses) == 0 {
		return nil
	}
	var inner, outer []string
	for i, g := range guesses {
		inner = append(inner, fmt.Sprintf("%s AS a%d, %s AS b%[2]d, lead(%[3]s) OVER shuffled AS c%[2]d", g.left, i, g.right))
		for _, side := range []string{"b", "c"} {
			outer = append(outer,
				fmt.Sprintf("count(*) FILTER (WHERE a%d %s %s%[1]d)", i, g.op, side),
				fmt.Sprintf("count(*) FILTER (WHERE NOT a%d %s %s%[1]d)", i, g.op, side))
		}
	}
	n, err := l.counts("(SELECT "+strings.Join(inner, ", ")+" FROM "+from+" WINDOW shuffled AS (ORDER BY random())) pairs", outer)
	if err != nil {
		return err
	}
	for i, g := range guesses {
		held, broke, chance, rest := n[i*4], n[i*4+1], float64(n[i*4+2]), float64(n[i*4+3])
		if broke == 0 && held > 0 && !lucky(held, chance/max(chance+rest, 1)) {
			g.keep(held)
		}
	}
	return nil
}

// withinRow compares the columns of one row with each other.
func (l *learner) withinRow(t *table) error {
	var guesses []comparison
	var numbers, moments []*column
	for _, c := range t.columns {
		if f := l.facts[c]; f.filled < fewest || f.distinct < 2 || c.key {
			continue
		}
		switch c.kind {
		case number:
			numbers = append(numbers, c)
		case moment:
			moments = append(moments, c)
		}
	}
	for _, same := range [][]*column{numbers, moments} {
		for _, a := range same {
			for _, b := range same {
				if a == b {
					continue
				}
				guesses = append(guesses, comparison{a.sql, "<=", b.sql, func(rows int64) {
					word := "never more than"
					if a.kind == moment {
						word = "never after"
					}
					l.add(aboutOrder, t, rows, a.name+"-up-to-"+b.name, a.name+" is "+word+" "+b.name, a.sql+" <= "+b.sql)
				}})
			}
		}
	}
	for i, a := range numbers {
		for _, b := range numbers[i+1:] {
			for _, sum := range numbers {
				if sum == a || sum == b {
					continue
				}
				for op, word := range map[string]string{"*": "times", "+": "plus"} {
					// As numeric, because two integers can add up to more than an integer.
					e := a.sql + "::numeric " + op + " " + b.sql
					guesses = append(guesses, comparison{sum.sql, "=", e, func(rows int64) {
						l.add(aboutTotals, t, rows, sum.name+"-adds-up", fmt.Sprintf("%s is %s %s %s", sum.name, a.name, word, b.name), sum.sql+" = "+e)
					}})
				}
			}
		}
	}
	return l.compare(t.sql, guesses)
}

// claim is something that may be true or false for a row, such as "it has a
// payment", and that may depend on the row's status.
type claim struct {
	name      string
	yes, no   string // how to say it
	condition string
}

// byValue finds what depends on a status: which columns are filled in and
// which other tables have a row for it.
func (l *learner) byValue(t *table) error {
	var claims []claim
	for _, c := range t.columns {
		if f := l.facts[c]; f.filled > 0 && f.filled < l.rows[t] {
			claims = append(claims, claim{c.name, c.name + " is set", c.name + " is empty", c.sql + " IS NOT NULL"})
		}
	}
	for child := range l.rows {
		for _, k := range child.links {
			if k.parent != t || child == t {
				continue
			}
			claims = append(claims, claim{child.name, "it has a row in " + child.name, "it has no row in " + child.name,
				fmt.Sprintf("EXISTS (SELECT 1 FROM %s child WHERE child.%s = %s.%s)", child.sql, k.column.sql, t.alias, k.parentID.sql)})
		}
	}
	if len(claims) == 0 {
		return nil
	}
	return l.always(t, claims)
}

func (l *learner) always(t *table, claims []claim) error {
	exprs := []string{"count(*)"}
	for _, c := range claims {
		exprs = append(exprs, "count(*) FILTER (WHERE "+c.condition+")")
	}
	total, err := l.counts(t.sql, exprs)
	if err != nil {
		return err
	}
	for i, c := range claims {
		if total[0] >= fewest && total[i+1] == total[0] {
			l.add(aboutLinks, t, total[0], "always-"+c.name, "for every row, "+c.yes, c.condition)
		}
	}
	for _, status := range t.columns {
		values := l.facts[status].values
		if values == nil {
			continue
		}
		perValue := make([][]int64, len(values))
		for i, v := range values {
			if perValue[i], err = l.counts(t.sql+" WHERE "+in(status, []string{v}), exprs); err != nil {
				return err
			}
		}
		for i, c := range claims {
			if total[i+1] == 0 || total[i+1] == total[0] {
				continue
			}
			var yes, no []string
			var yesRows, noRows int64
			for j, v := range values {
				switch all, held := perValue[j][0], perValue[j][i+1]; held {
				case all:
					yes, yesRows = append(yes, v), yesRows+all
				case 0:
					no, noRows = append(no, v), noRows+all
				}
			}
			rate := func(held, all int64) float64 { return float64(held) / float64(max(all, 1)) }
			sureYes := !lucky(yesRows, rate(total[i+1]-yesRows, total[0]-yesRows))
			sureNo := !lucky(noRows, rate(total[0]-total[i+1]-noRows, total[0]-noRows))
			name := status.name + "-" + c.name
			switch {
			case len(yes)+len(no) == len(values) && sureYes && sureNo:
				l.add(aboutStates, t, yesRows+noRows, name, fmt.Sprintf("%s exactly when %s is %s", c.yes, status.name, either(yes)),
					fmt.Sprintf("(%s) = (%s)", c.condition, in(status, yes)))
			case sureYes:
				l.add(aboutStates, t, yesRows, name, fmt.Sprintf("%s when %s is %s", c.yes, status.name, either(yes)), c.condition)
				l.found[len(l.found)-1].When = in(status, yes)
			case sureNo:
				l.add(aboutStates, t, noRows, name, fmt.Sprintf("%s when %s is %s", c.no, status.name, either(no)), "NOT ("+c.condition+")")
				l.found[len(l.found)-1].When = in(status, no)
			}
		}
	}
	return nil
}

// acrossLinks compares a row with the row it points to, and a row with the
// sum of the rows that point to it.
func (l *learner) acrossLinks(t *table) error {
	for _, k := range t.links {
		if k.parent == t {
			continue
		}
		var guesses, sums []comparison
		var totals []string
		for _, c := range t.columns {
			if c == k.column || l.facts[c].distinct < 2 {
				continue
			}
			if c.kind == number && !c.key {
				totals = append(totals, fmt.Sprintf("sum(%s) AS %[1]s", c.sql))
			}
			for _, p := range k.parent.columns {
				if c.kind != p.kind || l.facts[p].distinct < 2 {
					continue
				}
				of := func(expr string) string {
					return fmt.Sprintf("(SELECT %s FROM %s parent WHERE parent.%s = %s.%s)", expr, k.parent.sql, k.parentID.sql, t.alias, k.column.sql)
				}
				if c.kind == moment {
					guesses = append(guesses, comparison{"child." + c.sql, ">=", "parent." + p.sql, func(rows int64) {
						l.add(aboutOrder, t, rows, c.name+"-after-"+p.name, fmt.Sprintf("%s is never before the %s of its row in %s", c.name, p.name, k.parent.name),
							c.sql+" >= "+of("parent."+p.sql))
					}})
				}
				if c.kind == number && c.key == p.key || c.kind == text && c.name == p.name {
					guesses = append(guesses, comparison{"child." + c.sql, "=", "parent." + p.sql, func(rows int64) {
						l.add(aboutTotals, t, rows, c.name+"-matches-"+p.name, fmt.Sprintf("%s is the %s of its row in %s", c.name, p.name, k.parent.name),
							c.sql+" = "+of("parent."+p.sql))
					}})
				}
				if c.kind == number && !c.key && !p.key && l.facts[k.column].distinct < l.facts[k.column].filled {
					sums = append(sums, comparison{"parent." + p.sql, "=", "child." + c.sql, func(rows int64) {
						l.add(aboutTotals, k.parent, rows, p.name+"-sums-"+t.name, fmt.Sprintf("%s is the sum of %s in %s", p.name, c.name, t.name),
							fmt.Sprintf("%s = (SELECT sum(child.%s) FROM %s child WHERE child.%s = %s.%s)", p.sql, c.sql, t.sql, k.column.sql, k.parent.alias, k.parentID.sql))
					}})
				}
			}
		}
		join := fmt.Sprintf("%s parent ON parent.%s = child.%s", k.parent.sql, k.parentID.sql, k.column.sql)
		if err := l.compare(t.sql+" child JOIN "+join, guesses); err != nil {
			return err
		}
		if len(sums) > 0 {
			grouped := fmt.Sprintf("(SELECT %s, %s FROM %s GROUP BY 1) child JOIN ", k.column.sql, strings.Join(totals, ", "), t.sql)
			if err := l.compare(grouped+join, sums); err != nil {
				return err
			}
		}
	}
	return nil
}
