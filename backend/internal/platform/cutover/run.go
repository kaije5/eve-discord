package cutover

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// ErrRefused means the run found a reason not to change anything. The Report lists the reasons.
var ErrRefused = errors.New("cutover refused")

// Hooks let a test stop the run at a phase boundary, as a crash would. Production leaves them nil.
type Hooks struct {
	// BeforeCommit runs inside the phase's transaction, after its work and its log row. An error
	// rolls the whole phase back.
	BeforeCommit func(Phase) error
	// AfterCommit runs once the phase is durable. An error stops the run there.
	AfterCommit func(Phase) error
}

// Options configures one run. Nothing here is read from the environment: the command does that.
type Options struct {
	// DatabaseURL is the restored copy. Never the live database.
	DatabaseURL secret.Secret
	// ExpectDatabase is the name the operator believes this URL points at. A different name is
	// refused, so a wrong URL cannot be mistaken for the right one.
	ExpectDatabase string
	// Migrations is the history this build ships; the database must match it exactly.
	Migrations []migrate.Migration
	// Redis is a client for the server both namespaces live on.
	Redis *redis.Client
	// LegacyNamespace is the namespace the Rust backend used; NewNamespace is the never-used one
	// the Go backend will use. The marker binds the database to NewNamespace.
	LegacyNamespace, NewNamespace string
	// ActiveWindow is how recently a legacy consumer may have been active before it counts as a
	// live writer. Zero means one minute.
	ActiveWindow time.Duration
	// Apply makes changes. The default is a dry run that writes nothing.
	Apply bool
	// AcceptUncertain acknowledges sends that may have left the system, which are quarantined and
	// never resent. Without it an apply is refused while any exist.
	AcceptUncertain bool
	// Clock supplies the cutover boundary. Inject a manual clock in tests.
	Clock clock.Clock
	// NewRunID names the run; the default is random.
	NewRunID func() string
	Hooks    Hooks
}

func (o *Options) validate() error {
	switch {
	case o.DatabaseURL.Reveal() == "":
		return errors.New("cutover: a database URL is required")
	case o.ExpectDatabase == "":
		return errors.New("cutover: the expected database name is required")
	case len(o.Migrations) == 0:
		return errors.New("cutover: the migration history is required")
	case o.Redis == nil:
		return errors.New("cutover: a Redis client is required")
	case o.Clock == nil:
		return errors.New("cutover: a clock is required")
	case !nsRE.MatchString(o.LegacyNamespace):
		return errors.New("cutover: the legacy Redis namespace is required and may use letters, digits, '.', '_' and '-'")
	case !nsRE.MatchString(o.NewNamespace):
		return errors.New("cutover: the new Redis namespace is required and may use letters, digits, '.', '_' and '-'")
	}
	if o.ActiveWindow <= 0 {
		o.ActiveWindow = time.Minute
	}
	if o.NewRunID == nil {
		o.NewRunID = func() string {
			var b [12]byte
			_, _ = rand.Read(b[:])
			return hex.EncodeToString(b[:])
		}
	}
	return nil
}

const appName = "eve-companion-cutover"

func connect(ctx context.Context, url secret.Secret) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(url.Reveal())
	if err != nil {
		return nil, errors.New("cutover: the database URL is invalid")
	}
	cfg.RuntimeParams["application_name"] = appName
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("cutover stopped: %w", ctx.Err())
		}
		return nil, errors.New("cutover: cannot connect to PostgreSQL")
	}
	return conn, nil
}

// Run inspects the database and, when Options.Apply is set and nothing blocks it, takes the next
// unfinished phases. It is safe to call again after any interruption and after completion.
func Run(ctx context.Context, o Options) (*Report, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	conn, err := connect(ctx, o.DatabaseURL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.Background())

	rep := &Report{Mode: "dry-run", State: "not-started"}
	if o.Apply {
		rep.Mode = "apply"
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('eve-companion-cutover', 0))`).Scan(&locked); err != nil {
		return nil, fmt.Errorf("cutover: take the run lock: %w", err)
	}
	if !locked {
		rep.Blockers = append(rep.Blockers, "another cutover run holds the lock on this database")
		return refuse(rep, o)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended('eve-companion-cutover', 0))`)
	}()

	if err := conn.QueryRow(ctx, `SELECT current_database()`).Scan(&rep.Database); err != nil {
		return nil, fmt.Errorf("cutover: read the database name: %w", err)
	}
	if rep.Database != o.ExpectDatabase {
		rep.Blockers = append(rep.Blockers, fmt.Sprintf("database: connected to %q, expected %q", rep.Database, o.ExpectDatabase))
		return refuse(rep, o)
	}
	led, err := readLedger(ctx, conn)
	if err != nil {
		return nil, err
	}
	rep.Phases = led.phases
	if led.complete {
		return alreadyComplete(ctx, conn, rep, led, o)
	}
	if led.exists {
		rep.State = "in-progress"
	}

	// Schema: the history must be exactly the one this build ships. migrate.Verify uses its own
	// short session, which is gone before the writer check below.
	if err := migrate.Verify(ctx, o.DatabaseURL, o.Migrations); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		rep.Blockers = append(rep.Blockers, "schema: "+err.Error())
		return refuse(rep, o)
	}
	if led.exists && (led.database != rep.Database || led.legacy != o.LegacyNamespace || led.fresh != o.NewNamespace) {
		rep.Blockers = append(rep.Blockers, "ledger: an unfinished run recorded a different database or Redis namespaces; resume it with the same options")
	}

	if rep.Counts, err = countRows(ctx, conn); err != nil {
		return nil, err
	}
	boundary := int64(o.Clock.Now())
	outboxHWM, eventHWM := int64(maxHWM), int64(maxHWM)
	if led.exists {
		boundary = led.boundary
		if led.outboxHWM != nil {
			outboxHWM = *led.outboxHWM
		}
		if led.eventHWM != nil {
			eventHWM = *led.eventHWM
		}
	}
	if rep.Effects, err = classifyEffects(ctx, conn, boundary, outboxHWM, eventHWM); err != nil {
		return nil, err
	}
	rep.Writers.RunningAttempts = total(rep.Effects, "execution", cUncertain) + total(rep.Effects, "execution", cInterrupted)

	n, canSee, err := writerSessions(ctx, conn)
	if err != nil {
		return nil, err
	}
	rep.Writers.Sessions = n
	switch {
	case !canSee:
		rep.Blockers = append(rep.Blockers, "writers: this role cannot see other sessions, so the absence of writers cannot be shown; use a superuser or a member of pg_read_all_stats")
	case n > 0:
		rep.Blockers = append(rep.Blockers, fmt.Sprintf("writers: %d other session(s) are connected to this database; stop the Rust backend and every other client", n))
	}
	rb, active, err := redisFindings(ctx, o.Redis, o.LegacyNamespace, o.NewNamespace, o.ActiveWindow, true)
	if err != nil {
		return nil, err
	}
	rep.Writers.ActiveConsumers = active
	rep.Blockers = append(rep.Blockers, rb...)

	if c := total(rep.Effects, "outbox", cUnclassified); c > 0 {
		rep.Blockers = append(rep.Blockers, fmt.Sprintf("unclassified: %d outbox row(s) have an event type or history this tool has no rule for", c))
	}
	if c := total(rep.Effects, "notification", "block_repair_pending"); c > 0 {
		rep.Blockers = append(rep.Blockers, fmt.Sprintf("block repair: %d notification(s) recorded a recipient refusal whose account repair has not run; let the Rust backend finish them before the fence", c))
	}
	if c := total(rep.Effects, "outbox", cUncertain) + total(rep.Effects, "execution", cUncertain) + total(rep.Effects, "notification", cUncertain); c > 0 && !o.AcceptUncertain {
		rep.Blockers = append(rep.Blockers, fmt.Sprintf("uncertain: %d send(s) may already have left the system; they are quarantined and never resent, and an apply needs --accept-uncertain to say so", c))
	}
	if led.exists && led.outboxHWM != nil {
		var later, laterEvents int
		if err := conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM outbox WHERE id > $1), (SELECT count(*) FROM market_alerts_events WHERE event_id > $2)`, *led.outboxHWM, *led.eventHWM).Scan(&later, &laterEvents); err != nil {
			return nil, fmt.Errorf("cutover: look for new work: %w", err)
		}
		if later+laterEvents > 0 {
			rep.Blockers = append(rep.Blockers, fmt.Sprintf("work after the fence: %d outbox row(s) and %d event(s) were written after the fence of an unfinished run; they are new work and are never discarded, so the run stops until an operator decides", later, laterEvents))
		}
	}
	if !o.Apply || len(rep.Blockers) > 0 {
		return refuse(rep, o)
	}

	// Apply: take every unfinished phase in order.
	st := &runState{o: o, conn: conn, led: led, boundary: boundary}
	for _, p := range Phases {
		if st.led.done(p) {
			continue
		}
		if err := st.phase(ctx, p); err != nil {
			rep.Phases = st.led.phases
			return rep, err
		}
	}
	rep.State, rep.Phases = "complete", st.led.phases
	return rep, nil
}

// refuse returns the report; an apply with blockers is an error, a dry run is not.
func refuse(rep *Report, o Options) (*Report, error) {
	if o.Apply && len(rep.Blockers) > 0 {
		return rep, fmt.Errorf("%w: %d reason(s)", ErrRefused, len(rep.Blockers))
	}
	return rep, nil
}

func alreadyComplete(ctx context.Context, conn *pgx.Conn, rep *Report, led ledger, o Options) (*Report, error) {
	rep.Mode, rep.State = "already-complete", "complete"
	if led.markerNamespace != o.NewNamespace {
		rep.Blockers = append(rep.Blockers, "namespace: the completion marker is bound to a different Redis namespace than the one given")
		if o.Apply {
			return rep, fmt.Errorf("%w: %d reason(s)", ErrRefused, len(rep.Blockers))
		}
	}
	var err error
	if rep.Counts, err = countRows(ctx, conn); err != nil {
		return nil, err
	}
	return rep, nil
}

type runState struct {
	o        Options
	conn     *pgx.Conn
	led      ledger
	boundary int64
}

// phase runs one phase in one transaction together with its log row.
func (s *runState) phase(ctx context.Context, p Phase) error {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("cutover: begin %s: %w", p, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '300s'`); err != nil {
		return fmt.Errorf("cutover: %s: %w", p, err)
	}
	detail, err := s.body(ctx, tx, p)
	if err != nil {
		return fmt.Errorf("cutover: phase %s: %w", p, err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO cutover.phase_log (phase, done_ms, detail) VALUES ($1, $2, $3)`, string(p), int64(s.o.Clock.Now()), detail); err != nil {
		return fmt.Errorf("cutover: log %s: %w", p, err)
	}
	if h := s.o.Hooks.BeforeCommit; h != nil {
		if err := h(p); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("cutover: commit %s: %w", p, err)
	}
	if s.led, err = readLedger(ctx, s.conn); err != nil {
		return err
	}
	if h := s.o.Hooks.AfterCommit; h != nil {
		if err := h(p); err != nil {
			return err
		}
	}
	return nil
}

// guard locks the tables a phase writes against concurrent writers and re-checks sessions.
func (s *runState) guard(ctx context.Context, tx pgx.Tx, tables string) error {
	if _, err := tx.Exec(ctx, `LOCK TABLE `+tables+` IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("a writer holds a lock on the tables: %w", err)
	}
	n, canSee, err := writerSessions(ctx, tx)
	if err != nil {
		return err
	}
	if !canSee || n > 0 {
		return fmt.Errorf("%w: a writer is connected to the database", ErrRefused)
	}
	return nil
}

func (s *runState) hwms() (outbox, events int64) {
	outbox, events = maxHWM, maxHWM
	if s.led.outboxHWM != nil {
		outbox = *s.led.outboxHWM
	}
	if s.led.eventHWM != nil {
		events = *s.led.eventHWM
	}
	return
}

// The tables of each phase come from a fixed list, never from input.
const (
	writerTables = `outbox, job_executions, scheduled_jobs, market_alerts_notifications, market_alerts_events, grants_grants, grants_sync_state`
)

func (s *runState) body(ctx context.Context, tx pgx.Tx, p Phase) (string, error) {
	now := int64(s.o.Clock.Now())
	switch p {
	case PhasePrepare:
		if _, err := tx.Exec(ctx, ddl); err != nil {
			return "", err
		}
		var db string
		if err := tx.QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO cutover.run (run_id, database_name, legacy_namespace, redis_namespace, boundary_ms, started_ms) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
			s.o.NewRunID(), db, s.o.LegacyNamespace, s.o.NewNamespace, s.boundary, now); err != nil {
			return "", err
		}
		return "ledger created", nil

	case PhaseFence:
		if err := s.guard(ctx, tx, writerTables); err != nil {
			return "", err
		}
		var outboxHWM, eventHWM int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT max(id) FROM outbox), 0), COALESCE((SELECT max(event_id) FROM market_alerts_events), 0)`).Scan(&outboxHWM, &eventHWM); err != nil {
			return "", err
		}
		counts, err := countRows(ctx, tx)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE cutover.run SET outbox_hwm = $1, event_hwm = $2, before_counts = $3`, outboxHWM, eventHWM, marshalCounts(counts)); err != nil {
			return "", err
		}
		return fmt.Sprintf("outbox_hwm=%d event_hwm=%d", outboxHWM, eventHWM), nil

	case PhaseGrants:
		if err := s.guard(ctx, tx, `grants_grants, grants_sync_state`); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO cutover.reset_grant (grant_id, previous_status, previous_generation, reset_ms)
SELECT grant_id, status, generation, $1::bigint FROM grants_grants WHERE created_at <= $2::bigint ON CONFLICT DO NOTHING`, now, s.boundary); err != nil {
			return "", err
		}
		tag, err := tx.Exec(ctx, `UPDATE grants_grants SET status = 'needs_reauth', generation = generation + 1, updated_at = $1 WHERE created_at <= $2`, now, s.boundary)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `UPDATE grants_sync_state SET error_state = 'reauth_required', next_eligible_at = NULL
WHERE grant_id IN (SELECT grant_id FROM cutover.reset_grant)`); err != nil {
			return "", err
		}
		return fmt.Sprintf("grants=%d", tag.RowsAffected()), nil

	case PhaseSchedules:
		if err := s.guard(ctx, tx, `scheduled_jobs`); err != nil {
			return "", err
		}
		var removed, oneShot, rebased int64
		for _, a := range []struct {
			action, where string
			n             *int64
		}{
			{"grants_sync_removed", `starts_with(schedule_key, 'grants-sync:') AND $2::bigint IS NOT NULL`, &removed},
			{"one_shot_retired", `enabled = 1 AND interval_ms IS NULL AND next_run_at < $2::bigint AND updated_at <= $2::bigint AND NOT starts_with(schedule_key, 'grants-sync:')`, &oneShot},
			{"rebased", `enabled = 1 AND interval_ms IS NOT NULL AND next_run_at < $2::bigint AND updated_at <= $2::bigint AND NOT starts_with(schedule_key, 'grants-sync:')`, &rebased},
		} {
			if _, err := tx.Exec(ctx, `INSERT INTO cutover.retired_schedule (schedule_key, action, previous, retired_ms)
SELECT schedule_key, $3::text, to_jsonb(s)::text, $1::bigint FROM scheduled_jobs s WHERE `+a.where+` ON CONFLICT DO NOTHING`, now, s.boundary, a.action); err != nil {
				return "", err
			}
			var sql string
			switch a.action {
			case "grants_sync_removed":
				sql = `DELETE FROM scheduled_jobs WHERE ` + a.where + ` AND $1::bigint IS NOT NULL`
			case "one_shot_retired":
				sql = `UPDATE scheduled_jobs SET enabled = 0, updated_at = $1 WHERE ` + a.where
			default:
				sql = `UPDATE scheduled_jobs SET next_run_at = $1, updated_at = $1 WHERE ` + a.where
			}
			tag, err := tx.Exec(ctx, sql, now, s.boundary)
			if err != nil {
				return "", err
			}
			*a.n = tag.RowsAffected()
		}
		return fmt.Sprintf("grants_sync_removed=%d one_shot_retired=%d rebased=%d", removed, oneShot, rebased), nil

	case PhaseOutbox:
		if err := s.guard(ctx, tx, `outbox, job_executions, job_completion_guards`); err != nil {
			return "", err
		}
		hwm, _ := s.hwms()
		groups, err := classifyOutbox(ctx, tx, hwm)
		if err != nil {
			return "", err
		}
		if len(groups[cUnclassified]) > 0 {
			return "", fmt.Errorf("%w: %d outbox row(s) are unclassified", ErrRefused, len(groups[cUnclassified]))
		}
		var moved int
		for _, class := range []string{cNotStarted, cRetry, cUncertain, cInterrupted, cAlreadyDone} {
			ids := groups[class]
			if len(ids) == 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO cutover.retired_outbox (id, event_id, event_type, queue, envelope, idempotency_key, status, attempts, available_at, created_at, published_at, last_error, class, retired_ms)
SELECT id, event_id, event_type, queue, envelope, idempotency_key, status, attempts, available_at, created_at, published_at, last_error, $2::text, $3::bigint
FROM outbox WHERE id = ANY($1) ON CONFLICT (id) DO NOTHING`, ids, class, now); err != nil {
				return "", err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM outbox WHERE id = ANY($1)`, ids); err != nil {
				return "", err
			}
			moved += len(ids)
		}
		return fmt.Sprintf("retired=%d", moved), nil

	case PhaseNotifications:
		if err := s.guard(ctx, tx, `market_alerts_notifications`); err != nil {
			return "", err
		}
		_, events := s.hwms()
		var blocking int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM market_alerts_notifications WHERE state = 'blocking' AND event_id <= $1`, events).Scan(&blocking); err != nil {
			return "", err
		}
		if blocking > 0 {
			return "", fmt.Errorf("%w: %d notification(s) still need their block repair", ErrRefused, blocking)
		}
		var cancelled, settled int64
		for _, a := range []struct {
			from, class, to, reason string
			n                       *int64
		}{
			{"pending", "CASE WHEN attempts = 0 THEN 'unsent' ELSE 'retry_unsent' END", "cancelled", "retired by cutover", &cancelled},
			{"sending", "'uncertain_send'", "failed", "unconfirmed by cutover", &settled},
		} {
			if _, err := tx.Exec(ctx, `INSERT INTO cutover.retired_notification (event_id, previous_state, previous_attempts, previous_error, class, retired_ms)
SELECT event_id, state, attempts, last_error, `+a.class+`, $1::bigint FROM market_alerts_notifications WHERE event_id <= $2::bigint AND state = $3::text ON CONFLICT DO NOTHING`, now, events, a.from); err != nil {
				return "", err
			}
			tag, err := tx.Exec(ctx, `UPDATE market_alerts_notifications SET state = $4, last_error = $5, next_attempt_at = NULL, updated_at = $1
WHERE event_id <= $2 AND state = $3`, now, events, a.from, a.to, a.reason)
			if err != nil {
				return "", err
			}
			*a.n = tag.RowsAffected()
		}
		return fmt.Sprintf("cancelled=%d settled_failed=%d", cancelled, settled), nil

	case PhaseExecutions:
		if err := s.guard(ctx, tx, `job_executions`); err != nil {
			return "", err
		}
		var sends []string
		for t, sends1 := range jobTypes {
			if sends1 {
				sends = append(sends, t)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO cutover.retired_execution (job_id, attempt, job_type, idempotency_key, previous_status, class, retired_ms)
SELECT job_id, attempt, job_type, idempotency_key, status, CASE WHEN job_type = ANY($3::text[]) THEN 'uncertain_send' ELSE 'interrupted_internal' END, $1::bigint
FROM job_executions WHERE status = 'running' AND started_at <= $2::bigint ON CONFLICT DO NOTHING`, now, s.boundary, sends); err != nil {
			return "", err
		}
		tag, err := tx.Exec(ctx, `UPDATE job_executions SET status = 'failed', finished_at = $1, error_category = $3,
error_message = 'closed by cutover; the effect, if any, is unconfirmed'
WHERE status = 'running' AND started_at <= $2`, now, s.boundary, retiredCategory)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("closed=%d", tag.RowsAffected()), nil

	case PhaseVerify:
		return s.verify(ctx, tx)

	case PhaseComplete:
		summary, err := s.summary(ctx, tx)
		if err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO cutover.marker (run_id, completed_ms, redis_namespace, summary)
SELECT run_id, $1::bigint, redis_namespace, $2::text FROM cutover.run ON CONFLICT DO NOTHING`, now, summary); err != nil {
			return "", err
		}
		return "marker written", nil
	}
	return "", fmt.Errorf("unknown phase %q", p)
}

// summary is what the marker records: counts of everything retired, no content.
func (s *runState) summary(ctx context.Context, q querier) (string, error) {
	out := map[string]int{}
	for k, sql := range map[string]string{
		"retired_outbox":       `SELECT count(*) FROM cutover.retired_outbox`,
		"retired_notification": `SELECT count(*) FROM cutover.retired_notification`,
		"retired_execution":    `SELECT count(*) FROM cutover.retired_execution`,
		"retired_schedule":     `SELECT count(*) FROM cutover.retired_schedule`,
		"reset_grant":          `SELECT count(*) FROM cutover.reset_grant`,
	} {
		n, err := scanInt(ctx, q, sql)
		if err != nil {
			return "", err
		}
		out[k] = n
	}
	b, _ := json.Marshal(out) // a map of integers cannot fail to encode
	return string(b), nil
}

// verify proves the end state: nothing that could publish, run, recover or send remains below the
// fence, every credential is unusable, and no preserved table lost or gained a row.
func (s *runState) verify(ctx context.Context, tx pgx.Tx) (string, error) {
	hwm, events := s.hwms()
	groups, err := classifyOutbox(ctx, tx, hwm)
	if err != nil {
		return "", err
	}
	for class, ids := range groups {
		if class != cSettled && len(ids) > 0 {
			return "", fmt.Errorf("verify: %d outbox row(s) of class %s could still publish or recover", len(ids), class)
		}
	}
	for _, c := range []struct {
		what, sql string
		args      []any
	}{
		{"notification(s) could still send", `SELECT count(*) FROM market_alerts_notifications WHERE state IN ('pending', 'sending', 'blocking') AND event_id <= $1`, []any{events}},
		{"attempt(s) are still running", `SELECT count(*) FROM job_executions WHERE status = 'running' AND started_at <= $1`, []any{s.boundary}},
		{"grant(s) are still usable", `SELECT count(*) FROM grants_grants WHERE status <> 'needs_reauth' AND created_at <= $1`, []any{s.boundary}},
		{"grant schedule(s) remain", `SELECT count(*) FROM scheduled_jobs WHERE starts_with(schedule_key, 'grants-sync:') AND updated_at <= $1`, []any{s.boundary}},
		{"schedule(s) would run before the boundary", `SELECT count(*) FROM scheduled_jobs WHERE enabled = 1 AND next_run_at < $1 AND updated_at <= $1`, []any{s.boundary}},
	} {
		n, err := scanInt(ctx, tx, c.sql, c.args...)
		if err != nil {
			return "", err
		}
		if n > 0 {
			return "", fmt.Errorf("verify: %d %s", n, c.what)
		}
	}
	after, err := countRows(ctx, tx)
	if err != nil {
		return "", err
	}
	before, err := unmarshalCounts(s.led.beforeCounts)
	if err != nil || len(before) == 0 {
		return "", errors.New("verify: the counts taken at the fence are missing")
	}
	now := tableCounts(after)
	archived := map[string]string{
		"outbox":         `SELECT count(*) FROM cutover.retired_outbox`,
		"scheduled_jobs": `SELECT count(*) FROM cutover.retired_schedule WHERE action = 'grants_sync_removed'`,
	}
	var problems []string
	for table, was := range before {
		want := was
		if sql, ok := archived[table]; ok {
			n, err := scanInt(ctx, tx, sql)
			if err != nil {
				return "", err
			}
			want = was - int64(n)
		}
		if now[table] != want {
			problems = append(problems, fmt.Sprintf("%s: %d rows, expected %d", table, now[table], want))
		}
	}
	for table := range now {
		if _, ok := before[table]; !ok {
			problems = append(problems, table+": a table appeared after the fence")
		}
	}
	if len(problems) > 0 {
		return "", errors.New("verify: row counts differ from the fence: " + strings.Join(problems, "; "))
	}
	return "ok", nil
}
