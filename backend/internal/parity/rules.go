package parity

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// Rules is contracts/parity/normalise.json: the one reviewed list of what the comparison ignores.
type Rules struct {
	ResponseKeys []KeyRule    `json:"response_keys"`
	Columns      []ColumnRule `json:"columns"`
	Tables       []TableRule  `json:"tables"`
	Jitter       []JitterRule `json:"jitter"`
	RowFilters   []RowFilter  `json:"row_filters"`
	JSONColumns  []ColumnRule `json:"json_columns"`
	// IgnoredBodies lists request paths whose answer body is not compared, only the status.
	IgnoredBodies []BodyRule `json:"ignored_bodies"`
	// URLKeys names response members holding a URL that points at the fake SSO of one backend.
	URLKeys []URLRule `json:"url_keys"`
	// QuiesceIgnore is a pattern on outbox idempotency keys of work the other backend does not
	// have and that never settles here (an open gap); the wait for background work skips it.
	QuiesceIgnore string `json:"quiesce_ignore"`
}

// BodyRule leaves out the body of the answers to one path.
type BodyRule struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

func (r *Rules) ignoresBody(path string) bool {
	for _, b := range r.IgnoredBodies {
		if b.Path == path {
			return true
		}
	}
	return false
}

// URLRule compares a URL member by scheme, path and the sorted query, with the host left out
// (each backend talks to its own fake) and the listed query parameters (random per request)
// replaced by a marker. A parameter that is absent stays absent.
type URLRule struct {
	Key    string   `json:"key"`
	Random []string `json:"random_params"`
	Reason string   `json:"reason"`
}

func (r *Rules) urlRule(key string) *URLRule {
	for i := range r.URLKeys {
		if r.URLKeys[i].Key == key {
			return &r.URLKeys[i]
		}
	}
	return nil
}

func (u *URLRule) apply(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := parsed.Query()
	for _, name := range u.Random {
		if q.Has(name) {
			q.Set(name, "<random>")
		}
	}
	return parsed.Scheme + "://<host>" + parsed.Path + "?" + q.Encode()
}

// RowFilter leaves out the rows of one table whose column matches a pattern.
type RowFilter struct {
	Table   string `json:"table"`
	Column  string `json:"column"`
	Pattern string `json:"pattern"`
	Reason  string `json:"reason"`
}

func (r *Rules) filtered(table string, row map[string]any) bool {
	for _, f := range r.RowFilters {
		if f.Table != table {
			continue
		}
		if v, ok := row[f.Column].(string); ok && regexp.MustCompile(f.Pattern).MatchString(v) {
			return true
		}
	}
	return false
}

// JitterRule replaces a column the scheduler spreads at random by a marker, but only while the
// value lies within [start + interval, now + 1.1 * interval] (start is the scenario's first instant) (the scheduler spreads runs by up to a
// tenth of the interval); a value outside stays and is compared as it is.
type JitterRule struct {
	Table          string `json:"table"`
	Column         string `json:"column"`
	IntervalColumn string `json:"interval_column"`
	Reason         string `json:"reason"`
}

func (r *Rules) applyJitter(table string, row map[string]any, start, now int64) {
	for _, j := range r.Jitter {
		if j.Table != table {
			continue
		}
		v, ok1 := row[j.Column].(int64)
		iv, ok2 := row[j.IntervalColumn].(int64)
		if ok1 && ok2 && v >= start+iv && v <= now+iv+iv/10 {
			row[j.Column] = "<within one interval>"
		}
	}
}

// KeyRule drops one JSON key, at any depth, from a response body.
type KeyRule struct {
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// ColumnRule drops one column of one table from the durable state.
type ColumnRule struct {
	Table  string `json:"table"`
	Column string `json:"column"`
	Reason string `json:"reason"`
}

// TableRule leaves one table out of the durable state.
type TableRule struct {
	Table  string `json:"table"`
	Reason string `json:"reason"`
}

// repoRoot is the repository root, found from this file's place.
func repoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// LoadRules reads and checks the rules file.
func LoadRules() (*Rules, error) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(), "contracts", "parity", "normalise.json"))
	if err != nil {
		return nil, err
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, err
	}
	var r Rules
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var withNotes struct {
		Notes string `json:"notes"`
		Rules
	}
	if err := dec.Decode(&withNotes); err != nil {
		return nil, err
	}
	r = withNotes.Rules
	return &r, r.Check()
}

// business matches column and key names that carry a value the comparison must never ignore:
// money, quantities, time, ordering, ownership and evidence.
var business = regexp.MustCompile(`(?i)(isk|price|cost|amount|fee|quantity|qty|units|volume|balance|_at$|_ms$|_secs$|expir|due|deadline|start|end|time|date|ordinal|position|rank|seq|order|count|version|workspace|owner|character|user|state|status|evidence|source|kind)`)

// Check refuses a rule that would hide a business difference, and a rule without a reason.
func (r *Rules) Check() error {
	for _, k := range r.ResponseKeys {
		if k.Reason == "" || business.MatchString(k.Key) {
			return fmt.Errorf("response key rule %q needs a reason and may not name a business value", k.Key)
		}
	}
	for _, c := range r.Columns {
		if c.Reason == "" || business.MatchString(c.Column) {
			return fmt.Errorf("column rule %s.%s needs a reason and may not name a business value", c.Table, c.Column)
		}
	}
	for _, j := range r.Jitter {
		if j.Reason == "" || j.Table != "scheduled_jobs" {
			return fmt.Errorf("jitter rule %s.%s needs a reason and is allowed on scheduler tables only", j.Table, j.Column)
		}
	}
	for _, f := range r.RowFilters {
		if f.Reason == "" {
			return fmt.Errorf("row filter on %s needs a reason", f.Table)
		}
		if _, err := regexp.Compile(f.Pattern); err != nil {
			return err
		}
	}
	for _, t := range r.Tables {
		if t.Reason == "" {
			return fmt.Errorf("table rule %s needs a reason", t.Table)
		}
	}
	return nil
}

func (r *Rules) dropsColumn(table, column string) bool {
	for _, c := range r.Columns {
		if c.Table == table && c.Column == column {
			return true
		}
	}
	return false
}

// canonical turns a JSON text column into its decoded value, so two encoders that order the
// members of an object differently compare equal; the content is still compared in full.
func (r *Rules) canonical(table string, row map[string]any) {
	for _, c := range r.JSONColumns {
		if c.Table != table {
			continue
		}
		if text, ok := row[c.Column].(string); ok {
			var v any
			if json.Unmarshal([]byte(text), &v) == nil {
				row[c.Column] = v
			}
		}
	}
}

func (r *Rules) dropsTable(table string) bool {
	for _, t := range r.Tables {
		if t.Table == table {
			return true
		}
	}
	return false
}

func (r *Rules) dropsKey(key string) bool {
	for _, k := range r.ResponseKeys {
		if k.Key == key {
			return true
		}
	}
	return false
}

// strip removes the declared keys from decoded JSON, at any depth.
func (r *Rules) strip(v any) any {
	switch x := v.(type) {
	case []any:
		for i := range x {
			x[i] = r.strip(x[i])
		}
	case map[string]any:
		for k := range x {
			if r.dropsKey(k) {
				delete(x, k)
				continue
			}
			if u := r.urlRule(k); u != nil {
				if text, ok := x[k].(string); ok {
					x[k] = u.apply(text)
					continue
				}
			}
			x[k] = r.strip(x[k])
		}
	}
	return v
}
