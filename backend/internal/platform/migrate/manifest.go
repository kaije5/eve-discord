package migrate

import (
	"bytes"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

// manifest.json lists the migrations this binary was built with. The runner refuses a directory
// that differs from it, so a wrong or edited volume cannot change the schema behind the code.
// Regenerate with UPDATE_MIGRATION_MANIFEST=1; the file may only gain rows (a test compares it to
// the rows the Rust migrator wrote).
//
//go:embed manifest.json
var manifestJSON []byte

type manifestFile struct {
	Migrations []manifestRow `json:"migrations"`
}

type manifestRow struct {
	Version     int64  `json:"version"`
	Description string `json:"description"`
	Checksum    string `json:"checksum_sha384"`
}

// ManifestError means the migration files differ from the manifest built into the binary.
type ManifestError struct{ Problems []string }

func (e *ManifestError) Error() string {
	return "migration files do not match this build: " + joinProblems(e.Problems)
}

func joinProblems(p []string) string {
	var b bytes.Buffer
	for i, s := range p {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(s)
	}
	return b.String()
}

// Manifest returns the migrations the binary was built with (without SQL).
func Manifest() []Migration {
	var f manifestFile
	if err := json.Unmarshal(manifestJSON, &f); err != nil {
		panic("migrate: embedded manifest is not valid JSON: " + err.Error()) // a build defect, caught by every test run
	}
	out := make([]Migration, 0, len(f.Migrations))
	for _, r := range f.Migrations {
		sum, err := hex.DecodeString(r.Checksum)
		if err != nil {
			panic("migrate: embedded manifest has a bad checksum for version " + fmt.Sprint(r.Version))
		}
		out = append(out, Migration{Version: r.Version, Description: r.Description, Checksum: sum})
	}
	return out
}

// CheckManifest compares loaded files with the manifest: same versions, descriptions, checksums.
func CheckManifest(ms []Migration) error {
	want := map[int64]Migration{}
	for _, m := range Manifest() {
		want[m.Version] = m
	}
	var problems []string
	got := map[int64]bool{}
	for _, m := range ms {
		got[m.Version] = true
		w, ok := want[m.Version]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("version %d is not in the build", m.Version))
		case w.Description != m.Description:
			problems = append(problems, fmt.Sprintf("version %d has another name", m.Version))
		case !bytes.Equal(w.Checksum, m.Checksum):
			problems = append(problems, fmt.Sprintf("version %d was changed", m.Version))
		}
	}
	for v := range want {
		if !got[v] {
			problems = append(problems, fmt.Sprintf("version %d is missing", v))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return &ManifestError{Problems: problems}
}

// RenderManifest renders the manifest file for the given migrations.
func RenderManifest(ms []Migration) []byte {
	f := manifestFile{}
	for _, m := range ms {
		f.Migrations = append(f.Migrations, manifestRow{Version: m.Version, Description: m.Description, Checksum: hex.EncodeToString(m.Checksum)})
	}
	b, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		panic(err) // plain structs cannot fail to marshal
	}
	return append(b, '\n')
}
