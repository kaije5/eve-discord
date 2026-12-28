// Package pgtest creates disposable PostgreSQL databases for integration tests. It is for test
// code only (a test in a production package imports it; no production package does, which
// internal/platform/sqlcheck enforces). The server comes from TEST_POSTGRES_URL, a role that may
// CREATE DATABASE on a throwaway server. When it is unset, a test is skipped locally and fails in
// CI (CI=true) so a missing service is never counted as a pass.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// EnvURL is the environment variable naming the disposable server.
const EnvURL = "TEST_POSTGRES_URL"

// Database is one disposable database.
type Database struct {
	// URL connects to it. It holds a password for the disposable server only.
	URL  string
	Name string
}

// AdminURL returns the server URL or skips/fails the test when it is not configured.
func AdminURL(tb testing.TB) string {
	tb.Helper()
	u := os.Getenv(EnvURL)
	if u == "" {
		if os.Getenv("CI") != "" {
			tb.Fatalf("%s is not set: integration tests need a disposable PostgreSQL in CI", EnvURL)
		}
		tb.Skipf("%s is not set", EnvURL)
	}
	return u
}

// NewEmpty creates an empty database and drops it when the test ends.
func NewEmpty(tb testing.TB) Database {
	tb.Helper()
	admin := AdminURL(tb)
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		tb.Fatal(err)
	}
	name := "go_" + hex.EncodeToString(b[:])
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		tb.Fatalf("cannot reach the disposable PostgreSQL: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		tb.Fatalf("create database: %v", err)
	}
	tb.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.Connect(c, admin)
		if err != nil {
			return
		}
		defer conn.Close(c)
		_, _ = conn.Exec(c, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	})
	u, err := url.Parse(admin)
	if err != nil {
		tb.Fatal(err)
	}
	u.Path = "/" + name
	return Database{URL: u.String(), Name: name}
}

// Admin opens a connection to the maintenance database for operations on whole databases.
func Admin(tb testing.TB) *pgx.Conn {
	tb.Helper()
	conn, err := pgx.Connect(context.Background(), AdminURL(tb))
	if err != nil {
		tb.Fatalf("cannot reach the disposable PostgreSQL: %v", err)
	}
	tb.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// Connect opens one connection to the disposable database and closes it when the test ends.
func Connect(tb testing.TB, db Database) *pgx.Conn {
	tb.Helper()
	c, err := pgx.Connect(context.Background(), db.URL)
	if err != nil {
		tb.Fatalf("cannot reach the disposable database: %v", err)
	}
	tb.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// Migrated creates a database with the shared migration history applied, as a deployment has it.
func Migrated(tb testing.TB) Database {
	tb.Helper()
	db := NewEmpty(tb)
	dir := migrationsDir(tb)
	ms, err := migrate.LoadVerified(dir)
	if err != nil {
		tb.Fatalf("migrations: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := migrate.Apply(ctx, secret.New(db.URL), ms, nil); err != nil {
		tb.Fatalf("migrate: %v", err)
	}
	return db
}

// migrationsDir finds migrations/postgres by walking up from the test's working directory.
func migrationsDir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.Getwd()
	if err != nil {
		tb.Fatal(err)
	}
	for {
		cand := filepath.Join(dir, "migrations", "postgres")
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			tb.Fatal("migrations/postgres not found above the test directory")
		}
		dir = parent
	}
}
