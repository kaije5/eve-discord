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
	b := NewBackend(t, kind, rules)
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
	// It costs two Go runs per scenario, so it runs on request: PARITY_DETERMINISM=1.
	if os.Getenv("PARITY_DETERMINISM") == "" {
		t.Skip("set PARITY_DETERMINISM=1 to run every scenario twice against Go")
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

// goldenDir holds the recorded results of the pinned Rust reference (G08): one file per scenario,
// the normalised Result of the Rust run. They are the independent expected cases that outlive the
<<<<<<< HEAD
// Rust build: TestGoMatchesRecordedRustReference needs no Rust. The files are frozen: the Rust
// reference is retired, so a change to one is a reviewed change of expected behaviour, never a
// re-recording from Go.
=======
// Rust build: TestGoMatchesRecordedRustReference needs no Rust.
>>>>>>> origin/main
func goldenDir() string { return filepath.Join(repoRoot(), "contracts", "parity", "golden") }

func goldenBytes(t *testing.T, res compare.Result) []byte {
	t.Helper()
	raw, err := json.MarshalIndent(res, "", " ")
	if err != nil {
		t.Fatal(err)
<<<<<<< HEAD
=======
	}
	return append(raw, '\n')
}

// roundTrip puts a Result through JSON, the form the golden files hold, so numbers and maps compare
// the same on both sides.
func roundTrip(t *testing.T, res compare.Result) compare.Result {
	t.Helper()
	var out compare.Result
	if err := json.Unmarshal(goldenBytes(t, res), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestParityWithRust compares Go with the Rust reference on every scenario. With PARITY_RECORD=1 it
// rewrites the golden files from the Rust run; otherwise it also fails when a golden file no longer
// equals the Rust run, so the recorded results cannot drift from the reference while it exists.
func TestParityWithRust(t *testing.T) {
	if os.Getenv("PARITY_RUST_SERVER") == "" {
		if os.Getenv("PARITY_REQUIRED") != "" {
			t.Fatal("PARITY_REQUIRED is set but PARITY_RUST_SERVER is not: build the reference with scripts/parity-rust.sh")
		}
		t.Skip("PARITY_RUST_SERVER is not set (scripts/parity-rust.sh builds it)")
>>>>>>> origin/main
	}
	return append(raw, '\n')
}

// roundTrip puts a Result through JSON, the form the golden files hold, so numbers and maps compare
// the same on both sides.
func roundTrip(t *testing.T, res compare.Result) compare.Result {
	t.Helper()
	var out compare.Result
	if err := json.Unmarshal(goldenBytes(t, res), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestGoMatchesRecordedRustReference needs no Rust: it runs every scenario on Go and compares with
// the result recorded from the pinned Rust reference. It is the parity check since G08.
func TestGoMatchesRecordedRustReference(t *testing.T) {
	all := scenarios(t)
	files, _ := filepath.Glob(filepath.Join(goldenDir(), "*.json"))
	if len(files) != len(all) {
		t.Fatalf("%d scenarios but %d recorded results in contracts/parity/golden", len(all), len(files))
	}
	for _, n := range names(all) {
		sc := all[n]
		t.Run(n, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(goldenDir(), sc.Name+".json"))
			if err != nil {
				t.Fatalf("no recorded result for %q: %v", sc.Name, err)
			}
			var want compare.Result
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			got := roundTrip(t, run(t, Go, sc))
			if d := compare.Diff(want, got); len(d) > 0 {
				t.Fatalf("the recorded Rust result (a) differs from Go (b):\n%s", strings.Join(d, "\n"))
			}
			path := filepath.Join(goldenDir(), sc.Name+".json")
			if os.Getenv("PARITY_RECORD") == "1" {
				if err := os.MkdirAll(goldenDir(), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, goldenBytes(t, rust), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("no recorded result for %q: %v (PARITY_RECORD=1 records it)", sc.Name, err)
			}
			if string(want) != string(goldenBytes(t, rust)) {
				t.Fatalf("contracts/parity/golden/%s.json differs from the Rust run (PARITY_RECORD=1 rewrites it)", sc.Name)
			}
		})
	}
}

// TestGoMatchesRecordedRustReference needs no Rust: it runs every scenario on Go and compares with
// the result recorded from the pinned Rust reference. This is the check that continues after the
// Rust build is retired (G08).
func TestGoMatchesRecordedRustReference(t *testing.T) {
	all := scenarios(t)
	files, _ := filepath.Glob(filepath.Join(goldenDir(), "*.json"))
	if len(files) != len(all) {
		t.Fatalf("%d scenarios but %d recorded results in contracts/parity/golden", len(all), len(files))
	}
	for _, n := range names(all) {
		sc := all[n]
		t.Run(n, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(goldenDir(), sc.Name+".json"))
			if err != nil {
				t.Fatalf("no recorded result for %q: %v", sc.Name, err)
			}
			var want compare.Result
			if err := json.Unmarshal(raw, &want); err != nil {
				t.Fatal(err)
			}
			got := roundTrip(t, run(t, Go, sc))
			if d := compare.Diff(want, got); len(d) > 0 {
				t.Fatalf("the recorded Rust result (a) differs from Go (b):\n%s", strings.Join(d, "\n"))
			}
		})
	}
}
