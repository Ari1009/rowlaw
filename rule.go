// Package rowlaw finds the rules a Postgres database already follows and
// checks that it still follows them.
package rowlaw

import (
	"bytes"
	"fmt"
	"os"

	"go.yaml.in/yaml/v3"
)

// Rule is something that is true for every row of a table.
//
// Must is a SQL condition on one row of Table. When, if set, limits the rule
// to the rows it matches. As with a CHECK constraint, a condition that comes
// out as NULL counts as kept.
type Rule struct {
	Name  string `yaml:"name"`
	Says  string `yaml:"says"`
	Table string `yaml:"table"`
	When  string `yaml:"when,omitempty"`
	Must  string `yaml:"must"`
	// Rows is how many rows followed the rule when it was learned.
	Rows int64 `yaml:"rows,omitempty"`
}

// Rules is a set of rules, usually kept in a rules.yaml next to the code.
type Rules []Rule

type file struct {
	Rules Rules `yaml:"rules"`
}

// LoadRules reads a rules file. The conditions in it are run as SQL, so load
// only files you trust.
func LoadRules(path string) (Rules, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f file
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{}
	for i, r := range f.Rules {
		switch {
		case r.Name == "":
			return nil, fmt.Errorf("%s: rule %d has no name", path, i+1)
		case r.Table == "" || r.Must == "":
			return nil, fmt.Errorf("%s: rule %q needs both table and must", path, r.Name)
		case seen[r.Name]:
			return nil, fmt.Errorf("%s: two rules are called %q", path, r.Name)
		}
		seen[r.Name] = true
	}
	return f.Rules, nil
}

// Save writes the rules to a file.
func (rs Rules) Save(path string) error {
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(file{rs}); err != nil {
		return err
	}
	return os.WriteFile(path, b.Bytes(), 0o644)
}
