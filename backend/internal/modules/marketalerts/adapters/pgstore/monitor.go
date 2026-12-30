package pgstore

import (
	"context"
	"errors"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	mon "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// Work-verification evidence for alert evaluation and notification delivery (ADR 0026). Every
// statement here only reads: sampling can never evaluate an alert or send a message.
var (
	coverageGroups = pg.Static("marketalerts.monitor.coverage_groups",
		`SELECT region_id, type_id, window_days, covered_observed_at, covered_baseline_revision, covered_inputs_valid,
COUNT(*), MIN(updated_at), MAX(last_evaluated_at)
FROM market_alerts_alerts WHERE status = 'active'
GROUP BY region_id, type_id, window_days, covered_observed_at, covered_baseline_revision, covered_inputs_valid
ORDER BY region_id, type_id`)
	openDeliveries = pg.Static("marketalerts.monitor.open_deliveries",
		`SELECT state,
CASE WHEN state = 'pending' THEN COALESCE(next_attempt_at, updated_at) <= $1::bigint
ELSE updated_at + $2::bigint <= $1::bigint END,
COUNT(*),
MIN(CASE WHEN state = 'pending' THEN COALESCE(next_attempt_at, updated_at) ELSE updated_at + $2::bigint END)
FROM market_alerts_notifications
WHERE state IN ('pending', 'sending', 'blocking')
GROUP BY 1, 2`)
	missingDeliveries = pg.Static("marketalerts.monitor.missing_deliveries",
		`SELECT COUNT(*), MIN(e.created_at)
FROM market_alerts_events e
LEFT JOIN market_alerts_notifications n ON n.event_id = e.event_id
WHERE e.created_at >= $1::bigint AND e.delivery = 'pending' AND e.outcome = 'triggered' AND n.event_id IS NULL`)
	finishedDeliveries = pg.Static("marketalerts.monitor.finished_deliveries",
		`SELECT state,
CASE WHEN last_error = 'unconfirmed' THEN 'unconfirmed'
WHEN last_error IN ('50278', '50007', 'permission_denied', 'invalid_destination') THEN 'rejected'
ELSE 'other' END,
COUNT(*)
FROM market_alerts_notifications
WHERE state IN ('sent', 'failed', 'cancelled', 'suppressed_no_consent', 'suppressed_blocked') AND updated_at >= $1::bigint
GROUP BY 1, 2`)
	suppressedEvents = pg.Static("marketalerts.monitor.suppressed_events",
		`SELECT COUNT(*) FROM market_alerts_events
WHERE created_at >= $1::bigint AND delivery IN ('suppressed_cooldown', 'suppressed_no_consent', 'suppressed_blocked')`)
	crossingsInWindow = pg.Static("marketalerts.monitor.crossings",
		`SELECT COUNT(*) FROM market_alerts_events WHERE created_at >= $1::bigint`)
	lastSent = pg.Static("marketalerts.monitor.last_sent",
		`SELECT MAX(updated_at) FROM market_alerts_notifications WHERE state = 'sent'`)
)

// MonitorDB is what the monitors need; *pg.Pool satisfies it.
type MonitorDB interface {
	Query(ctx context.Context, st pg.Stmt, args ...any) (pg.Rows, error)
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
}

// deliveryWindowMs is how far back outcomes, crossings and finished rows are counted.
const deliveryWindowMs = int64(24 * time.Hour / time.Millisecond)

var errOutOfRange = errors.New("marketalerts: a stored row has an out-of-range value")

func count(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// EvaluationMonitor reports whether the active alerts have been evaluated against the inputs
// that exist. It reads the alert coverage proof and, through the kernel ports, the demanded
// markets and the holds, never another module's tables.
type EvaluationMonitor struct {
	db             MonitorDB
	inputs         mon.MarketInputs
	holds          mon.DemandAudit
	freshnessLimit time.Duration
	unprovenSince  clock.Millis
}

// NewEvaluationMonitor returns the monitor. freshnessLimit is how old a snapshot may be and still
// count as an input; unprovenSince floors the age of rows that carry no baseline proof, so time
// before monitoring existed is never blamed on the evaluator.
func NewEvaluationMonitor(db MonitorDB, inputs mon.MarketInputs, holds mon.DemandAudit, freshnessLimit time.Duration, unprovenSince clock.Millis) *EvaluationMonitor {
	return &EvaluationMonitor{db: db, inputs: inputs, holds: holds, freshnessLimit: freshnessLimit, unprovenSince: unprovenSince}
}

var _ mon.StageProvider = (*EvaluationMonitor)(nil)

// Stage is the stage this monitor reports.
func (*EvaluationMonitor) Stage() mon.Stage { return mon.Evaluation }

// group is the active alerts that share a market, window and coverage proof.
type group struct {
	market                                           market.Market
	window                                           *uint32
	coveredObserved, coveredRevision, coveredInputOK *int64
	count                                            uint64
	// since is the earliest updated_at: the activation or last evaluation of the group's oldest alert.
	since int64
}

// unit names this group's outstanding work for one reason: the market, window and the coverage the
// alerts hold. It changes when the work changes (an evaluation advances the coverage) and not when
// a newer snapshot arrives for work that is still unfinished.
func (g group) unit(reason mon.Reason) uint64 {
	part := func(v *int64) int64 {
		if v == nil {
			return -1
		}
		return *v
	}
	window := int64(-1)
	if g.window != nil {
		window = int64(*g.window)
	}
	return mon.DueUnitID(int64(g.market.Region), int64(g.market.Type), window, part(g.coveredObserved), part(g.coveredRevision), part(g.coveredInputOK), int64(reason.Rank()))
}

func (m *EvaluationMonitor) groups(ctx context.Context) ([]group, *int64, error) {
	rows, err := m.db.Query(ctx, coverageGroups)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []group
	var last *int64
	for rows.Next() {
		var region, typ, n, since int64
		var window, obs, rev, valid, evaluated *int64
		if err := rows.Scan(&region, &typ, &window, &obs, &rev, &valid, &n, &since, &evaluated); err != nil {
			return nil, nil, err
		}
		if region < 0 || region > 1<<32-1 || typ < 0 || typ > 1<<32-1 || n < 0 || (window != nil && (*window < 0 || *window > 1<<32-1)) {
			return nil, nil, errOutOfRange
		}
		g := group{market: market.Market{Region: id.Region(region), Type: id.Type(typ)}, coveredObserved: obs, coveredRevision: rev,
			coveredInputOK: valid, count: uint64(n), since: since}
		if window != nil {
			w := uint32(*window)
			g.window = &w
		}
		if evaluated != nil && (last == nil || *evaluated > *last) {
			v := *evaluated
			last = &v
		}
		out = append(out, g)
	}
	return out, last, rows.Err()
}

type verdict int

const (
	isCurrent verdict = iota
	isWaiting
	isDue
)

// Collect classifies every active alert at cutoff as current, waiting for inputs, or due.
func (m *EvaluationMonitor) Collect(ctx context.Context, cutoff clock.Millis) (mon.StageEvidence, error) {
	// One grouped read: the result is bounded by markets and proof states, not by alerts.
	groups, lastSuccess, err := m.groups(ctx)
	if err != nil {
		return mon.StageEvidence{}, err
	}
	demanded, err := m.inputs.Demanded(ctx)
	if err != nil {
		return mon.StageEvidence{}, err
	}
	states := make(map[market.Market]mon.DemandedMarket, len(demanded))
	for _, d := range demanded {
		states[d.Market] = d
	}
	counts, err := m.holds.HolderCounts(ctx, application.HolderPrefix)
	if err != nil {
		return mon.StageEvidence{}, err
	}
	held := make(map[market.Market]uint64, len(counts))
	for _, c := range counts {
		held[c.Market] = c.Count
	}
	// Active alerts beyond the holds that exist have lost their demand: nothing collects for them.
	// Which alert is short does not matter, only how many.
	wanted := map[market.Market]uint64{}
	for _, g := range groups {
		wanted[g.market] += g.count
	}
	missing := make(map[market.Market]uint64, len(wanted))
	for mk, w := range wanted {
		if h := held[mk]; w > h {
			missing[mk] = w - h
		}
	}

	e := mon.StageEvidence{ObservedAt: cutoff, Outstanding: map[mon.Reason]uint64{}, Outcomes: map[mon.Outcome]uint64{}, DueUnits: map[uint64]clock.Millis{}}
	if lastSuccess != nil {
		v := clock.Millis(*lastSuccess)
		e.LastSuccess = &v
	}
	add := func(reason mon.Reason, n uint64, due *int64, unit uint64) {
		e.Outstanding[reason] += n
		if due == nil {
			return
		}
		at := clock.Millis(*due)
		if e.OldestDueSince == nil || at < *e.OldestDueSince {
			e.OldestDueSince = &at
		}
		if prev, ok := e.DueUnits[unit]; !ok || at < prev {
			e.DueUnits[unit] = at
		}
	}
	for _, g := range groups {
		e.Expected += g.count
		lost := min(g.count, missing[g.market])
		missing[g.market] -= lost
		if lost > 0 {
			since := g.since
			add(mon.AlertDemandMissing, lost, &since, g.unit(mon.AlertDemandMissing))
		}
		n := g.count - lost
		if n == 0 {
			continue
		}
		var state *mon.DemandedMarket
		if d, ok := states[g.market]; ok {
			state = &d
		}
		switch v, reason, since := m.classify(g, state, cutoff); v {
		case isCurrent:
			e.Current += n
		case isWaiting:
			add(mon.AlertWaitingInputs, n, nil, 0)
		default:
			add(reason, n, &since, g.unit(reason))
		}
	}
	return e, nil
}

func (m *EvaluationMonitor) classify(g group, state *mon.DemandedMarket, cutoff clock.Millis) (verdict, mon.Reason, int64) {
	if state == nil || state.Snapshot == nil {
		return isWaiting, "", 0
	}
	snap := state.Snapshot
	if int64(cutoff)-int64(snap.ObservedAt) > m.freshnessLimit.Milliseconds() {
		return isWaiting, "", 0
	}
	var revision *int64
	if g.window != nil {
		rev, ok := state.Baselines[*g.window]
		if !ok {
			return isWaiting, "", 0
		}
		v := int64(rev)
		revision = &v
	}
	if g.coveredObserved == nil || *g.coveredObserved != int64(snap.ObservedAt) {
		return isDue, mon.AlertPending, max(g.since, int64(snap.FetchedAt))
	}
	if g.coveredInputOK != nil && *g.coveredInputOK == 0 {
		return isWaiting, "", 0
	}
	if revision != nil && (g.coveredRevision == nil || *g.coveredRevision != *revision) {
		since := max(g.since, *revision)
		if g.coveredRevision == nil {
			// No proof was ever recorded (evaluated before proofs existed): do not invent one, and
			// do not blame the evaluator for time before monitoring.
			since = max(since, int64(m.unprovenSince))
		}
		return isDue, mon.AlertBaselineOutdated, since
	}
	return isCurrent, "", 0
}

// DeliveryMonitor reports whether crossings became deliveries and how the deliveries ended. It
// holds no sink, so sampling can never send a message.
type DeliveryMonitor struct{ db MonitorDB }

// NewDeliveryMonitor returns the monitor over db (a *pg.Pool).
func NewDeliveryMonitor(db MonitorDB) *DeliveryMonitor { return &DeliveryMonitor{db: db} }

var _ mon.StageProvider = (*DeliveryMonitor)(nil)

// Stage is the stage this monitor reports.
func (*DeliveryMonitor) Stage() mon.Stage { return mon.Delivery }

// Collect reads the open and finished delivery rows at cutoff.
func (m *DeliveryMonitor) Collect(ctx context.Context, cutoff clock.Millis) (mon.StageEvidence, error) {
	now := int64(cutoff)
	windowStart := now - deliveryWindowMs
	e := mon.StageEvidence{ObservedAt: cutoff, Outstanding: map[mon.Reason]uint64{}, Outcomes: map[mon.Outcome]uint64{}, DueUnits: map[uint64]clock.Millis{}}
	add := func(reason mon.Reason, n uint64, due *int64) {
		e.Outstanding[reason] += n
		if due == nil {
			return
		}
		at := clock.Millis(*due)
		if e.OldestDueSince == nil || at < *e.OldestDueSince {
			e.OldestDueSince = &at
		}
	}

	// Open rows. A first attempt is due when queued, a retry at its stored deadline, and a claim or
	// block repair is stuck once it outlives the worker timeout.
	open, err := m.db.Query(ctx, openDeliveries, now, application.WorkerTimeout.Milliseconds())
	if err != nil {
		return mon.StageEvidence{}, err
	}
	var openTotal uint64
	for open.Next() {
		var state string
		var due bool
		var n, since int64
		if err := open.Scan(&state, &due, &n, &since); err != nil {
			open.Close()
			return mon.StageEvidence{}, err
		}
		c := count(n)
		openTotal += c
		switch {
		case state == "pending" && due:
			add(mon.DeliveryOverdue, c, &since)
		case state == "pending":
			add(mon.DeliveryRetryScheduled, c, nil)
		case state == "sending" && due:
			add(mon.DeliveryStuckSending, c, &since)
		case state == "blocking" && due:
			add(mon.DeliveryBlockedAccount, c, &since)
		default:
			add(mon.DeliveryInFlight, c, nil)
		}
	}
	open.Close()
	if err := open.Err(); err != nil {
		return mon.StageEvidence{}, err
	}

	// Eligible events without any delivery row: the row is committed with the event, so a missing
	// one means the crossing would never be sent.
	var missing int64
	var missingSince *int64
	if err := m.db.QueryRow(ctx, missingDeliveries, windowStart).Scan(&missing, &missingSince); err != nil {
		return mon.StageEvidence{}, err
	}
	if missing > 0 {
		add(mon.DeliveryRowMissing, count(missing), missingSince)
	}

	// Recorded outcomes, each event once however many attempts it took.
	fin, err := m.db.Query(ctx, finishedDeliveries, windowStart)
	if err != nil {
		return mon.StageEvidence{}, err
	}
	for fin.Next() {
		var state, class string
		var n int64
		if err := fin.Scan(&state, &class, &n); err != nil {
			fin.Close()
			return mon.StageEvidence{}, err
		}
		c := count(n)
		e.Current += c
		var o mon.Outcome
		switch {
		case state == "sent":
			o = mon.Sent
		case state == "cancelled":
			o = mon.Cancelled
		case state == "failed" && class == "unconfirmed":
			o = mon.Unconfirmed
		case state == "failed" && class == "rejected":
			o = mon.Rejected
		case state == "failed":
			o = mon.Failed
		default:
			o = mon.Suppressed
		}
		e.Outcomes[o] += c
	}
	fin.Close()
	if err := fin.Err(); err != nil {
		return mon.StageEvidence{}, err
	}

	// Crossings that never became deliveries (cooldown, no consent, blocked) are outcomes too.
	var suppressed, crossings int64
	if err := m.db.QueryRow(ctx, suppressedEvents, windowStart).Scan(&suppressed); err != nil {
		return mon.StageEvidence{}, err
	}
	if suppressed > 0 {
		e.Outcomes[mon.Suppressed] += count(suppressed)
	}
	// Crossings by creation time, whatever became of them: the number an operator compares with
	// alerts firing, not with deliveries finishing.
	if err := m.db.QueryRow(ctx, crossingsInWindow, windowStart).Scan(&crossings); err != nil {
		return mon.StageEvidence{}, err
	}
	var sent *int64
	if err := m.db.QueryRow(ctx, lastSent).Scan(&sent); err != nil {
		return mon.StageEvidence{}, err
	}
	c := count(crossings)
	e.Crossings = &c
	e.Expected = e.Current + openTotal + count(missing)
	if sent != nil {
		v := clock.Millis(*sent)
		e.LastSuccess = &v
	}
	return e, nil
}
