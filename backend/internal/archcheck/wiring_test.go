package archcheck_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/archcheck"
)

const wmod = "example.test/m"

func writeApp(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func file(imports map[string]string, uses string) string {
	var b strings.Builder
	b.WriteString("package app\n\nimport (\n")
	for alias, path := range imports {
		b.WriteString("\t" + alias + " \"" + wmod + "/internal/modules/" + path + "\"\n")
	}
	b.WriteString(")\n\nvar _ = func() { " + uses + " }\n")
	return b.String()
}

var rules = archcheck.WiringRules{
	Files:  map[string][]string{"contracts.go": {"contracts"}, "inventory.go": {"inventory"}},
	Shared: map[string][]string{"grants/adapters/pgstore": {"SyncPlan", "Sync"}},
}

func TestAFeatureFileMayImportItsOwnAdapters(t *testing.T) {
	dir := writeApp(t, map[string]string{"contracts.go": file(map[string]string{"conpg": "contracts/adapters/pgstore"}, "_ = conpg.New")})
	if v, err := archcheck.CheckWiring(wmod, dir, rules); err != nil || len(v) != 0 {
		t.Fatalf("%v %v", v, err)
	}
}

func TestAFeatureFileThatBuildsAnotherModulesAdapterIsRefused(t *testing.T) {
	dir := writeApp(t, map[string]string{"contracts.go": file(map[string]string{"invpg": "inventory/adapters/pgstore"}, "_ = invpg.New")})
	v, err := archcheck.CheckWiring(wmod, dir, rules)
	if err != nil || len(v) != 1 || !strings.Contains(v[0].Rule, "adapter of another module") || !strings.Contains(v[0].Detail, "inventory/adapters/pgstore") {
		t.Fatalf("%v %v", v, err)
	}
}

func TestAFileNobodyListedCannotImportAnAdapter(t *testing.T) {
	dir := writeApp(t, map[string]string{"extra.go": file(map[string]string{"invpg": "inventory/adapters/pgstore"}, "_ = invpg.New")})
	v, err := archcheck.CheckWiring(wmod, dir, rules)
	if err != nil || len(v) != 1 || !strings.Contains(v[0].Rule, "adapter of another module") {
		t.Fatalf("%v %v", v, err)
	}
}

func TestOnlyTheNamedSharedIdentifiersMayBeUsedFromAnotherModulesAdapter(t *testing.T) {
	ok := writeApp(t, map[string]string{"contracts.go": file(map[string]string{"gpg": "grants/adapters/pgstore"}, "_ = gpg.SyncPlan{}")})
	if v, err := archcheck.CheckWiring(wmod, ok, rules); err != nil || len(v) != 0 {
		t.Fatalf("shared type refused: %v %v", v, err)
	}
	bad := writeApp(t, map[string]string{"contracts.go": file(map[string]string{"gpg": "grants/adapters/pgstore"}, "_ = gpg.New")})
	v, err := archcheck.CheckWiring(wmod, bad, rules)
	if err != nil || len(v) != 1 || !strings.Contains(v[0].Detail, "New") {
		t.Fatalf("%v %v", v, err)
	}
}

func TestTestFilesAreNotChecked(t *testing.T) {
	dir := writeApp(t, map[string]string{"contracts_e2e_test.go": file(map[string]string{"invpg": "inventory/adapters/pgstore"}, "_ = invpg.New")})
	if v, err := archcheck.CheckWiring(wmod, dir, rules); err != nil || len(v) != 0 {
		t.Fatalf("%v %v", v, err)
	}
}

func TestTheRealCompositionRootKeepsEachModulesAdaptersInItsOwnWiring(t *testing.T) {
	dir, _ := filepath.Abs("../app")
	v, err := archcheck.CheckWiring("github.com/kaije5/eve-discord/backend", dir, archcheck.BackendWiring)
	if err != nil || len(v) != 0 {
		t.Fatalf("%v %v", v, err)
	}
}
