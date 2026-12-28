package migrate

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

const applicationName = "eve-companion-migrate"

// Typed refusals. None carries SQL text, a URL or a server message.

// DirtyError means a history row is marked failed; an operator must look before anyone migrates.
type DirtyError struct{ Version int64 }

func (e *DirtyError) Error() string {
	return fmt.Sprintf("migration %d is recorded as failed; repair the database before migrating", e.Version)
}

// ChecksumError means an applied migration's file differs from what was applied.
type ChecksumError struct{ Version int64 }

func (e *ChecksumError) Error() string {
	return fmt.Sprintf("migration %d was applied with different contents than this build ships", e.Version)
}

// MissingError means the database holds a migration this build does not know (a newer release ran).
type MissingError struct{ Version int64 }

func (e *MissingError) Error() string {
	return fmt.Sprintf("the database has migration %d, which this build does not ship", e.Version)
}

// PendingError means migrations are not applied yet and this process may not apply them.
type PendingError struct{ Versions []int64 }

func (e *PendingError) Error() string {
	return fmt.Sprintf("%d migrations are pending (first: %d); run `companion migrate`", len(e.Versions), e.Versions[0])
}

// FailedError means one migration's SQL failed; its transaction was rolled back.
type FailedError struct {
	Version int64
	// Code is the SQLSTATE of the server error. The message stays in the database log.
	Code string
}

func (e *FailedError) Error() string {
	return fmt.Sprintf("migration %d failed (SQLSTATE %s) and was rolled back; see the database log", e.Version, e.Code)
}

// ErrNoHistory means the database has never been migrated.
var ErrNoHistory = errors.New("the database has no migration history; run `companion migrate`")

// Report says what a run did.
type Report struct {
	Applied []int64 // versions applied by this run, in order
	Total   int     // migrations the build ships
}

// NewMigration builds a migration with its SHA-384 checksum, as LoadDir does for a file.
func NewMigration(version int64, description, sql string) Migration {
	sum := sha512.Sum384([]byte(sql))
	return Migration{Version: version, Description: description, Checksum: sum[:], SQL: sql}
}

// LoadVerified reads dir and checks it against the manifest built into the binary.
func LoadVerified(dir string) ([]Migration, error) {
	ms, err := LoadDir(dir)
	if err != nil {
		return nil, err
	}
	if err := CheckManifest(ms); err != nil {
		return nil, err
	}
	return ms, nil
}

const createTable = `CREATE TABLE IF NOT EXISTS _sqlx_migrations (
    version BIGINT PRIMARY KEY,
    description TEXT NOT NULL,
    installed_on TIMESTAMPTZ NOT NULL DEFAULT now(),
    success BOOLEAN NOT NULL,
    checksum BYTEA NOT NULL,
    execution_time BIGINT NOT NULL
)`

func connect(ctx context.Context, url secret.Secret) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(url.Reveal())
	if err != nil {
		return nil, errors.New("database URL is invalid")
	}
	cfg.RuntimeParams["application_name"] = applicationName
	// No statement_timeout: a schema change may legitimately take long. The caller's context
	// bounds the whole run.
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("migration stopped: %w", ctx.Err())
		}
		return nil, fmt.Errorf("postgres: %w", pg.ConnectError(err))
	}
	return conn, nil
}

// Apply brings the database to the given history, holding the SQLx advisory lock for the whole
// run. It validates the existing history first and applies nothing if it is not trustworthy.
// log may be nil.
func Apply(ctx context.Context, url secret.Secret, ms []Migration, log *slog.Logger) (Report, error) {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	rep := Report{Total: len(ms)}
	conn, err := connect(ctx, url)
	if err != nil {
		return rep, err
	}
	defer conn.Close(context.Background())

	var name string
	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		return rep, queryErr(ctx, "read database name", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, LockID(name)); err != nil {
		return rep, queryErr(ctx, "wait for the migration lock", err)
	}
	// Closing the connection also releases the lock; the explicit unlock keeps the lock short
	// when Close is slow.
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(c, `SELECT pg_advisory_unlock($1)`, LockID(name))
	}()

	if _, err := conn.Exec(ctx, createTable); err != nil {
		return rep, queryErr(ctx, "create the migration history", err)
	}
	pending, err := inspect(ctx, conn, ms)
	if err != nil {
		return rep, err
	}
	for _, m := range pending {
		started := time.Now()
		if err := applyOne(ctx, conn, m); err != nil {
			return rep, err
		}
		took := time.Since(started)
		if _, err := conn.Exec(ctx, `UPDATE _sqlx_migrations SET execution_time = $1 WHERE version = $2`, took.Nanoseconds(), m.Version); err != nil {
			return rep, queryErr(ctx, "record the execution time", err)
		}
		rep.Applied = append(rep.Applied, m.Version)
		log.Info("migration applied", "version", m.Version, "description", m.Description, "took", took.Round(time.Millisecond))
	}
	return rep, nil
}

// Verify checks, without writing, that the database holds exactly the given history: no failed
// row, nothing unknown, no changed checksum and nothing pending. A server that does not own the
// schema calls it at start.
func Verify(ctx context.Context, url secret.Secret, ms []Migration) error {
	conn, err := connect(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var present bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('_sqlx_migrations') IS NOT NULL`).Scan(&present); err != nil {
		return queryErr(ctx, "look for the migration history", err)
	}
	if !present {
		return ErrNoHistory
	}
	pending, err := inspect(ctx, conn, ms)
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		versions := make([]int64, len(pending))
		for i, m := range pending {
			versions[i] = m.Version
		}
		return &PendingError{Versions: versions}
	}
	return nil
}

// inspect validates the recorded history against ms and returns the migrations still to apply.
func inspect(ctx context.Context, conn *pgx.Conn, ms []Migration) ([]Migration, error) {
	var dirty *int64
	if err := conn.QueryRow(ctx, `SELECT version FROM _sqlx_migrations WHERE success = false ORDER BY version LIMIT 1`).Scan(&dirty); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, queryErr(ctx, "read the migration history", err)
	}
	if dirty != nil {
		return nil, &DirtyError{Version: *dirty}
	}
	rows, err := conn.Query(ctx, `SELECT version, checksum FROM _sqlx_migrations ORDER BY version`)
	if err != nil {
		return nil, queryErr(ctx, "read the migration history", err)
	}
	applied := map[int64][]byte{}
	var order []int64
	for rows.Next() {
		var v int64
		var sum []byte
		if err := rows.Scan(&v, &sum); err != nil {
			rows.Close()
			return nil, queryErr(ctx, "read the migration history", err)
		}
		applied[v] = sum
		order = append(order, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, queryErr(ctx, "read the migration history", err)
	}
	known := map[int64]bool{}
	for _, m := range ms {
		known[m.Version] = true
	}
	for _, v := range order {
		if !known[v] {
			return nil, &MissingError{Version: v}
		}
	}
	var pending []Migration
	for _, m := range ms {
		sum, done := applied[m.Version]
		switch {
		case !done:
			pending = append(pending, m)
		case !bytes.Equal(sum, m.Checksum):
			return nil, &ChecksumError{Version: m.Version}
		}
	}
	return pending, nil
}

// applyOne runs one migration and its history row in one transaction.
func applyOne(ctx context.Context, conn *pgx.Conn, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return queryErr(ctx, "begin a migration", err)
	}
	// The file may hold many statements, so it goes over the simple protocol, inside the transaction.
	if _, err := conn.PgConn().Exec(ctx, m.SQL).ReadAll(); err != nil {
		_ = tx.Rollback(context.Background())
		if ctx.Err() != nil {
			return fmt.Errorf("migration %d stopped: %w", m.Version, ctx.Err())
		}
		var pe *pgconn.PgError
		code := "unknown"
		if errors.As(err, &pe) {
			code = pe.Code
		}
		return &FailedError{Version: m.Version, Code: code}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO _sqlx_migrations (version, description, success, checksum, execution_time) VALUES ($1, $2, TRUE, $3, -1)`,
		m.Version, m.Description, m.Checksum); err != nil {
		_ = tx.Rollback(context.Background())
		return queryErr(ctx, "record a migration", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return queryErr(ctx, "commit a migration", err)
	}
	return nil
}

// queryErr names the step and the cause class, never server text.
func queryErr(ctx context.Context, step string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("migration stopped while trying to %s: %w", step, ctx.Err())
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return fmt.Errorf("could not %s (SQLSTATE %s)", step, pe.Code)
	}
	return fmt.Errorf("could not %s: %s", step, strings.TrimSpace(pg.ConnectError(err).Error()))
}
