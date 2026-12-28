// Package migrate applies the shared PostgreSQL migration history (migrations/postgres) the way
// SQLx does, so the Rust and the Go backend can take turns on one database.
//
// Compatibility is the whole point, so each rule below mirrors SQLx:
//   - a migration is a file NNNN_description.sql; the version is the number, the description is the
//     rest of the name with underscores as spaces, the checksum is SHA-384 of the file bytes;
//   - history lives in _sqlx_migrations with the same columns;
//   - one advisory lock, derived from the database name, serialises every migrator;
//   - each migration runs in its own transaction together with its history row.
//
// Errors never carry SQL text, and never a connection URL.
package migrate

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Migration is one file of the shared history.
type Migration struct {
	Version     int64
	Description string
	// Checksum is SHA-384 of the file bytes, the value SQLx stores.
	Checksum []byte
	SQL      string
}

// LoadDir reads every NNNN_name.sql file in dir, ordered by version. Files that do not end in
// .sql are ignored, as SQLx does. A .sql file that cannot be read the way SQLx reads it is an
// error, so the two runners can never disagree about what the history is.
func LoadDir(dir string) ([]Migration, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, errors.New("migrations directory is not readable")
	}
	var out []Migration
	seen := map[int64]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		version, desc, err := parseName(name)
		if err != nil {
			return nil, err
		}
		if other, dup := seen[version]; dup {
			return nil, fmt.Errorf("migrations %s and %s share version %d", other, name, version)
		}
		seen[version] = name
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("migration %s is not readable", name)
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil, fmt.Errorf("migration %s is empty", name)
		}
		if hasNoTransactionDirective(raw) {
			// Every migration so far runs in a transaction. Supporting the directive means a
			// different failure model (a half-applied file); add it with a decision, not by accident.
			return nil, fmt.Errorf("migration %s asks for no transaction, which the Go runner does not support", name)
		}
		sum := sha512.Sum384(raw)
		out = append(out, Migration{Version: version, Description: desc, Checksum: sum[:], SQL: string(raw)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

func parseName(name string) (int64, string, error) {
	stem := strings.TrimSuffix(name, ".sql")
	num, rest, ok := strings.Cut(stem, "_")
	if !ok || rest == "" {
		return 0, "", fmt.Errorf("migration file %q is not named NNNN_description.sql", name)
	}
	v, err := strconv.ParseInt(num, 10, 64)
	if err != nil || v < 0 {
		return 0, "", fmt.Errorf("migration file %q does not start with a version number", name)
	}
	return v, strings.ReplaceAll(rest, "_", " "), nil
}

// hasNoTransactionDirective reports a leading "-- no-transaction" comment line, which SQLx
// treats as "do not wrap this file in a transaction".
func hasNoTransactionDirective(raw []byte) bool {
	first, _, _ := bytes.Cut(raw, []byte("\n"))
	return strings.EqualFold(strings.TrimSpace(string(first)), "-- no-transaction")
}

// LockID is the advisory lock key SQLx uses for a database: 0x3d32ad9e times the CRC-32 (IEEE) of
// the database name. A Go and a Rust migrator started together therefore wait for each other.
func LockID(database string) int64 {
	return 0x3d32ad9e * int64(crc32.ChecksumIEEE([]byte(database)))
}
