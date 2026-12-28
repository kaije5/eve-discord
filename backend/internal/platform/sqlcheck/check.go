package sqlcheck

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Describer prepares a declared statement on a database and reports its shape. *pg.Pool does.
type Describer interface {
	Describe(ctx context.Context, st pg.Stmt) (pg.Shape, error)
}

// Entry is what the manifest records for one statement: a hash of its text, so any edit forces a
// review, and the parameter and result types the server reports, so a change of shape is visible.
type Entry struct {
	SQLSHA256 string   `json:"sql_sha256"`
	Family    string   `json:"family,omitempty"`
	Params    []string `json:"params"`
	Columns   []string `json:"columns"`
}

// Manifest is the committed inventory of production statements (contracts/sql/go-statements.json).
type Manifest struct {
	Statements map[string]Entry `json:"statements"`
}

// Production keeps the statements declared outside test files.
func Production(infos []pg.Info) []pg.Info {
	var out []pg.Info
	for _, i := range infos {
		if !i.TestOnly {
			out = append(out, i)
		}
	}
	return out
}

// Build prepares every statement on the database behind d and records its shape. The database
// must have the shared migration history, as a deployment does. It reports every statement the
// server cannot prepare, not only the first.
func Build(ctx context.Context, d Describer, infos []pg.Info) (Manifest, error) {
	m := Manifest{Statements: map[string]Entry{}}
	var problems []string
	for _, i := range infos {
		st, ok := pg.Lookup(i.Name)
		if !ok {
			problems = append(problems, i.Name+": not declared")
			continue
		}
		shape, err := d.Describe(ctx, st)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: the server cannot prepare it: %v", i.Name, err))
			continue
		}
		sum := sha256.Sum256([]byte(i.SQL))
		e := Entry{SQLSHA256: hex.EncodeToString(sum[:]), Family: i.Family, Params: append([]string{}, shape.Params...), Columns: []string{}}
		for _, c := range shape.Columns {
			e.Columns = append(e.Columns, c.Name+":"+c.Type)
		}
		m.Statements[i.Name] = e
	}
	if len(problems) > 0 {
		return m, errors.New(strings.Join(problems, "\n"))
	}
	return m, nil
}

// Compare lists the differences between the committed manifest and the one built from the code.
func Compare(want, got Manifest) []string {
	var out []string
	names := map[string]bool{}
	for n := range want.Statements {
		names[n] = true
	}
	for n := range got.Statements {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		w, inWant := want.Statements[n]
		g, inGot := got.Statements[n]
		switch {
		case !inGot:
			out = append(out, n+": in the manifest but no longer declared")
		case !inWant:
			out = append(out, n+": declared but not in the manifest")
		default:
			if w.SQLSHA256 != g.SQLSHA256 {
				out = append(out, n+": the SQL text changed")
			}
			if strings.Join(w.Params, ",") != strings.Join(g.Params, ",") {
				out = append(out, n+": the parameter types changed")
			}
			if strings.Join(w.Columns, ",") != strings.Join(g.Columns, ",") {
				out = append(out, n+": the result columns changed")
			}
		}
	}
	return out
}

// Load reads a manifest file.
func Load(path string) (Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("%s: %w", path, err)
	}
	if m.Statements == nil {
		m.Statements = map[string]Entry{}
	}
	return m, nil
}

// Save writes a manifest with sorted keys, so a regeneration produces a reviewable diff.
func Save(path string, m Manifest) error {
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// Missing returns the production statements and family variants declared by pkg that never ran
// successfully, according to counts (pg.ExecutionCounts). A variant is judged on its own: a
// family counts as covered only when every variant ran.
func Missing(counts map[string]uint64, declared []pg.Info, pkg string) []string {
	var out []string
	for _, i := range declared {
		if !i.TestOnly && i.Package == pkg && counts[i.Name] == 0 {
			out = append(out, i.Name)
		}
	}
	sort.Strings(out)
	return out
}

// Main is a TestMain for a package that declares statements: after the tests pass, it fails the
// run when a statement declared by the package never ran. Without a database (a local run with
// TEST_POSTGRES_URL unset, where the database tests skip) or with a -run filter there is no
// evidence to judge, and the check is skipped with a note. In CI a missing database fails the
// tests themselves.
func Main(m *testing.M) {
	pc, _, _, _ := runtime.Caller(1)
	pkg := packageOf(runtime.FuncForPC(pc).Name())
	code := m.Run()
	if code == 0 {
		code = judge(pkg)
	}
	os.Exit(code)
}

func packageOf(fn string) string {
	slash := strings.LastIndex(fn, "/")
	dot := strings.Index(fn[slash+1:], ".")
	if dot < 0 {
		return fn
	}
	return strings.TrimSuffix(fn[:slash+1+dot], "_test")
}

func judge(pkg string) int {
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
		fmt.Fprintln(os.Stderr, "sqlcheck: -run filter set; execution evidence not judged")
		return 0
	}
	if os.Getenv("TEST_POSTGRES_URL") == "" && os.Getenv("CI") == "" {
		fmt.Fprintln(os.Stderr, "sqlcheck: no database configured; execution evidence not judged")
		return 0
	}
	missing := Missing(pg.ExecutionCounts(), pg.Registered(), pkg)
	if len(missing) == 0 {
		return 0
	}
	fmt.Fprintf(os.Stderr, "sqlcheck: %s declares statements that no test executed:\n  %s\n", pkg, strings.Join(missing, "\n  "))
	return 1
}

// RustRow maps one statement of the Rust reference (or a Go-only statement) to its disposition.
type RustRow struct {
	ID          string // static: hash in sql/checked-queries.json; dynamic: dyn:<file>::<function>; new: go:<name>
	Kind        string // static, dynamic or new
	Module      string
	Disposition string // go (ported), unported (owned by a later wave), retired, new (Go only)
	Target      string // go: the Go statement; unported: the owning module
	Rationale   string
}

// LoadRustMap reads contracts/sql/rust-statements.csv.
func LoadRustMap(path string) ([]RustRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var out []RustRow
	for i, r := range recs {
		if i == 0 {
			continue
		}
		if len(r) != 6 {
			return nil, fmt.Errorf("%s: row %d has %d fields, want 6", path, i+1, len(r))
		}
		out = append(out, RustRow{ID: r[0], Kind: r[1], Module: r[2], Disposition: r[3], Target: r[4], Rationale: r[5]})
	}
	return out, nil
}

// CheckRustMap returns the problems in the map: a Rust statement without a row, a row for
// nothing, a duplicate, a Go target that is not declared, a retirement without rationale, an
// unported row without an owner, and a Go statement that no row accounts for.
func CheckRustMap(rows []RustRow, static, dynamic, goNames []string) []string {
	var out []string
	known := map[string]string{}
	for _, id := range static {
		known[id] = "static"
	}
	for _, id := range dynamic {
		known[id] = "dynamic"
	}
	goSet := map[string]bool{}
	for _, n := range goNames {
		goSet[n] = true
	}
	seen := map[string]bool{}
	accounted := map[string]bool{}
	for _, r := range rows {
		if seen[r.ID] {
			out = append(out, r.ID+": listed twice")
			continue
		}
		seen[r.ID] = true
		if r.Disposition == "new" {
			name := strings.TrimPrefix(r.ID, "go:")
			switch {
			case r.Kind != "new" || !strings.HasPrefix(r.ID, "go:"):
				out = append(out, r.ID+": a Go-only row must have kind new and an id go:<name>")
			case !goSet[name]:
				out = append(out, r.ID+": names a Go statement that is not declared")
			case strings.TrimSpace(r.Rationale) == "":
				out = append(out, r.ID+": a Go-only statement needs a rationale")
			}
			accounted[name] = true
			continue
		}
		kind, ok := known[r.ID]
		if !ok {
			out = append(out, r.ID+": not a statement of the Rust reference")
			continue
		}
		if r.Kind != kind {
			out = append(out, fmt.Sprintf("%s: kind %q, the reference says %q", r.ID, r.Kind, kind))
		}
		switch r.Disposition {
		case "go":
			if !goSet[r.Target] {
				out = append(out, fmt.Sprintf("%s: the Go statement %q is not declared", r.ID, r.Target))
			}
			accounted[r.Target] = true
		case "unported":
			if strings.TrimSpace(r.Target) == "" || strings.TrimSpace(r.Module) == "" {
				out = append(out, r.ID+": an unported statement must name the module that will port it")
			}
		case "retired":
			if strings.TrimSpace(r.Rationale) == "" {
				out = append(out, r.ID+": a retirement needs a rationale")
			}
		default:
			out = append(out, fmt.Sprintf("%s: unknown disposition %q", r.ID, r.Disposition))
		}
	}
	for id := range known {
		if !seen[id] {
			out = append(out, id+": a Rust statement with no row")
		}
	}
	for n := range goSet {
		if !accounted[n] {
			out = append(out, n+": a Go statement that no row accounts for")
		}
	}
	sort.Strings(out)
	return out
}
