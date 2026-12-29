package cutover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Report is what a run tells the operator. It holds counts and classes only: no row content, no
// identifier of a person, no secret.
type Report struct {
	// Mode is "dry-run", "apply" or "already-complete".
	Mode string `json:"mode"`
	// State is the ledger state: "not-started", "in-progress" or "complete".
	State    string       `json:"state"`
	Database string       `json:"database"`
	Counts   []ClassCount `json:"counts"`
	Effects  []Effect     `json:"effects"`
	Writers  Writers      `json:"writers"`
	// Blockers are the reasons an apply would be refused. A dry run lists them, so the operator
	// sees them before the window. Empty means an apply with the same options would proceed.
	Blockers []string `json:"blockers"`
	// Phases are the phases recorded as finished, in order.
	Phases []string `json:"phases"`
}

// ClassCount is the row count of one data class.
type ClassCount struct {
	Class  string       `json:"class"`
	Rows   int64        `json:"rows"`
	Tables []TableCount `json:"tables"`
}

// TableCount is the row count of one table.
type TableCount struct {
	Table string `json:"table"`
	Rows  int64  `json:"rows"`
}

// Effect is a group of pending effects and what the cutover does with it.
type Effect struct {
	Kind        string `json:"kind"`
	Class       string `json:"class"`
	Disposition string `json:"disposition"`
	Count       int    `json:"count"`
}

// Writers is what the writer check saw.
type Writers struct {
	Sessions        int `json:"other_sessions"`
	ActiveConsumers int `json:"active_legacy_consumers"`
	RunningAttempts int `json:"running_attempts"`
}

// Dispositions.
const (
	dRetire     = "retire"
	dQuarantine = "quarantine"
	dCarry      = "carry"
	dKeep       = "keep"
	dRefuse     = "refuse"
	dReset      = "reset"
	dRebase     = "rebase"
	dClose      = "close"
	dCancel     = "cancel"
)

// Outbox classes.
const (
	cNotStarted   = "not_started"
	cRetry        = "retry_scheduled"
	cUncertain    = "uncertain_send"
	cInterrupted  = "interrupted_internal"
	cAlreadyDone  = "already_finished"
	cSettled      = "settled"
	cFailedFinal  = "failed_terminal"
	cUnclassified = "unclassified"
)

// jobTypes are the outbox event types of the L02 reference (contracts/messages/registry.json plus
// the scheduler's own event). true means a run can send a message a person sees, so an attempt
// that did not finish may have had that effect.
var jobTypes = map[string]bool{
	"SendNotification": true, "ContractsReminderTick": true, "ColoniesReminderTick": true,
	"grants.rotate_keys": false, "grants.sync": false, "EvaluateMarketAlerts": false, "SyncStaticData": false,
	"FetchMarketOrders": false, "FetchMarketHistory": false, "SampleMonitoring": false,
	"IndustryRecipeCheck": false, "IndustryCostRefresh": false, "RunRetention": false,
	"MarketSnapshotUpdated": false, "MarketBaselineUpdated": false, "ScheduledJobDue": false,
}

// JobTypes returns the known event types, for the test that compares them with the registry.
func JobTypes() []string {
	out := make([]string, 0, len(jobTypes))
	for k := range jobTypes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ledger is the run row, when it exists.
type ledger struct {
	exists              bool
	complete            bool
	runID               string
	database            string
	legacy, fresh       string
	boundary            int64
	outboxHWM, eventHWM *int64
	beforeCounts        string
	markerNamespace     string
	phases              []string
}

func readLedger(ctx context.Context, q querier) (ledger, error) {
	var l ledger
	var has bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('cutover.run') IS NOT NULL AND to_regclass('cutover.marker') IS NOT NULL AND to_regclass('cutover.phase_log') IS NOT NULL`).Scan(&has); err != nil {
		return l, fmt.Errorf("read the ledger: %w", err)
	}
	if !has {
		return l, nil
	}
	err := q.QueryRow(ctx, `SELECT run_id, database_name, legacy_namespace, redis_namespace, boundary_ms, outbox_hwm, event_hwm, COALESCE(before_counts, '') FROM cutover.run`).
		Scan(&l.runID, &l.database, &l.legacy, &l.fresh, &l.boundary, &l.outboxHWM, &l.eventHWM, &l.beforeCounts)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// The schema exists but no run was recorded (the first phase rolled back after DDL cannot
		// happen, but an operator could have created the tables by hand).
	case err != nil:
		return l, fmt.Errorf("read the ledger: %w", err)
	default:
		l.exists = true
	}
	var ns *string
	if err := q.QueryRow(ctx, `SELECT (SELECT redis_namespace FROM cutover.marker)`).Scan(&ns); err != nil {
		return l, fmt.Errorf("read the marker: %w", err)
	}
	if ns != nil {
		l.complete, l.markerNamespace = true, *ns
	}
	rows, err := q.Query(ctx, `SELECT phase FROM cutover.phase_log ORDER BY seq`)
	if err != nil {
		return l, fmt.Errorf("read the phase log: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return l, err
		}
		l.phases = append(l.phases, p)
	}
	return l, rows.Err()
}

func (l ledger) done(p Phase) bool {
	for _, q := range l.phases {
		if q == string(p) {
			return true
		}
	}
	return false
}

// classPrefix maps a table to its data class.
func classOf(table string) string {
	switch {
	case table == "_sqlx_migrations":
		return "history"
	case table == "outbox" || table == "scheduled_jobs" || strings.HasPrefix(table, "job_"):
		return "jobs"
	case strings.HasPrefix(table, "market_data_"):
		return "market-data"
	case strings.HasPrefix(table, "market_alerts_"):
		return "alerts"
	}
	if i := strings.IndexByte(table, '_'); i > 0 {
		switch p := table[:i]; p {
		case "accounts", "grants", "inventory", "contracts", "logistics", "colonies", "industry", "finance", "planning", "today", "monitoring":
			return p
		}
	}
	return "other"
}

var identRE = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// countRows counts every base table of the public schema, grouped by data class.
func countRows(ctx context.Context, q querier) ([]ClassCount, error) {
	rows, err := q.Query(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`)
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byClass := map[string]*ClassCount{}
	for _, n := range names {
		if !identRE.MatchString(n) {
			return nil, fmt.Errorf("table %q has a name the tool does not handle", n)
		}
		var c int64
		// The name comes from the catalog and was matched against a strict pattern above.
		if err := q.QueryRow(ctx, `SELECT count(*) FROM public.`+pgx.Identifier{n}.Sanitize()).Scan(&c); err != nil {
			return nil, fmt.Errorf("count %s: %w", n, err)
		}
		cl := classOf(n)
		cc := byClass[cl]
		if cc == nil {
			cc = &ClassCount{Class: cl}
			byClass[cl] = cc
		}
		cc.Rows += c
		cc.Tables = append(cc.Tables, TableCount{Table: n, Rows: c})
	}
	out := make([]ClassCount, 0, len(byClass))
	for _, c := range byClass {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Class < out[j].Class })
	return out, nil
}

func tableCounts(cs []ClassCount) map[string]int64 {
	m := map[string]int64{}
	for _, c := range cs {
		for _, t := range c.Tables {
			m[t.Table] = t.Rows
		}
	}
	return m
}

type outboxRow struct {
	id                       int64
	eventType, status        string
	lastStatus, lastCategory string
	finished                 bool
}

// classifyOutboxRow is the whole rule for an unfinished outbox row. A published row whose job
// finished is history; everything else that could still publish, run or recover is retired.
func classifyOutboxRow(r outboxRow) string {
	sends, known := jobTypes[r.eventType]
	switch {
	case !known:
		return cUnclassified
	case r.status == "published" && r.finished:
		return cSettled
	case r.finished:
		return cAlreadyDone
	case r.lastStatus == "running" || (r.lastStatus == "failed" && r.lastCategory == "Abandoned"):
		if sends {
			return cUncertain
		}
		return cInterrupted
	case r.lastStatus == "retry":
		return cRetry
	case r.lastStatus == "":
		return cNotStarted
	}
	return cUnclassified
}

const outboxRowsSQL = `
SELECT o.id, o.event_type, o.status,
  COALESCE((SELECT e.status FROM job_executions e WHERE e.idempotency_key = o.idempotency_key ORDER BY e.attempt DESC LIMIT 1), ''),
  COALESCE((SELECT e.error_category FROM job_executions e WHERE e.idempotency_key = o.idempotency_key ORDER BY e.attempt DESC LIMIT 1), ''),
  (EXISTS (SELECT 1 FROM job_executions e WHERE e.idempotency_key = o.idempotency_key
           AND (e.status IN ('succeeded', 'dead_lettered') OR (e.status = 'failed' AND COALESCE(e.error_category, '') <> 'Abandoned')))
   OR EXISTS (SELECT 1 FROM job_completion_guards g WHERE g.idempotency_key = o.idempotency_key))
FROM outbox o WHERE o.status IN ('pending', 'published') AND o.id <= $1 ORDER BY o.id`

// classifyOutbox groups the ids of every unfinished outbox row at or below hwm by class.
func classifyOutbox(ctx context.Context, q querier, hwm int64) (map[string][]int64, error) {
	rows, err := q.Query(ctx, outboxRowsSQL, hwm)
	if err != nil {
		return nil, fmt.Errorf("read the outbox: %w", err)
	}
	defer rows.Close()
	out := map[string][]int64{}
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.id, &r.eventType, &r.status, &r.lastStatus, &r.lastCategory, &r.finished); err != nil {
			return nil, err
		}
		c := classifyOutboxRow(r)
		out[c] = append(out[c], r.id)
	}
	return out, rows.Err()
}

func sendsJobType(t string) bool { return jobTypes[t] }

type effectBuilder struct{ list []Effect }

func (b *effectBuilder) add(kind, class, disposition string, n int) {
	b.list = append(b.list, Effect{Kind: kind, Class: class, Disposition: disposition, Count: n})
}

func scanInt(ctx context.Context, q querier, sql string, args ...any) (int, error) {
	var n int
	if err := q.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// classifyEffects reads every pending effect at or below the high-water marks and names what
// the cutover does with it. boundary decides which schedules are overdue.
func classifyEffects(ctx context.Context, q querier, boundary, outboxHWM, eventHWM int64) ([]Effect, error) {
	var b effectBuilder

	// Outbox.
	groups, err := classifyOutbox(ctx, q, outboxHWM)
	if err != nil {
		return nil, err
	}
	disp := map[string]string{cNotStarted: dRetire, cRetry: dRetire, cUncertain: dQuarantine, cInterrupted: dRetire, cAlreadyDone: dRetire, cSettled: dKeep, cUnclassified: dRefuse}
	for _, c := range []string{cNotStarted, cRetry, cUncertain, cInterrupted, cAlreadyDone, cSettled, cUnclassified} {
		b.add("outbox", c, disp[c], len(groups[c]))
	}
	n, err := scanInt(ctx, q, `SELECT count(*) FROM outbox WHERE status = 'failed' AND id <= $1`, outboxHWM)
	if err != nil {
		return nil, fmt.Errorf("count failed outbox rows: %w", err)
	}
	b.add("outbox", cFailedFinal, dKeep, n)

	// Attempts a dead process left running.
	rows, err := q.Query(ctx, `SELECT job_type FROM job_executions WHERE status = 'running' AND started_at <= $1`, boundary)
	if err != nil {
		return nil, fmt.Errorf("read running attempts: %w", err)
	}
	var sendRuns, internalRuns int
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		if jobTypes[t] {
			sendRuns++
		} else {
			internalRuns++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	b.add("execution", cUncertain, dQuarantine, sendRuns)
	b.add("execution", cInterrupted, dClose, internalRuns)

	// Notification attempts.
	type nk struct {
		state    string
		attempts int
	}
	nrows, err := q.Query(ctx, `SELECT state, attempts, count(*) FROM market_alerts_notifications WHERE event_id <= $1 GROUP BY state, attempts`, eventHWM)
	if err != nil {
		return nil, fmt.Errorf("read notifications: %w", err)
	}
	cn := map[string]int{}
	for nrows.Next() {
		var k nk
		var c int
		if err := nrows.Scan(&k.state, &k.attempts, &c); err != nil {
			nrows.Close()
			return nil, err
		}
		switch {
		case k.state == "pending" && k.attempts == 0:
			cn["unsent"] += c
		case k.state == "pending":
			cn["retry_unsent"] += c
		case k.state == "sending":
			cn[cUncertain] += c
		case k.state == "blocking":
			cn["block_repair_pending"] += c
		default:
			cn[cSettled] += c
		}
	}
	nrows.Close()
	if err := nrows.Err(); err != nil {
		return nil, err
	}
	b.add("notification", "unsent", dCancel, cn["unsent"])
	b.add("notification", "retry_unsent", dCancel, cn["retry_unsent"])
	b.add("notification", cUncertain, dQuarantine, cn[cUncertain])
	b.add("notification", "block_repair_pending", dRefuse, cn["block_repair_pending"])
	b.add("notification", cSettled, dKeep, cn[cSettled])

	// Durable records Go carries forward from their own tables.
	for _, c := range []struct {
		kind, class, disp, sql string
	}{
		{"reservation", "active", dCarry, `SELECT count(*) FROM inventory_reservations WHERE state = 'active'`},
		{"reservation", cSettled, dKeep, `SELECT count(*) FROM inventory_reservations WHERE state <> 'active'`},
		{"hold", "trip_hold", dCarry, `SELECT count(*) FROM logistics_holds`},
		{"hold", "pending_release", dCarry, `SELECT count(*) FROM logistics_pending_releases`},
		{"hold", "demand_holder", dCarry, `SELECT count(*) FROM market_data_demand_holders`},
		{"reminder", "pending", dCarry, `SELECT (SELECT count(*) FROM contracts_reminders WHERE state = 'pending') + (SELECT count(*) FROM colonies_reminders WHERE state = 'pending')`},
		{"obligation", "pending_purge", dCarry, `SELECT count(*) FROM grants_pending_purges`},
		{"obligation", "pending_removal", dCarry, `SELECT count(*) FROM accounts_pending_removals`},
		{"grant", "reset_to_reauthorisation", dReset, `SELECT count(*) FROM grants_grants`},
	} {
		n, err := scanInt(ctx, q, c.sql)
		if err != nil {
			return nil, fmt.Errorf("count %s %s: %w", c.kind, c.class, err)
		}
		b.add(c.kind, c.class, c.disp, n)
	}

	// Schedules.
	srows, err := q.Query(ctx, `SELECT schedule_key, enabled, interval_ms, next_run_at FROM scheduled_jobs`)
	if err != nil {
		return nil, fmt.Errorf("read schedules: %w", err)
	}
	sc := map[string]int{}
	for srows.Next() {
		var key string
		var enabled, next int64
		var interval *int64
		if err := srows.Scan(&key, &enabled, &interval, &next); err != nil {
			srows.Close()
			return nil, err
		}
		switch {
		case strings.HasPrefix(key, grantSchedulePrefix):
			sc["grants_sync_removed"]++
		case enabled == 0:
			sc["disabled"]++
		case interval == nil && next < boundary:
			sc["one_shot_retired"]++
		case next < boundary:
			sc["rebased"]++
		default:
			sc["kept"]++
		}
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return nil, err
	}
	b.add("schedule", "grants_sync_removed", dRetire, sc["grants_sync_removed"])
	b.add("schedule", "one_shot_retired", dRetire, sc["one_shot_retired"])
	b.add("schedule", "rebased", dRebase, sc["rebased"])
	b.add("schedule", "kept", dKeep, sc["kept"])
	b.add("schedule", "disabled", dKeep, sc["disabled"])
	return b.list, nil
}

const grantSchedulePrefix = "grants-sync:"

func total(es []Effect, kind, class string) int {
	for _, e := range es {
		if e.Kind == kind && e.Class == class {
			return e.Count
		}
	}
	return 0
}

// writerSessions counts other client sessions on this database. It reports canSee=false when the
// role cannot see other roles' sessions, because then "none" proves nothing.
func writerSessions(ctx context.Context, q querier) (n int, canSee bool, err error) {
	if err := q.QueryRow(ctx, `SELECT COALESCE((SELECT rolsuper OR pg_has_role(current_user, 'pg_read_all_stats', 'member') FROM pg_roles WHERE rolname = current_user), false)`).Scan(&canSee); err != nil {
		return 0, false, fmt.Errorf("check privileges: %w", err)
	}
	if err := q.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND backend_type = 'client backend'`).Scan(&n); err != nil {
		return 0, canSee, fmt.Errorf("count sessions: %w", err)
	}
	return n, canSee, nil
}

var nsRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// redisFindings checks the two namespaces. freshRequired is false once the run is complete,
// because by then Go may be using the namespace.
func redisFindings(ctx context.Context, c *redis.Client, legacy, fresh string, window time.Duration, freshRequired bool) (blockers []string, active int, err error) {
	if legacy == fresh {
		blockers = append(blockers, "namespace: the new Redis namespace is the same as the legacy one")
	}
	if freshRequired {
		n, err := countKeys(ctx, c, fresh+":*", 1)
		if err != nil {
			return nil, 0, fmt.Errorf("redis: %w", err)
		}
		if n > 0 {
			blockers = append(blockers, "namespace: the new Redis namespace already holds keys; choose one that was never used")
		}
	}
	var cursor uint64
	for {
		keys, next, err := c.Scan(ctx, cursor, legacy+":*", 200).Result()
		if err != nil {
			return nil, 0, fmt.Errorf("redis: %w", err)
		}
		for _, k := range keys {
			if t, err := c.Type(ctx, k).Result(); err != nil || t != "stream" {
				continue
			}
			groups, err := c.XInfoGroups(ctx, k).Result()
			if err != nil {
				continue
			}
			for _, g := range groups {
				cons, err := c.XInfoConsumers(ctx, k, g.Name).Result()
				if err != nil {
					continue
				}
				for _, co := range cons {
					if co.Idle < window {
						active++
					}
				}
			}
		}
		if cursor = next; cursor == 0 {
			break
		}
	}
	if active > 0 {
		blockers = append(blockers, fmt.Sprintf("writers: %d consumer(s) in the legacy Redis namespace were active within %s; stop the Rust backend and wait", active, window))
	}
	return blockers, active, nil
}

func countKeys(ctx context.Context, c *redis.Client, pattern string, stopAt int) (int, error) {
	var cursor uint64
	n := 0
	for {
		keys, next, err := c.Scan(ctx, cursor, pattern, 200).Result()
		if err != nil {
			return 0, err
		}
		n += len(keys)
		if n >= stopAt {
			return n, nil
		}
		if cursor = next; cursor == 0 {
			return n, nil
		}
	}
}

func marshalCounts(cs []ClassCount) string {
	b, _ := json.Marshal(tableCounts(cs)) // a map of strings to integers cannot fail to encode
	return string(b)
}

func unmarshalCounts(s string) (map[string]int64, error) {
	m := map[string]int64{}
	if s == "" {
		return m, nil
	}
	return m, json.Unmarshal([]byte(s), &m)
}

const maxHWM = math.MaxInt64
