package parity

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// Rules is contracts/parity/normalise.json: the one reviewed list of what the comparison ignores.
type Rules struct {
	ResponseKeys []KeyRule    `json:"response_keys"`
	Columns      []ColumnRule `json:"columns"`
	// AddedColumns are columns a migration added after the Rust reference was retired, so no
	// recorded row has them. A column is left out of a row only while it is NULL; any value is
	// compared, so a scenario that starts to exercise it fails until its expectation is reviewed.
	AddedColumns []ColumnRule `json:"added_columns"`
	Tables       []TableRule  `json:"tables"`
	Jitter       []JitterRule `json:"jitter"`
	RowFilters   []RowFilter  `json:"row_filters"`
	JSONColumns  []ColumnRule `json:"json_columns"`
	// TickKeys masks the jittered instant a recurring job's idempotency key ends with.
	TickKeys []TickRule `json:"tick_keys"`
	// JSONKeys drops one top-level member of a JSON column.
	JSONKeys []JSONKeyRule `json:"json_keys"`
	// IgnoredBodies lists request paths whose answer body is not compared, only the status.
	IgnoredBodies []BodyRule `json:"ignored_bodies"`
	// URLKeys names response members holding a URL that points at the fake SSO of one backend.
	URLKeys []URLRule `json:"url_keys"`
	// QuiesceIgnore is a pattern on outbox idempotency keys of work the other backend does not
	// have and that never settles here (an open gap); the wait for background work skips it.
	QuiesceIgnore string `json:"quiesce_ignore"`
	// RetryJitter bounds the instant a failed attempt is retried at: the back-off is exponential
	// with equal jitter, so the exact instant is random in both backends.
	RetryJitter []RetryJitterRule `json:"retry_jitter"`
	// Sealed names columns that hold a credential each backend sealed with its own format and a
	// random nonce, so the stored bytes can never be equal. They are compared by what they open to.
	Sealed []SealedRule `json:"sealed"`

	// opener is the running backend's own way to open a sealed credential; set by NewBackend.
	opener func(plainBinding map[string]any, keyID string, sealed []byte) (plain string, current bool, err error)
}

// SealedRule is one sealed column: the ciphertext, the column naming the key that sealed it and the
// columns of the row it is bound to (grant, workspace, character, in that order).
type SealedRule struct {
	Table      string   `json:"table"`
	Ciphertext string   `json:"ciphertext"`
	Key        string   `json:"key"`
	Bound      []string `json:"bound"`
	Reason     string   `json:"reason"`
}

// RetryJitterRule: a retry is due between half and the whole of base*2^attempt (capped at max) after
// the attempt finished. A value inside that window is masked; one outside it stays visible, so a
// backend that waits too long or too short still differs.
type RetryJitterRule struct {
	Table   string `json:"table"`
	Column  string `json:"column"`
	From    string `json:"from"`
	Attempt string `json:"attempt"`
	BaseMs  int64  `json:"base_ms"`
	MaxMs   int64  `json:"max_ms"`
	Reason  string `json:"reason"`
}

func (r *Rules) applyRetryJitter(table string, row map[string]any) {
	for _, j := range r.RetryJitter {
		if j.Table != table {
			continue
		}
		at, ok1 := row[j.Column].(int64)
		from, ok2 := row[j.From].(int64)
		attempt, ok3 := row[j.Attempt].(int64)
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		raw := float64(j.BaseMs)
		for i := int64(0); i < attempt && raw < float64(j.MaxMs); i++ {
			raw *= 2
		}
		raw = math.Min(raw, float64(j.MaxMs))
		if at >= from+int64(math.Round(raw*0.5)) && at <= from+int64(raw) {
			row[j.Column] = "<within the retry window>"
		}
	}
}

// openSealed replaces a sealed credential by what it opens to ("sealed(plaintext)") and the key id by
// whether it is the current key; a value that does not open (the placeholder of the snapshot, a
// credential of another backend) becomes "unopenable". The comparison then proves that both
// backends stored the same refresh token under a key they can use.
func (r *Rules) openSealed(table string, row map[string]any) {
	if r.opener == nil {
		return
	}
	for _, sr := range r.Sealed {
		if sr.Table != table {
			continue
		}
		raw, _ := row[sr.Ciphertext].(string)
		keyID, _ := row[sr.Key].(string)
		b, err := hex.DecodeString(strings.TrimPrefix(raw, "0x"))
		if err != nil {
			continue
		}
		plain, current, err := r.opener(row, keyID, b)
		switch {
		case err != nil:
			row[sr.Ciphertext], row[sr.Key] = "unopenable", "unopenable"
		case current:
			row[sr.Ciphertext], row[sr.Key] = "sealed("+plain+")", "current key"
		default:
			row[sr.Ciphertext], row[sr.Key] = "sealed("+plain+")", "previous key"
		}
	}
}

// JSONKeyRule drops one top-level member of a JSON column (it is a ColumnRule that names a member).
type JSONKeyRule struct {
	Table  string `json:"table"`
	Column string `json:"column"`
	Key    string `json:"key"`
	Reason string `json:"reason"`
}

// TickRule names the tables whose rows carry the key of a scheduled run, "<job>@<instant>". The
// scheduler spreads the instant by up to a tenth of the interval, so it differs between backends
// and between runs. Pattern has one group: the instant. An instant equal to the scenario's start
// is a run that was due at start-up and stays; a later one up to now is masked, in the key column
// and in the envelope's key and scheduled_for.
type TickRule struct {
	Tables  []string `json:"tables"`
	Pattern string   `json:"pattern"`
	Reason  string   `json:"reason"`
}

func (r *Rules) maskTicks(table string, row map[string]any, start, now int64) {
	for _, t := range r.TickKeys {
		listed := false
		for _, name := range t.Tables {
			listed = listed || name == table
		}
		if !listed {
			continue
		}
		re := regexp.MustCompile(t.Pattern)
		mask := func(key string) (string, bool) {
			m := re.FindStringSubmatchIndex(key)
			if m == nil || len(m) < 4 {
				return key, false
			}
			n, err := strconv.ParseInt(key[m[2]:m[3]], 10, 64)
			if err != nil || n <= start || n > now {
				return key, false
			}
			return key[:m[2]] + "<tick>" + key[m[3]:], true
		}
		masked := false
		if k, ok := row["idempotency_key"].(string); ok {
			row["idempotency_key"], masked = mask(k)
		}
		if env, ok := row["envelope"].(map[string]any); ok {
			if k, ok := env["idempotency_key"].(string); ok {
				var m2 bool
				env["idempotency_key"], m2 = mask(k)
				masked = masked || m2
			}
			if masked {
				env["scheduled_for"] = "<tick>"
			}
		}
	}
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
	// Gap, when set, names a known gap (known-gaps.json): the filter hides what that gap leaves
	// out, and is off in the strict run.
	Gap     string `json:"gap,omitempty"`
	Table   string `json:"table"`
	Column  string `json:"column"`
	Pattern string `json:"pattern"`
	Reason  string `json:"reason"`
	// LaterRuns narrows the filter to runs of a schedule due after the scenario's first instant:
	// the pattern's first group is the instant the run was due, and a run due at the first instant
	// stays compared. The scheduler spreads every later run by up to a tenth of the interval at
	// random, so which step a run falls in differs between two runs of one backend.
	LaterRuns bool `json:"later_runs,omitempty"`
}

func (r *Rules) filtered(table string, row map[string]any, start int64) bool {
	for _, f := range r.RowFilters {
		if f.Table != table || (f.Gap != "" && !gapOpen(f.Gap)) {
			continue
		}
		v, ok := row[f.Column].(string)
		if !ok {
			continue
		}
		m := regexp.MustCompile(f.Pattern).FindStringSubmatch(v)
		if m == nil {
			continue
		}
		if f.LaterRuns {
			due, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil || due <= start {
				continue
			}
		}
		return true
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
	// AnyValue (added columns only) leaves the column out of a row whatever it holds, not only
	// while it is NULL. Use it when a reviewed scenario exercises the column and the recorded
	// Rust result cannot have it; the rule that fills it must then be proved by Go tests.
	AnyValue bool `json:"any_value"`
}

// TableRule leaves one table out of the durable state.
type TableRule struct {
	// Gap names a known gap this rule hides (see RowFilter).
	Gap    string `json:"gap,omitempty"`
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
	for _, c := range r.AddedColumns {
		if c.Reason == "" {
			return fmt.Errorf("added column rule %s.%s needs a reason", c.Table, c.Column)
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
		re, err := regexp.Compile(f.Pattern)
		if err != nil {
			return err
		}
		if f.LaterRuns && re.NumSubexp() < 1 {
			return fmt.Errorf("row filter on %s: later_runs needs a pattern with a group for the instant", f.Table)
		}
	}
	for _, t := range r.Tables {
		if t.Reason == "" {
			return fmt.Errorf("table rule %s needs a reason", t.Table)
		}
	}
	for _, t := range r.TickKeys {
		if t.Reason == "" {
			return fmt.Errorf("tick rule %q needs a reason", t.Pattern)
		}
		if _, err := regexp.Compile(t.Pattern); err != nil {
			return err
		}
	}
	for _, k := range r.JSONKeys {
		if k.Reason == "" || business.MatchString(k.Key) {
			return fmt.Errorf("json key rule %s.%s.%s needs a reason and may not name a business value", k.Table, k.Column, k.Key)
		}
	}
	for _, u := range r.URLKeys {
		if u.Reason == "" || business.MatchString(u.Key) {
			return fmt.Errorf("url rule %q needs a reason", u.Key)
		}
	}
	for _, j := range r.RetryJitter {
		if j.Reason == "" || j.Table != "job_executions" || j.BaseMs <= 0 || j.MaxMs < j.BaseMs {
			return fmt.Errorf("retry jitter rule %s.%s needs a reason, a base and a cap and is allowed on job_executions only", j.Table, j.Column)
		}
	}
	for _, sr := range r.Sealed {
		if sr.Reason == "" || sr.Table == "" || sr.Ciphertext == "" || sr.Key == "" || len(sr.Bound) != 3 {
			return fmt.Errorf("sealed rule on %s needs a reason, the columns and the three binding columns", sr.Table)
		}
	}
	for _, b := range r.IgnoredBodies {
		if b.Reason == "" {
			return fmt.Errorf("ignored body %q needs a reason", b.Path)
		}
	}
	return nil
}

// dropsAddedColumn reports whether the column is an added one that this row leaves out: one holding
// NULL, or any value when the rule says AnyValue.
func (r *Rules) dropsAddedColumn(table, column string, value any) bool {
	for _, c := range r.AddedColumns {
		if c.Table == table && c.Column == column {
			return value == nil || c.AnyValue
		}
	}
	return false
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
	for _, k := range r.JSONKeys {
		if k.Table != table {
			continue
		}
		if m, ok := row[k.Column].(map[string]any); ok {
			delete(m, k.Key)
		}
	}
}

func (r *Rules) dropsTable(table string) bool {
	for _, t := range r.Tables {
		if t.Table == table && (t.Gap == "" || gapOpen(t.Gap)) {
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
