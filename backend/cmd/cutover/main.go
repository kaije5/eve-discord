// Command cutover is the one-way switch from the Rust backend's database to the Go backend
// (plan G06.5 and G07). It is a dry run unless it is given -apply and the matching
// -confirm-database, and it is safe to run again after any interruption.
//
// Point it only at a restored copy. The connection strings come from the environment, never from
// arguments, so they are not visible in a process listing and never printed:
//
//	CUTOVER_DATABASE_URL   the restored copy
//	CUTOVER_REDIS_URL      the Redis server both namespaces live on
//
// Exit status: 0 when the run did what was asked (a dry run that nothing blocks, an apply that
// finished or was already finished), 1 when something blocks or failed, 2 for a usage error.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/cutover"
	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

func lookup(environ []string, name string) string {
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

func run(ctx context.Context, args, environ []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cutover", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		expect    = fs.String("expect-database", "", "name of the database the URL must point at (required)")
		legacy    = fs.String("legacy-namespace", "", "Redis namespace the Rust backend used (required)")
		fresh     = fs.String("new-namespace", "", "never-used Redis namespace the Go backend will use (required)")
		dir       = fs.String("migrations-dir", "migrations/postgres", "the shared migration history this build ships")
		apply     = fs.Bool("apply", false, "make the changes; without it nothing is written")
		confirm   = fs.String("confirm-database", "", "with -apply: the database name again, as confirmation")
		uncertain = fs.Bool("accept-uncertain", false, "accept that sends which may have left the system are quarantined and never resent")
		asJSON    = fs.Bool("json", false, "print the report as JSON")
		window    = fs.Duration("active-window", time.Minute, "a legacy consumer idle for less than this counts as a live writer")
	)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(stderr, "usage:", err)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "usage: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	dbURL, redisURL := lookup(environ, "CUTOVER_DATABASE_URL"), lookup(environ, "CUTOVER_REDIS_URL")
	switch {
	case dbURL == "":
		fmt.Fprintln(stderr, "usage: CUTOVER_DATABASE_URL is not set")
		return 2
	case redisURL == "":
		fmt.Fprintln(stderr, "usage: CUTOVER_REDIS_URL is not set")
		return 2
	case *expect == "":
		fmt.Fprintln(stderr, "usage: -expect-database is required")
		return 2
	case *apply && *confirm != *expect:
		fmt.Fprintln(stderr, "usage: -apply needs -confirm-database with the same name as -expect-database")
		return 2
	}
	ms, err := migrate.LoadVerified(*dir)
	if err != nil {
		fmt.Fprintln(stderr, "fatal:", err)
		return 2
	}
	ropt, err := redis.ParseURL(redisURL)
	if err != nil {
		fmt.Fprintln(stderr, "usage: CUTOVER_REDIS_URL is not a Redis URL")
		return 2
	}
	rc := redis.NewClient(ropt)
	defer rc.Close()

	rep, err := cutover.Run(ctx, cutover.Options{
		DatabaseURL: secret.New(dbURL), ExpectDatabase: *expect, Migrations: ms,
		Redis: rc, LegacyNamespace: *legacy, NewNamespace: *fresh, ActiveWindow: *window,
		Apply: *apply, AcceptUncertain: *uncertain, Clock: clock.System{},
	})
	if rep != nil {
		if *asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			if encErr := enc.Encode(rep); encErr != nil {
				fmt.Fprintln(stderr, "fatal: could not write the report")
				return 1
			}
		} else {
			fmt.Fprint(stdout, rep.Text())
		}
	}
	switch {
	case err == nil && rep != nil && len(rep.Blockers) == 0:
		return 0
	case err == nil:
		return 1 // a dry run that an apply would refuse
	case errors.Is(err, cutover.ErrRefused):
		fmt.Fprintln(stderr, "refused:", err)
		return 1
	case rep == nil:
		// A configuration error from the package (a bad namespace) is a usage error.
		fmt.Fprintln(stderr, "usage:", err)
		return 2
	}
	fmt.Fprintln(stderr, "fatal:", err)
	return 1
}
