package app_test

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore" // declares SQL
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

// This test binary links every package that declares production SQL, so the statement registry is
// complete here. A package that declares statements must be imported by the composition root or
// listed above; the manifest comparison fails until it is.

const (
	goManifest  = "../../../contracts/sql/go-statements.json"
	rustMapFile = "../../../contracts/sql/rust-statements.csv"
	rustStatic  = "../../../sql/checked-queries.json"
	rustChecked = "../../../crates/platform-storage/tests/checked_sql.rs"
	rustDynamic = "../../../contracts/frozen/rust-dynamic-statements.txt"
)

// Every production statement is prepared on a freshly migrated database and compared with the
// committed manifest: a changed text, parameter type or result column fails until the manifest
// is regenerated and the diff reviewed (UPDATE_SQL_MANIFEST=1).
func TestEveryDeclaredStatementPreparesAndMatchesTheManifest(t *testing.T) {
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 2, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	got, err := sqlcheck.Build(context.Background(), pool, sqlcheck.Production(pg.Registered()))
	if err != nil {
		t.Fatalf("statements the server cannot prepare:\n%v", err)
	}
	if os.Getenv("UPDATE_SQL_MANIFEST") != "" {
		if err := sqlcheck.Save(goManifest, got); err != nil {
			t.Fatal(err)
		}
		t.Skip("go-statements.json rewritten; review the diff")
	}
	want, err := sqlcheck.Load(goManifest)
	if err != nil {
		t.Fatal(err)
	}
	if diff := sqlcheck.Compare(want, got); len(diff) > 0 {
		t.Fatalf("the statements differ from contracts/sql/go-statements.json:\n  %s\nrun: UPDATE_SQL_MANIFEST=1 go test ./internal/app -run Manifest", strings.Join(diff, "\n  "))
	}
}

// Every statement of the Rust reference has a disposition: a Go statement, the module that will
// port it, or a documented retirement.
func TestEveryRustStatementHasADisposition(t *testing.T) {
	rawStatic, err := os.ReadFile(rustStatic)
	if err != nil {
		t.Skipf("the Rust reference is not in this checkout: %v", err)
	}
	var static map[string]json.RawMessage
	if err := json.Unmarshal(rawStatic, &static); err != nil {
		t.Fatal(err)
	}
	var staticIDs []string
	for id := range static {
		staticIDs = append(staticIDs, id)
	}
	frozen, err := os.ReadFile(rustDynamic)
	if err != nil {
		t.Fatal(err)
	}
	var dynamicIDs []string
	for _, l := range strings.Split(string(frozen), "\n") {
		if strings.HasPrefix(l, "dyn:") {
			dynamicIDs = append(dynamicIDs, l)
		}
	}
	if len(staticIDs) < 500 || len(dynamicIDs) < 20 {
		t.Fatalf("read %d static and %d dynamic statements; the reference parsers are broken", len(staticIDs), len(dynamicIDs))
	}
	rows, err := sqlcheck.LoadRustMap(rustMapFile)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := sqlcheck.Load(goManifest)
	if err != nil {
		t.Fatal(err)
	}
	var goNames []string
	for n := range manifest.Statements {
		goNames = append(goNames, n)
	}
	sort.Strings(goNames)
	if problems := sqlcheck.CheckRustMap(rows, staticIDs, dynamicIDs, goNames); len(problems) > 0 {
		t.Fatalf("%d problems in contracts/sql/rust-statements.csv:\n  %s", len(problems), strings.Join(problems, "\n  "))
	}
}

// While the Rust sources are still in the repository, the frozen list of dynamic statements must
// equal them. The test is deleted with the Rust build (G08 retirement change).
func TestFrozenRustDynamicStatementsMatchTheRustSources(t *testing.T) {
	src, err := os.ReadFile(rustChecked)
	if err != nil {
		t.Skipf("the Rust sources are not in this checkout: %v", err)
	}
	want := map[string]bool{}
	for _, m := range regexp.MustCompile(`file:\s*"([^"]+)",\s*function:\s*"([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		want["dyn:"+m[1]+"::"+m[2]] = true
	}
	frozen, err := os.ReadFile(rustDynamic)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(frozen), "\n") {
		if strings.HasPrefix(l, "dyn:") {
			if !want[l] {
				t.Errorf("frozen statement %s is not in the Rust sources", l)
			}
			delete(want, l)
		}
	}
	for k := range want {
		t.Errorf("Rust statement %s is missing from the frozen list", k)
	}
}
