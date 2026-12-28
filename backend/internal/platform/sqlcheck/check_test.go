package sqlcheck_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

// Declared here, these are test-only statements; the tests hand them to Build explicitly.
var (
	cOutbox = pg.Static("test.check.outbox", `SELECT id, queue, status, available_at FROM outbox WHERE status = $1 AND queue = ANY($2)`)
	cClaim  = pg.Static("test.check.claim", `UPDATE outbox SET status = 'published' WHERE id = $1 AND status = 'pending'`)
	cOrder  = pg.NewFamily("test.check.order",
		pg.Variant{Key: "asc", SQL: `SELECT id FROM outbox ORDER BY id`},
		pg.Variant{Key: "desc", SQL: `SELECT id FROM outbox ORDER BY id DESC`})
	cBad = pg.Static("test.check.bad", `SELECT no_such_column FROM outbox`)
)

func infos(names ...string) []pg.Info {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var out []pg.Info
	for _, i := range pg.Registered() {
		if want[i.Name] {
			out = append(out, i)
		}
	}
	return out
}

func migratedPool(t *testing.T) *pg.Pool {
	t.Helper()
	db := pgtest.Migrated(t)
	p, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 2, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 10 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestBuildPreparesEveryStatementAgainstAMigratedDatabaseAndRecordsItsShape(t *testing.T) {
	p := migratedPool(t)
	m, err := sqlcheck.Build(context.Background(), p, infos("test.check.outbox", "test.check.claim", "test.check.order/asc", "test.check.order/desc"))
	if err != nil {
		t.Fatal(err)
	}
	e := m.Statements["test.check.outbox"]
	if strings.Join(e.Params, ",") != "text,_int8" && strings.Join(e.Params, ",") != "text,_text" {
		t.Errorf("params %v", e.Params)
	}
	if len(e.Columns) != 4 || e.Columns[0] != "id:int8" || !strings.HasPrefix(e.Columns[3], "available_at:") {
		t.Errorf("columns %v", e.Columns)
	}
	if got := m.Statements["test.check.order/desc"]; got.Family != "test.check.order" || len(got.SQLSHA256) != 64 {
		t.Errorf("family variant entry %+v", got)
	}
	if c := m.Statements["test.check.claim"]; len(c.Columns) != 0 || len(c.Params) != 1 {
		t.Errorf("a statement without a result: %+v", c)
	}
}

func TestBuildNamesEveryStatementTheServerCannotPrepare(t *testing.T) {
	p := migratedPool(t)
	_, err := sqlcheck.Build(context.Background(), p, infos("test.check.claim", "test.check.bad"))
	if err == nil || !strings.Contains(err.Error(), "test.check.bad") || strings.Contains(err.Error(), "test.check.claim") {
		t.Fatalf("err = %v", err)
	}
}

func TestCompareReportsEveryKindOfDifference(t *testing.T) {
	base := sqlcheck.Manifest{Statements: map[string]sqlcheck.Entry{
		"a": {SQLSHA256: "11", Params: []string{"int8"}, Columns: []string{"id:int8"}},
		"b": {SQLSHA256: "22"},
		"c": {SQLSHA256: "33", Columns: []string{"x:text"}},
		"d": {SQLSHA256: "44"},
	}}
	got := sqlcheck.Manifest{Statements: map[string]sqlcheck.Entry{
		"a": {SQLSHA256: "11", Params: []string{"int8"}, Columns: []string{"id:int8"}}, // same
		"b": {SQLSHA256: "99"},                                                         // text changed
		"c": {SQLSHA256: "33", Columns: []string{"x:varchar"}},                         // shape changed
		"e": {SQLSHA256: "55"},                                                         // not in the manifest
	}}
	diff := strings.Join(sqlcheck.Compare(base, got), "\n")
	for _, want := range []string{"b: the SQL text changed", "c: the result columns changed", "d: in the manifest but no longer declared", "e: declared but not in the manifest"} {
		if !strings.Contains(diff, want) {
			t.Errorf("missing %q in:\n%s", want, diff)
		}
	}
	if strings.Contains(diff, "a:") {
		t.Errorf("an unchanged statement was reported:\n%s", diff)
	}
	if len(sqlcheck.Compare(base, base)) != 0 {
		t.Error("identical manifests differ")
	}
}

func TestManifestFileRoundTripsAndIsStable(t *testing.T) {
	m := sqlcheck.Manifest{Statements: map[string]sqlcheck.Entry{"z": {SQLSHA256: "1"}, "a": {SQLSHA256: "2", Params: []string{"text"}}}}
	path := filepath.Join(t.TempDir(), "m.json")
	if err := sqlcheck.Save(path, m); err != nil {
		t.Fatal(err)
	}
	back, err := sqlcheck.Load(path)
	if err != nil || len(sqlcheck.Compare(m, back)) != 0 {
		t.Fatalf("round trip: %v %v", err, sqlcheck.Compare(m, back))
	}
	second := filepath.Join(t.TempDir(), "m2.json")
	if err := sqlcheck.Save(second, back); err != nil {
		t.Fatal(err)
	}
	a, b := readFile(t, path), readFile(t, second)
	if a != b || strings.Index(a, `"a"`) > strings.Index(a, `"z"`) {
		t.Fatalf("output is not deterministic and sorted:\n%s", a)
	}
}

func TestMissingNamesProductionStatementsAndVariantsThatNeverRan(t *testing.T) {
	declared := []pg.Info{
		{Name: "store.a", Package: "p/store"},
		{Name: "store.b", Package: "p/store"},
		{Name: "store.fam/x", Package: "p/store", Family: "store.fam"},
		{Name: "store.fam/y", Package: "p/store", Family: "store.fam"},
		{Name: "other.c", Package: "p/other"},
		{Name: "test.only", Package: "p/store", TestOnly: true},
	}
	counts := map[string]uint64{"store.a": 3, "store.fam/x": 1}
	got := strings.Join(sqlcheck.Missing(counts, declared, "p/store"), ",")
	if got != "store.b,store.fam/y" {
		t.Fatalf("missing = %q: a statement of another package or a test-only one was counted, or a variant was forgotten", got)
	}
	if m := sqlcheck.Missing(map[string]uint64{"store.a": 1, "store.b": 1, "store.fam/x": 1, "store.fam/y": 1}, declared, "p/store"); len(m) != 0 {
		t.Fatalf("everything ran but %v is missing", m)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRustMapRules(t *testing.T) {
	good := []sqlcheck.RustRow{
		{ID: "aa", Kind: "static", Module: "inventory", Disposition: "unported", Target: "inventory"},
		{ID: "bb", Kind: "static", Module: "platform", Disposition: "go", Target: "outbox.claim"},
		{ID: "dyn:f.rs::g", Kind: "dynamic", Module: "platform", Disposition: "retired", Rationale: "replaced by X"},
		{ID: "go:store.new", Kind: "new", Module: "platform", Disposition: "new", Rationale: "added in Go"},
	}
	static, dynamic, goNames := []string{"aa", "bb"}, []string{"dyn:f.rs::g"}, []string{"outbox.claim", "store.new"}
	if p := sqlcheck.CheckRustMap(good, static, dynamic, goNames); len(p) != 0 {
		t.Fatalf("a valid map was refused: %v", p)
	}
	cases := map[string]func() []string{
		"an unmapped Rust statement": func() []string { return sqlcheck.CheckRustMap(good[1:], static, dynamic, goNames) },
		"an unknown row": func() []string {
			return sqlcheck.CheckRustMap(append([]sqlcheck.RustRow{{ID: "zz", Kind: "static", Disposition: "unported", Target: "x", Module: "x"}}, good...), static, dynamic, goNames)
		},
		"a duplicate row": func() []string {
			return sqlcheck.CheckRustMap(append([]sqlcheck.RustRow{good[0]}, good...), static, dynamic, goNames)
		},
		"a go target that is not declared": func() []string {
			r := append([]sqlcheck.RustRow(nil), good...)
			r[1].Target = "no.such.statement"
			return sqlcheck.CheckRustMap(r, static, dynamic, goNames)
		},
		"a retirement without rationale": func() []string {
			r := append([]sqlcheck.RustRow(nil), good...)
			r[2].Rationale = ""
			return sqlcheck.CheckRustMap(r, static, dynamic, goNames)
		},
		"an unported row without an owner": func() []string {
			r := append([]sqlcheck.RustRow(nil), good...)
			r[0].Target = ""
			return sqlcheck.CheckRustMap(r, static, dynamic, goNames)
		},
		"an unknown disposition": func() []string {
			r := append([]sqlcheck.RustRow(nil), good...)
			r[0].Disposition = "later"
			return sqlcheck.CheckRustMap(r, static, dynamic, goNames)
		},
		"a Go statement nobody maps": func() []string {
			return sqlcheck.CheckRustMap(good, static, dynamic, append([]string{"orphan.stmt"}, goNames...))
		},
	}
	for name, f := range cases {
		if len(f()) == 0 {
			t.Errorf("%s was accepted", name)
		}
	}
}
