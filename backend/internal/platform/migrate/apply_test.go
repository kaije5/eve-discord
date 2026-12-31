package migrate_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func connect(t *testing.T, db pgtest.Database) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(ctx(t), db.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func shipped(t *testing.T) []migrate.Migration {
	t.Helper()
	ms, err := migrate.LoadVerified(shippedDir)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

type row struct {
	Version  int64
	Desc     string
	Success  bool
	Checksum string
	ExecTime int64
}

func history(t *testing.T, c *pgx.Conn) []row {
	t.Helper()
	rows, err := c.Query(ctx(t), `SELECT version, description, success, encode(checksum, 'hex'), execution_time FROM _sqlx_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.Version, &r.Desc, &r.Success, &r.Checksum, &r.ExecTime); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnEmptyDatabaseGetsTheWholeHistoryExactlyAsTheRustMigratorWritesIt(t *testing.T) {
	db := pgtest.NewEmpty(t)
	rep, err := migrate.Apply(ctx(t), secret.New(db.URL), shipped(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	g := golden(t)
	if len(rep.Applied) != len(shipped(t)) {
		t.Fatalf("applied %v", rep.Applied)
	}
	got := history(t, connect(t, db))
	if len(got) != len(shipped(t)) {
		t.Fatalf("%d rows", len(got))
	}
	byVersion := map[int64]row{}
	for _, r := range got {
		byVersion[r.Version] = r
	}
	// Every row the Rust migrator recorded is there unchanged; later migrations may sit between
	// two recorded versions (0046 sits below the recorded 0050).
	for _, want := range g {
		r := byVersion[want.Version]
		if r.Version != want.Version || r.Desc != want.Description || !r.Success || r.Checksum != want.Checksum {
			t.Errorf("row %d differs from the Rust record: %+v", want.Version, r)
		}
		if r.ExecTime < 0 {
			t.Errorf("row %d keeps the placeholder execution time %d", r.Version, r.ExecTime)
		}
	}
}

func TestTheHistoryTableHasTheDefinitionSQLxCreates(t *testing.T) {
	db := pgtest.NewEmpty(t)
	if _, err := migrate.Apply(ctx(t), secret.New(db.URL), shipped(t)[:1], nil); err != nil {
		t.Fatal(err)
	}
	rows, err := connect(t, db).Query(ctx(t), `SELECT column_name, data_type, is_nullable, column_default FROM information_schema.columns
		WHERE table_name = '_sqlx_migrations' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n, ty, nul string
		var def *string
		if err := rows.Scan(&n, &ty, &nul, &def); err != nil {
			t.Fatal(err)
		}
		d := ""
		if def != nil {
			d = *def
		}
		got = append(got, strings.Join([]string{n, ty, nul, d}, "|"))
	}
	want := []string{
		"version|bigint|NO|", "description|text|NO|", "installed_on|timestamp with time zone|NO|now()",
		"success|boolean|NO|", "checksum|bytea|NO|", "execution_time|bigint|NO|",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("columns:\n%s", strings.Join(got, "\n"))
	}
}

func TestASecondRunChangesNothing(t *testing.T) {
	db := pgtest.NewEmpty(t)
	u, ms := secret.New(db.URL), shipped(t)
	if _, err := migrate.Apply(ctx(t), u, ms, nil); err != nil {
		t.Fatal(err)
	}
	before := history(t, connect(t, db))
	rep, err := migrate.Apply(ctx(t), u, ms, nil)
	if err != nil || len(rep.Applied) != 0 || rep.Total != len(ms) {
		t.Fatalf("rep %+v err %v", rep, err)
	}
	if fmt.Sprint(before) != fmt.Sprint(history(t, connect(t, db))) {
		t.Fatal("the history changed on a second run")
	}
}

// What production looks like after rc.5: the Rust migrator stopped at version 20, and a later
// release brings the rest. Rows are written the way SQLx writes them, from the golden record.
func TestAnUpgradeAppliesOnlyWhatTheRustMigratorHadNotYetApplied(t *testing.T) {
	db := pgtest.NewEmpty(t)
	ms := shipped(t)
	var upto int
	for i, m := range ms {
		if m.Version == 20 {
			upto = i + 1
		}
	}
	if _, err := migrate.Apply(ctx(t), secret.New(db.URL), ms[:upto], nil); err != nil {
		t.Fatal(err)
	}
	c := connect(t, db)
	// Mark the old rows as if another runner had written them long ago.
	if _, err := c.Exec(ctx(t), `UPDATE _sqlx_migrations SET installed_on = '2026-12-22T10:00:00Z', execution_time = 12345`); err != nil {
		t.Fatal(err)
	}
	rep, err := migrate.Apply(ctx(t), secret.New(db.URL), ms, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied) != len(ms)-upto || rep.Applied[0] != 30 {
		t.Fatalf("applied %v", rep.Applied)
	}
	var old int
	if err := c.QueryRow(ctx(t), `SELECT count(*) FROM _sqlx_migrations WHERE execution_time = 12345`).Scan(&old); err != nil || old != upto {
		t.Fatalf("old rows were touched: %d err %v", old, err)
	}
}

func TestAnAlteredChecksumIsRefusedBeforeAnythingIsApplied(t *testing.T) {
	db := pgtest.NewEmpty(t)
	ms := shipped(t)
	if _, err := migrate.Apply(ctx(t), secret.New(db.URL), ms[:3], nil); err != nil {
		t.Fatal(err)
	}
	altered := append([]migrate.Migration(nil), ms...)
	altered[1].Checksum = append([]byte(nil), altered[1].Checksum...)
	altered[1].Checksum[0] ^= 0xff
	altered[1].SQL = "DROP TABLE secret_table_name;"
	_, err := migrate.Apply(ctx(t), secret.New(db.URL), altered, nil)
	var ce *migrate.ChecksumError
	if !errors.As(err, &ce) || ce.Version != altered[1].Version {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret_table_name") || strings.Contains(err.Error(), "DROP") {
		t.Fatalf("error carries SQL: %v", err)
	}
	if n := len(history(t, connect(t, db))); n != 3 {
		t.Fatalf("a refused run changed the history: %d rows", n)
	}
}

func TestAFailedRowStopsEveryMigrator(t *testing.T) {
	db := pgtest.NewEmpty(t)
	ms := shipped(t)
	if _, err := migrate.Apply(ctx(t), secret.New(db.URL), ms[:2], nil); err != nil {
		t.Fatal(err)
	}
	if _, err := connect(t, db).Exec(ctx(t), `UPDATE _sqlx_migrations SET success = false WHERE version = $1`, ms[1].Version); err != nil {
		t.Fatal(err)
	}
	_, err := migrate.Apply(ctx(t), secret.New(db.URL), ms, nil)
	var de *migrate.DirtyError
	if !errors.As(err, &de) || de.Version != ms[1].Version {
		t.Fatalf("err = %v", err)
	}
	if err := migrate.Verify(ctx(t), secret.New(db.URL), ms); !errors.As(err, &de) {
		t.Fatalf("verify err = %v", err)
	}
}

func TestAnAppliedVersionThisBuildDoesNotKnowIsRefused(t *testing.T) {
	db := pgtest.NewEmpty(t)
	ms := shipped(t)
	if _, err := migrate.Apply(ctx(t), secret.New(db.URL), ms, nil); err != nil {
		t.Fatal(err)
	}
	_, err := migrate.Apply(ctx(t), secret.New(db.URL), ms[:len(ms)-1], nil)
	var me *migrate.MissingError
	if !errors.As(err, &me) || me.Version != ms[len(ms)-1].Version {
		t.Fatalf("err = %v", err)
	}
}

func TestAMigrationThatFailsRollsBackWithItsHistoryRowAndHidesItsSQL(t *testing.T) {
	db := pgtest.NewEmpty(t)
	ms := []migrate.Migration{
		fake(1, "ok", "CREATE TABLE kept (id int);"),
		fake(2, "bad", "CREATE TABLE half (id int); SELECT secret_column_name FROM nowhere;"),
	}
	_, err := migrate.Apply(ctx(t), secret.New(db.URL), ms, nil)
	var fe *migrate.FailedError
	if !errors.As(err, &fe) || fe.Version != 2 {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret_column_name") {
		t.Fatalf("error carries SQL: %v", err)
	}
	c := connect(t, db)
	var half, kept bool
	_ = c.QueryRow(ctx(t), `SELECT to_regclass('half') IS NOT NULL, to_regclass('kept') IS NOT NULL`).Scan(&half, &kept)
	if half || !kept {
		t.Fatalf("half=%v kept=%v: the failed migration must roll back whole, the earlier one stay", half, kept)
	}
	if h := history(t, c); len(h) != 1 || h[0].Version != 1 {
		t.Fatalf("history %+v", h)
	}
	// The next start retries it: there is no failed row to clear by hand.
	ms[1] = fake(2, "bad", "CREATE TABLE half (id int);")
	if _, err := migrate.Apply(ctx(t), secret.New(db.URL), ms, nil); err != nil {
		t.Fatalf("retry after a fix: %v", err)
	}
}

func fake(v int64, desc, sql string) migrate.Migration {
	return migrate.NewMigration(v, desc, sql)
}

func TestTwoMigratorsStartingTogetherApplyEachMigrationOnce(t *testing.T) {
	db := pgtest.NewEmpty(t)
	ms := shipped(t)
	var wg sync.WaitGroup
	reps := make([]migrate.Report, 4)
	errs := make([]error, 4)
	for i := range reps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reps[i], errs[i] = migrate.Apply(ctx(t), secret.New(db.URL), ms, nil)
		}()
	}
	wg.Wait()
	applied := 0
	for i := range reps {
		if errs[i] != nil {
			t.Fatalf("migrator %d: %v", i, errs[i])
		}
		applied += len(reps[i].Applied)
	}
	if applied != len(ms) {
		t.Fatalf("%d applications across 4 migrators, want %d: each file exactly once", applied, len(ms))
	}
	if n := len(history(t, connect(t, db))); n != len(ms) {
		t.Fatalf("%d history rows", n)
	}
}

// The advisory lock is the one SQLx takes: while another session holds it, Apply waits, and it
// gives up when its context ends. A Rust migrator started during a Go run waits the same way.
func TestApplyWaitsForTheSQLxAdvisoryLock(t *testing.T) {
	db := pgtest.NewEmpty(t)
	holder := connect(t, db)
	if _, err := holder.Exec(ctx(t), `SELECT pg_advisory_lock($1)`, migrate.LockID(db.Name)); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := migrate.Apply(short, secret.New(db.URL), shipped(t), nil)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a wait that ended with the context", err)
	}
	if _, err := holder.Exec(ctx(t), `SELECT pg_advisory_unlock($1)`, migrate.LockID(db.Name)); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Apply(ctx(t), secret.New(db.URL), shipped(t), nil); err != nil {
		t.Fatalf("after the lock was released: %v", err)
	}
}

func TestVerifyReportsWhatApplyWouldDoAndChangesNothing(t *testing.T) {
	db := pgtest.NewEmpty(t)
	u, ms := secret.New(db.URL), shipped(t)
	if err := migrate.Verify(ctx(t), u, ms); !errors.Is(err, migrate.ErrNoHistory) {
		t.Fatalf("empty database: %v", err)
	}
	var tables int
	if err := connect(t, db).QueryRow(ctx(t), `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("verify created %d tables", tables)
	}
	if _, err := migrate.Apply(ctx(t), u, ms[:5], nil); err != nil {
		t.Fatal(err)
	}
	err := migrate.Verify(ctx(t), u, ms)
	var pe *migrate.PendingError
	if !errors.As(err, &pe) || len(pe.Versions) != len(ms)-5 || pe.Versions[0] != ms[5].Version {
		t.Fatalf("pending err = %v", err)
	}
	if _, err := migrate.Apply(ctx(t), u, ms, nil); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Verify(ctx(t), u, ms); err != nil {
		t.Fatalf("complete history: %v", err)
	}
	altered := append([]migrate.Migration(nil), ms...)
	altered[0].Checksum = append([]byte{1}, altered[0].Checksum[1:]...)
	var ce *migrate.ChecksumError
	if err := migrate.Verify(ctx(t), u, altered); !errors.As(err, &ce) {
		t.Fatalf("altered: %v", err)
	}
}

func TestErrorsNeverCarryTheConnectionURL(t *testing.T) {
	bad := secret.New("postgres://user:pw-canary-123@127.0.0.1:1/nodb?connect_timeout=1")
	for name, f := range map[string]func() error{
		"apply":  func() error { _, err := migrate.Apply(ctx(t), bad, shipped(t), nil); return err },
		"verify": func() error { return migrate.Verify(ctx(t), bad, shipped(t)) },
	} {
		err := f()
		if err == nil || strings.Contains(err.Error(), "pw-canary") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
