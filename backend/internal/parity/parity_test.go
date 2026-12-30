package parity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/compare"
)

func scenarios(t *testing.T) map[string]compare.Scenario {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot(), "contracts", "parity", "scenarios", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no scenarios: %v", err)
	}
	out := map[string]compare.Scenario{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		var sc compare.Scenario
		if err := dec.Decode(&sc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		out[sc.Name] = sc
	}
	return out
}

func names(m map[string]compare.Scenario) []string {
	var n []string
	for k := range m {
		n = append(n, k)
	}
	sort.Strings(n)
	return n
}

func run(t *testing.T, kind Kind, sc compare.Scenario) compare.Result {
	t.Helper()
	rules, err := LoadRules()
	if err != nil {
		t.Fatal(err)
	}
	b := NewBackend(t, kind, rules, os.Getenv("PARITY_RUST_SERVER"))
	res, err := compare.Run(context.Background(), sc, b)
	if err != nil {
		t.Fatalf("%s run of %q: %v\nlogs:\n%s", kind, sc.Name, err, tail(b.Logs()))
	}
	if dir := os.Getenv("PARITY_DUMP"); dir != "" {
		raw, _ := json.MarshalIndent(res, "", " ")
		_ = os.WriteFile(filepath.Join(dir, sc.Name+"."+string(kind)+".json"), raw, 0o644)
	}
	return res
}

// TestGoIsDeterministic runs every scenario twice against Go: two disposable databases, same
// snapshot. Any difference is incidental noise the rules do not yet declare.
func TestGoIsDeterministic(t *testing.T) {
	// It costs two Go runs per scenario; it runs where the Rust comparison runs (the parity job and
	// a developer who built the reference), and anywhere with PARITY_DETERMINISM=1.
	if os.Getenv("PARITY_RUST_SERVER") == "" && os.Getenv("PARITY_DETERMINISM") == "" {
		t.Skip("set PARITY_RUST_SERVER or PARITY_DETERMINISM=1 to run every scenario twice against Go")
	}
	all := scenarios(t)
	for _, n := range names(all) {
		sc := all[n]
		t.Run(n, func(t *testing.T) {
			a, b := run(t, Go, sc), run(t, Go, sc)
			if d := compare.Diff(a, b); len(d) > 0 {
				t.Fatalf("Go differs from Go:\n%s", strings.Join(d, "\n"))
			}
		})
	}
}

// TestParityWithRust compares Go with the Rust reference on every scenario.
func TestParityWithRust(t *testing.T) {
	if os.Getenv("PARITY_RUST_SERVER") == "" {
		if os.Getenv("PARITY_REQUIRED") != "" {
			t.Fatal("PARITY_REQUIRED is set but PARITY_RUST_SERVER is not: build the reference with scripts/parity-rust.sh")
		}
		t.Skip("PARITY_RUST_SERVER is not set (scripts/parity-rust.sh builds it)")
	}
	all := scenarios(t)
	for _, n := range names(all) {
		sc := all[n]
		t.Run(n, func(t *testing.T) {
			rust, goRes := run(t, Rust, sc), run(t, Go, sc)
			if d := compare.Diff(rust, goRes); len(d) > 0 {
				t.Fatalf("Rust (a) differs from Go (b):\n%s", strings.Join(d, "\n"))
			}
		})
	}
}
