package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/cutover"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
)

const migrationsDir = "../../../migrations/postgres"

func environ(db pgtest.Database, rds redistest.Namespace) []string {
	return []string{"CUTOVER_DATABASE_URL=" + db.URL, "CUTOVER_REDIS_URL=" + rds.URL}
}

func call(t *testing.T, env []string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, env, &out, &errOut)
	return code, out.String(), errOut.String()
}

func base(db pgtest.Database, rds redistest.Namespace, more ...string) []string {
	return append([]string{"-expect-database", db.Name, "-legacy-namespace", rds.Prefix, "-new-namespace", rds.Prefix + "go", "-migrations-dir", migrationsDir}, more...)
}

func TestUsageErrorsExitTwoAndNeverPrintTheURL(t *testing.T) {
	db := pgtest.Migrated(t)
	rds := redistest.New(t)
	for name, c := range map[string]struct {
		env  []string
		args []string
		want string
	}{
		"no database url":            {[]string{"CUTOVER_REDIS_URL=" + rds.URL}, base(db, rds), "CUTOVER_DATABASE_URL"},
		"no redis url":               {[]string{"CUTOVER_DATABASE_URL=" + db.URL}, base(db, rds), "CUTOVER_REDIS_URL"},
		"no expected database":       {environ(db, rds), []string{"-legacy-namespace", "a", "-new-namespace", "b"}, "expect-database"},
		"apply without confirm":      {environ(db, rds), base(db, rds, "-apply"), "confirm-database"},
		"apply with a wrong confirm": {environ(db, rds), base(db, rds, "-apply", "-confirm-database", "other"), "confirm-database"},
		"unknown flag":               {environ(db, rds), base(db, rds, "-nope"), "nope"},
		"an argument":                {environ(db, rds), base(db, rds, "extra"), "unexpected"},
	} {
		code, out, errOut := call(t, c.env, c.args...)
		if code != 2 || !strings.Contains(errOut, c.want) {
			t.Errorf("%s: code %d, stderr %q", name, code, errOut)
		}
		if strings.Contains(out+errOut, db.URL) || strings.Contains(out+errOut, "postgres://") {
			t.Errorf("%s: output holds a connection URL", name)
		}
	}
}

func TestDryRunIsTheDefaultAndPrintsTheReportAsJSON(t *testing.T) {
	db := pgtest.Migrated(t)
	rds := redistest.New(t)
	code, out, errOut := call(t, environ(db, rds), base(db, rds, "-json")...)
	if code != 0 {
		t.Fatalf("code %d: %s", code, errOut)
	}
	var rep cutover.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("the output is not a report: %v\n%s", err, out)
	}
	if rep.Mode != "dry-run" || rep.State != "not-started" || len(rep.Counts) == 0 {
		t.Fatalf("%+v", rep)
	}
	if strings.Contains(out, db.URL) {
		t.Fatal("the report holds the connection URL")
	}
	code, out, _ = call(t, environ(db, rds), base(db, rds)...)
	if code != 0 || !strings.Contains(out, "Nothing was changed") {
		t.Fatalf("code %d\n%s", code, out)
	}
}

func TestABlockedRunExitsOneAndNamesTheReason(t *testing.T) {
	db := pgtest.Migrated(t)
	rds := redistest.New(t)
	args := base(db, rds)
	args[1] = "not_" + db.Name
	code, out, _ := call(t, environ(db, rds), args...)
	if code != 1 || !strings.Contains(out, "BLOCKED") || !strings.Contains(out, "database") {
		t.Fatalf("code %d\n%s", code, out)
	}
}

func TestApplyNeedsTheConfirmationAndThenCompletes(t *testing.T) {
	db := pgtest.Migrated(t)
	rds := redistest.New(t)
	code, out, errOut := call(t, environ(db, rds), base(db, rds, "-apply", "-confirm-database", db.Name, "-json")...)
	if code != 0 {
		t.Fatalf("code %d\n%s\n%s", code, out, errOut)
	}
	var rep cutover.Report
	if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.State != "complete" || rep.Mode != "apply" {
		t.Fatalf("%v %+v", err, rep)
	}
	code, out, _ = call(t, environ(db, rds), base(db, rds, "-apply", "-confirm-database", db.Name)...)
	if code != 0 || !strings.Contains(out, "already-complete") {
		t.Fatalf("code %d\n%s", code, out)
	}
}
