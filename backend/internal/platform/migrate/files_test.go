package migrate_test

import (
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
)

const (
	shippedDir = "../../../../migrations/postgres"
	goldenFile = "../../../../contracts/sql/sqlx-migrations.json"
)

type goldenRow struct {
	Version     int64  `json:"version"`
	Description string `json:"description"`
	Success     bool   `json:"success"`
	Checksum    string `json:"checksum_sha384"`
}

func golden(t *testing.T) []goldenRow {
	t.Helper()
	raw, err := os.ReadFile(goldenFile)
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Migrations []goldenRow `json:"migrations"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Migrations) != 14 {
		t.Fatalf("golden holds %d rows, want the 14 the Rust migrator wrote", len(g.Migrations))
	}
	return g.Migrations
}

func writeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadDirDerivesVersionDescriptionAndSHA384LikeSQLx(t *testing.T) {
	body := "CREATE TABLE a (id int);\n"
	dir := writeDir(t, map[string]string{
		"0010_second_one.sql": "SELECT 2;",
		"0002_first.sql":      body,
		"README.md":           "not a migration",
	})
	ms, err := migrate.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].Version != 2 || ms[1].Version != 10 {
		t.Fatalf("order or count wrong: %+v", ms)
	}
	sum := sha512.Sum384([]byte(body))
	if ms[0].Description != "first" || ms[1].Description != "second one" ||
		hex.EncodeToString(ms[0].Checksum) != hex.EncodeToString(sum[:]) {
		t.Fatalf("got %q %q %x", ms[0].Description, ms[1].Description, ms[0].Checksum)
	}
}

func TestLoadDirRefusesWhatSQLxWouldNotApplyTheSameWay(t *testing.T) {
	cases := map[string]map[string]string{
		"duplicate version":   {"0001_a.sql": "SELECT 1;", "0001_b.sql": "SELECT 2;"},
		"no version prefix":   {"baseline.sql": "SELECT 1;"},
		"no description":      {"0001.sql": "SELECT 1;"},
		"no-transaction file": {"0001_a.sql": "-- no-transaction\nSELECT 1;"},
		"empty file":          {"0001_a.sql": ""},
	}
	for name, files := range cases {
		if _, err := migrate.LoadDir(writeDir(t, files)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := migrate.LoadDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("a missing directory must be an error")
	}
}

// The checksums, versions and descriptions of the files in the repository are the ones the real
// Rust migrator recorded in a database. If this fails, an applied migration was edited.
func TestShippedMigrationsMatchWhatTheRustMigratorRecorded(t *testing.T) {
	ms, err := migrate.LoadDir(shippedDir)
	if err != nil {
		t.Fatal(err)
	}
	g := golden(t)
	if len(ms) < len(g) {
		t.Fatalf("%d files, but the Rust migrator applied %d", len(ms), len(g))
	}
	// Every recorded row has its file, found by version: a migration added later may sit between
	// two recorded versions (0046 sits below the recorded 0050).
	byVersion := map[int64]migrate.Migration{}
	for _, m := range ms {
		byVersion[m.Version] = m
	}
	for _, row := range g {
		m := byVersion[row.Version]
		if m.Version != row.Version || m.Description != row.Description ||
			hex.EncodeToString(m.Checksum) != row.Checksum || !row.Success {
			t.Errorf("migration %d differs from the Rust record: %d %q %x", row.Version, m.Version, m.Description, m.Checksum)
		}
	}
}

func TestEmbeddedManifestListsExactlyTheShippedMigrations(t *testing.T) {
	ms, err := migrate.LoadDir(shippedDir)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_MIGRATION_MANIFEST") != "" {
		if err := os.WriteFile("manifest.json", migrate.RenderManifest(ms), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Skip("manifest.json rewritten; review the diff, it may only gain rows")
	}
	if err := migrate.CheckManifest(ms); err != nil {
		t.Fatalf("%v\nrun: UPDATE_MIGRATION_MANIFEST=1 go test ./internal/platform/migrate -run Manifest", err)
	}
	// Every row the Rust migrator wrote must still be in the manifest unchanged: append only.
	have := map[int64]string{}
	for _, m := range migrate.Manifest() {
		have[m.Version] = hex.EncodeToString(m.Checksum)
	}
	for _, row := range golden(t) {
		if have[row.Version] != row.Checksum {
			t.Errorf("manifest changed or lost the applied migration %d", row.Version)
		}
	}
}

func TestManifestRefusesAFileThatIsEditedAddedOrMissing(t *testing.T) {
	ms, err := migrate.LoadDir(shippedDir)
	if err != nil {
		t.Fatal(err)
	}
	edited := append([]migrate.Migration(nil), ms...)
	edited[3].Checksum = append([]byte(nil), edited[3].Checksum...)
	edited[3].Checksum[0] ^= 1
	extra := append(append([]migrate.Migration(nil), ms...), migrate.Migration{Version: 9999, Description: "extra", Checksum: make([]byte, 48)})
	for name, set := range map[string][]migrate.Migration{"edited": edited, "extra": extra, "missing": ms[:len(ms)-1]} {
		err := migrate.CheckManifest(set)
		var me *migrate.ManifestError
		if !errors.As(err, &me) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// 0x3d32ad9e * crc32(IEEE, database name), as SQLx computes it, so a Rust and a Go migrator
// started together exclude each other. The expected values come from an independent computation
// (Python zlib.crc32); the exclusion itself is checked against the real SQLx migrator by hand,
// see docs/operations/deployment.md.
func TestLockIDMatchesTheSQLxFormula(t *testing.T) {
	for name, want := range map[string]int64{
		"eve_companion": 1169721468229558170,
		"postgres":      368907709894077238,
	} {
		if got := migrate.LockID(name); got != want {
			t.Errorf("LockID(%q) = %d, want %d", name, got, want)
		}
	}
}
