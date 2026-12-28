// Package cases loads the shared behavior cases under contracts/cases. The same files drive the
// Rust reference runs and the Go suites. Unknown fields are refused so a renamed or dropped
// field fails the suite instead of being ignored.
package cases

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Root returns the contracts directory of the repository.
func Root(tb testing.TB) string {
	tb.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		tb.Fatal("cannot locate the repository")
	}
	dir := filepath.Dir(file)
	for i := 0; i < 8; i++ {
		if st, err := os.Stat(filepath.Join(dir, "contracts", "cases")); err == nil && st.IsDir() {
			return filepath.Join(dir, "contracts")
		}
		dir = filepath.Dir(dir)
	}
	tb.Fatal("contracts/cases not found above internal/testkit/cases")
	return ""
}

// Load reads contracts/<rel> strictly into v.
func Load(tb testing.TB, rel string, v any) {
	tb.Helper()
	raw, err := os.ReadFile(filepath.Join(Root(tb), rel))
	if err != nil {
		tb.Fatal(err)
	}
	Decode(tb, raw, v)
}

// Decode strictly decodes raw into v.
func Decode(tb testing.TB, raw []byte, v any) {
	tb.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		tb.Fatalf("decode: %v", err)
	}
}
