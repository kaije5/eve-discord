package sqlcheck_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func summarize(fs []sqlcheck.Finding) string {
	var out []string
	for _, f := range fs {
		out = append(out, fmt.Sprintf("%s:%s", f.File, f.Rule))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// Each rule has a fixture that breaks exactly it: the scanner is shown to fail, not only to pass.
func TestScanFindsEveryKindOfViolation(t *testing.T) {
	fs, err := sqlcheck.Scan("testdata/bad", sqlcheck.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"database_sql.go:forbidden-import",
		"nonliteral.go:non-literal-sql",         // pg.Static("bad.built", prefix+"FROM t")
		"nonliteral.go:non-literal-sql",         // pg.Static(dynamicName, ...)
		"nonliteral.go:non-literal-sql",         // pg.Variant{SQL: prefix + "x"}
		"nonliteral.go:sql-outside-declaration", // const prefix = "SELECT 1 ": a fragment is SQL text too
		"production_uses_test_helper.go:test-helper-in-production",
		"rawsql.go:forbidden-import",
		"rawsql.go:sql-outside-declaration",
	}
	if got := summarize(fs); got != strings.Join(want, "\n") {
		t.Fatalf("findings:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	for _, f := range fs {
		if f.Line == 0 || f.Detail == "" {
			t.Errorf("finding without a line or detail: %+v", f)
		}
	}
}

func TestScanAcceptsLiteralDeclarationsProseAndTests(t *testing.T) {
	fs, err := sqlcheck.Scan("testdata/good", sqlcheck.Policy{})
	if err != nil || len(fs) != 0 {
		t.Fatalf("findings %v err %v", fs, err)
	}
}

func TestPolicyAllowsNamedPackagesToHoldDriverCodeAndRawSQL(t *testing.T) {
	fs, err := sqlcheck.Scan("testdata/bad", sqlcheck.Policy{
		DriverDirs: []string{"."}, RawSQLDirs: []string{"."}, TestHelperDirs: []string{"."},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := summarize(fs); strings.Contains(got, "forbidden-import") || strings.Contains(got, "sql-outside") || strings.Contains(got, "test-helper") {
		t.Fatalf("allowed directories were still reported:\n%s", got)
	}
	if !strings.Contains(summarize(fs), "non-literal-sql") {
		t.Fatal("a non-literal declaration is never allowed, whatever the directory")
	}
}

// The real tree: no SQL outside a declaration, no driver import outside the three packages that
// implement the database layer, no test helper in production code.
func TestTheRepositoryHasNoUnclassifiedSQL(t *testing.T) {
	fs, err := sqlcheck.Scan("../../..", sqlcheck.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 0 {
		t.Fatalf("unclassified SQL or driver use:\n%s", summarize(fs))
	}
}
