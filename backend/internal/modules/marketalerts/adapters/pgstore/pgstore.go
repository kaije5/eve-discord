// Package pgstore is the PostgreSQL adapter of market alerts. It owns the market_alerts_* tables.
// Everything a crossing needs (the state write, the event, the notification row and its outbox
// job) is one transaction, and no transaction spans a network call. Lock order: the owner's
// advisory lock, then the alert row.
package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	lockOwner = pg.Static("marketalerts.alerts.lock_owner",
		`SELECT pg_advisory_xact_lock(hashtextextended('market-alerts:owner:' || $1::bigint::text, 0))`)
	insertAlert = pg.Static("marketalerts.alerts.insert",
		`INSERT INTO market_alerts_alerts (demand_key, owner_id, region_id, type_id, scope,
location_id, side, kind, direction, price_threshold, percent_threshold, window_days,
repeat, cooldown_ms, status, created_at, updated_at)
SELECT $1::text, $2::bigint, $3::bigint, $4::bigint, $5::text, $6::bigint, $7::text, $8::text, $9::text,
$10::bigint, $11::text, $12::bigint, $13::bigint, $14::bigint, 'active', $15::bigint, $16::bigint
WHERE (SELECT COUNT(*) FROM market_alerts_alerts
WHERE owner_id = $2::bigint AND status IN ('active', 'paused')) < $17::bigint
RETURNING alert_id`)
	alertByID = pg.Static("marketalerts.alerts.by_id", `SELECT alert_id, demand_key, owner_id, region_id, type_id, scope, location_id, side,
kind, direction, price_threshold, percent_threshold, window_days, repeat,
cooldown_ms, hysteresis, status, phase, version, last_observed_at,
last_evaluated_at, last_trigger_at, created_at
FROM market_alerts_alerts WHERE alert_id = $1`)
	alertsByOwner = pg.Static("marketalerts.alerts.by_owner", `SELECT alert_id, demand_key, owner_id, region_id, type_id, scope, location_id, side,
kind, direction, price_threshold, percent_threshold, window_days, repeat,
cooldown_ms, hysteresis, status, phase, version, last_observed_at,
last_evaluated_at, last_trigger_at, created_at
FROM market_alerts_alerts WHERE owner_id = $1 AND status <> 'deleted' ORDER BY alert_id`)
	alertsOnMarket = pg.Static("marketalerts.alerts.active_on_market",
		`SELECT alert_id, demand_key, owner_id, region_id, type_id, scope, location_id, side,
kind, direction, price_threshold, percent_threshold, window_days, repeat,
cooldown_ms, hysteresis, status, phase, version, last_observed_at,
last_evaluated_at, last_trigger_at, created_at
FROM market_alerts_alerts WHERE region_id = $1 AND type_id = $2 AND status = 'active' ORDER BY alert_id`)
	allActive = pg.Static("marketalerts.alerts.all_active", `SELECT alert_id, demand_key, owner_id, region_id, type_id, scope, location_id, side,
kind, direction, price_threshold, percent_threshold, window_days, repeat,
cooldown_ms, hysteresis, status, phase, version, last_observed_at,
last_evaluated_at, last_trigger_at, created_at
FROM market_alerts_alerts WHERE status = 'active' ORDER BY alert_id`)
	countActive = pg.Static("marketalerts.alerts.count_active",
		`SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = $1 AND status = 'active'`)
	countHeld = pg.Static("marketalerts.alerts.count_held",
		`SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = $1 AND status IN ('active', 'paused')`)
	lockForChange = pg.Static("marketalerts.alerts.lock_for_change",
		`SELECT status, region_id, type_id FROM market_alerts_alerts
WHERE alert_id = $1 AND owner_id = $2 AND status <> 'deleted' FOR UPDATE`)
	applyChange = pg.Static("marketalerts.alerts.apply_change",
		`UPDATE market_alerts_alerts
SET status = $1::text, version = version + 1, updated_at = $2::bigint,
phase = CASE WHEN $3::boolean THEN 'unknown' ELSE phase END,
covered_observed_at = CASE WHEN $3::boolean THEN NULL ELSE covered_observed_at END,
covered_baseline_revision = CASE WHEN $3::boolean THEN NULL ELSE covered_baseline_revision END,
covered_inputs_valid = CASE WHEN $3::boolean THEN NULL ELSE covered_inputs_valid END
WHERE alert_id = $4 RETURNING version`)
	cancelNotifications = pg.Static("marketalerts.notifications.cancel",
		`UPDATE market_alerts_notifications SET pause_enabled = 0,
state = CASE WHEN state = 'pending' THEN 'cancelled' ELSE state END
WHERE event_id IN (SELECT event_id FROM market_alerts_events WHERE alert_id = $1)`)
	writeEvaluation = pg.Static("marketalerts.alerts.write_evaluation",
		`UPDATE market_alerts_alerts
SET phase = $1::text, last_trigger_at = $2::bigint, status = $3::text, last_observed_at = $4::bigint,
last_evaluated_at = $5::bigint, version = version + 1, updated_at = $5::bigint,
covered_observed_at = $4::bigint, covered_baseline_revision = $6::bigint, covered_inputs_valid = 1
WHERE alert_id = $7 AND version = $8 AND status = 'active'`)
	recordUnusable = pg.Static("marketalerts.alerts.record_unusable",
		`UPDATE market_alerts_alerts
SET covered_observed_at = $1::bigint, covered_baseline_revision = NULL, covered_inputs_valid = 0
WHERE alert_id = $2 AND status = 'active'
AND (covered_observed_at IS NULL OR covered_observed_at <= $1::bigint)`)
	insertEvent = pg.Static("marketalerts.events.insert",
		`INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price,
baseline, deviation, observed_at, delivery, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (event_key) DO NOTHING RETURNING event_id`)
	queueNotification = pg.Static("marketalerts.notifications.queue",
		`INSERT INTO market_alerts_notifications (event_id, state, updated_at) VALUES ($1, 'pending', $2)`)

	loadNotification = pg.Static("marketalerts.notifications.load",
		`SELECT e.alert_id, e.owner_id, e.price, e.baseline, e.deviation, e.observed_at, e.created_at,
n.state, n.last_error, n.updated_at
FROM market_alerts_notifications n JOIN market_alerts_events e USING (event_id)
WHERE n.event_id = $1 AND e.delivery = 'pending' AND e.outcome = 'triggered'
AND (n.state = 'blocking' OR (n.state = 'pending' AND n.attempts + 1 = $2::bigint AND COALESCE(n.next_attempt_at, 0) <= $3::bigint))`)
	settleUnconfirmed = pg.Static("marketalerts.notifications.settle_unconfirmed",
		`UPDATE market_alerts_notifications SET state = 'failed', last_error = 'unconfirmed'
WHERE event_id = $1 AND state = 'sending' AND updated_at <= $2::bigint`)
	claimNotification = pg.Static("marketalerts.notifications.claim",
		`UPDATE market_alerts_notifications SET state = $1::text, attempts = attempts + $2::bigint,
updated_at = $3::bigint, next_attempt_at = NULL WHERE event_id = $4 AND state = 'pending' AND attempts + 1 = $5::bigint`)
	finishNotification = pg.Static("marketalerts.notifications.finish",
		`UPDATE market_alerts_notifications
SET state = CASE WHEN $1::text = 'pending' AND pause_enabled = 0 THEN 'cancelled' ELSE $1::text END,
last_error = $2::text, updated_at = $3::bigint, next_attempt_at = $4::bigint
WHERE event_id = $5 AND attempts = $6::bigint AND state = 'sending' RETURNING state`)
	notificationExists = pg.Static("marketalerts.notifications.exists",
		`SELECT EXISTS (SELECT 1 FROM market_alerts_notifications WHERE event_id = $1)`)
	finishBlock = pg.Static("marketalerts.notifications.finish_block",
		`UPDATE market_alerts_notifications SET state = 'failed' WHERE event_id = $1 AND state = 'blocking'`)

	markOwnerDeleted = pg.Static("marketalerts.erase.mark_deleted",
		`UPDATE market_alerts_alerts SET status = 'deleted', version = version + 1, updated_at = $1::bigint
WHERE owner_id = $2 AND status <> 'deleted'`)
	ownerDemandKeys = pg.Static("marketalerts.erase.demand_keys",
		`SELECT demand_key FROM market_alerts_alerts WHERE owner_id = $1 ORDER BY alert_id`)
	lockOwnerAlerts = pg.Static("marketalerts.erase.lock_alerts",
		`SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1 ORDER BY alert_id FOR UPDATE`)
	deleteOwnerNotifications = pg.Static("marketalerts.erase.delete_notifications",
		`DELETE FROM market_alerts_notifications WHERE event_id IN
(SELECT event_id FROM market_alerts_events WHERE alert_id IN
(SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1))`)
	deleteOwnerEvents = pg.Static("marketalerts.erase.delete_events",
		`DELETE FROM market_alerts_events WHERE alert_id IN
(SELECT alert_id FROM market_alerts_alerts WHERE owner_id = $1)`)
	deleteOwnerAlerts = pg.Static("marketalerts.erase.delete_alerts", `DELETE FROM market_alerts_alerts WHERE owner_id = $1`)
)

// IDs makes job identifiers.
type IDs interface{ New() string }

// Store implements the market-alerts storage ports over PostgreSQL.
type Store struct {
	db  *pg.Pool
	ids IDs
}

// New returns a store.
func New(db *pg.Pool, ids IDs) *Store { return &Store{db: db, ids: ids} }

var (
	_ application.AlertStore        = (*Store)(nil)
	_ application.NotificationStore = (*Store)(nil)
	_ application.EraseStore        = (*Store)(nil)
)

// infra classifies a database failure for the job system: nothing about it says retrying is
// pointless, so it is transient. A classified fault and a cancelled context stay what they are.
func infra(op string, err error) error {
	if err == nil {
		return nil
	}
	var f *fault.Error
	if errors.As(err, &f) || fault.IsCancellation(err) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "market alerts store: "+op+" failed", err)
}

func corrupt(what string) error {
	return fault.New(fault.PermanentInfra, "market alerts store: a stored alert has an invalid "+what)
}

func ownerDB(u id.DiscordUser) (int64, error) {
	v, err := u.ToDB()
	if err != nil {
		return 0, fault.New(fault.Validation, "Discord user id out of range")
	}
	return v, nil
}

// ---- reading alerts

type alertRow struct {
	id, owner, region, typ                   int64
	demandKey, scope, side, kind, direction  string
	location, price, window                  *int64
	percent                                  *string
	repeat, cooldown                         int64
	hysteresis, status, phase                string
	version                                  int64
	lastObserved, lastEvaluated, lastTrigger *int64
	created                                  int64
}

func (r *alertRow) scan(row pg.Row) error {
	return row.Scan(&r.id, &r.demandKey, &r.owner, &r.region, &r.typ, &r.scope, &r.location, &r.side, &r.kind, &r.direction,
		&r.price, &r.percent, &r.window, &r.repeat, &r.cooldown, &r.hysteresis, &r.status, &r.phase, &r.version,
		&r.lastObserved, &r.lastEvaluated, &r.lastTrigger, &r.created)
}

func millisOf(v *int64) *clock.Millis {
	if v == nil {
		return nil
	}
	m := clock.Millis(*v)
	return &m
}

func (r *alertRow) alert() (application.Alert, error) {
	dir := domain.Above
	switch r.direction {
	case "above":
	case "below":
		dir = domain.Below
	default:
		return application.Alert{}, corrupt("direction")
	}
	var th domain.Threshold
	var err error
	switch {
	case r.kind == "price" && r.price != nil:
		p, perr := money.NewPrice(*r.price)
		if perr != nil {
			return application.Alert{}, corrupt("price threshold")
		}
		th, err = domain.AbsoluteThreshold(p, dir)
	case r.kind == "average" && r.percent != nil && r.window != nil && *r.window > 0 && *r.window <= domain.MaxWindowDays:
		pc, perr := domain.ParsePercent(*r.percent)
		if perr != nil {
			return application.Alert{}, corrupt("percentage")
		}
		th, err = domain.PercentageThreshold(pc, dir, uint32(*r.window))
	default:
		return application.Alert{}, corrupt("kind")
	}
	if err != nil {
		return application.Alert{}, corrupt("threshold")
	}
	var scope market.Scope
	switch {
	case r.scope == "region" && r.location == nil:
		scope = market.Region()
	case r.scope == "npc-stations" && r.location == nil:
		scope = market.NPCStations()
	case r.scope == "location" && r.location != nil && *r.location >= 0:
		scope = market.Location(uint64(*r.location))
	default:
		return application.Alert{}, corrupt("scope")
	}
	var side market.Side
	switch r.side {
	case "sell":
		side = market.Sell
	case "buy":
		side = market.Buy
	default:
		return application.Alert{}, corrupt("side")
	}
	status, ok := application.ParseStatus(r.status)
	if !ok {
		return application.Alert{}, corrupt("status")
	}
	phase, ok := domain.ParsePhase(r.phase)
	if !ok {
		return application.Alert{}, corrupt("phase")
	}
	hyst, err := domain.ParseDecimal(r.hysteresis)
	if err != nil {
		return application.Alert{}, corrupt("hysteresis")
	}
	owner, err := id.DiscordUserFromDB(r.owner)
	if err != nil || r.region < 0 || r.region > 1<<32-1 || r.typ < 0 || r.typ > 1<<32-1 || r.cooldown < 0 {
		return application.Alert{}, corrupt("owner or market")
	}
	return application.Alert{
		ID: application.AlertID(r.id), Owner: owner, DemandKey: r.demandKey,
		Spec:       application.Spec{Market: market.Market{Region: id.Region(r.region), Type: id.Type(r.typ)}, Scope: scope, Side: side, Threshold: th, Repeat: r.repeat != 0},
		CooldownMs: uint64(r.cooldown), Hysteresis: hyst, Status: status,
		State:   domain.State{Phase: phase, LastTrigger: millisOf(r.lastTrigger), Completed: status == application.Completed},
		Version: r.version, LastObservedAt: millisOf(r.lastObserved), LastEvaluatedAt: millisOf(r.lastEvaluated), CreatedAt: clock.Millis(r.created),
	}, nil
}

func scanAlerts(rows pg.Rows) ([]application.Alert, error) {
	defer rows.Close()
	var out []application.Alert
	for rows.Next() {
		var r alertRow
		if err := r.scan(rows); err != nil {
			return nil, err
		}
		a, err := r.alert()
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Get implements application.AlertStore.
func (s *Store) Get(ctx context.Context, alertID application.AlertID) (*application.Alert, error) {
	var r alertRow
	switch err := r.scan(s.db.QueryRow(ctx, alertByID, int64(alertID))); {
	case errors.Is(err, pg.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, infra("get", err)
	}
	a, err := r.alert()
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) many(ctx context.Context, op string, st pg.Stmt, args ...any) ([]application.Alert, error) {
	rows, err := s.db.Query(ctx, st, args...)
	if err != nil {
		return nil, infra(op, err)
	}
	out, err := scanAlerts(rows)
	return out, infra(op, err)
}

// ByOwner implements application.AlertStore.
func (s *Store) ByOwner(ctx context.Context, owner id.DiscordUser) ([]application.Alert, error) {
	o, err := ownerDB(owner)
	if err != nil {
		return nil, err
	}
	return s.many(ctx, "list", alertsByOwner, o)
}

// ActiveOnMarket implements application.AlertStore.
func (s *Store) ActiveOnMarket(ctx context.Context, m market.Market) ([]application.Alert, error) {
	return s.many(ctx, "list market", alertsOnMarket, int64(m.Region), int64(m.Type))
}

// AllActive implements application.AlertStore.
func (s *Store) AllActive(ctx context.Context) ([]application.Alert, error) {
	return s.many(ctx, "list active", allActive)
}

func (s *Store) count(ctx context.Context, st pg.Stmt, owner id.DiscordUser) (uint32, error) {
	o, err := ownerDB(owner)
	if err != nil {
		return 0, err
	}
	var n int64
	if err := s.db.QueryRow(ctx, st, o).Scan(&n); err != nil {
		return 0, infra("count", err)
	}
	return uint32(max(0, min(n, 1<<32-1))), nil
}

// CountActive implements application.AlertStore.
func (s *Store) CountActive(ctx context.Context, owner id.DiscordUser) (uint32, error) {
	return s.count(ctx, countActive, owner)
}

// CountHeld implements application.AlertStore.
func (s *Store) CountHeld(ctx context.Context, owner id.DiscordUser) (uint32, error) {
	return s.count(ctx, countHeld, owner)
}

// ---- writing alerts

func enqueueEvaluation(ctx context.Context, tx *pg.Tx, env job.Envelope, now clock.Millis) error {
	_, err := jobstore.Enqueue(ctx, tx, application.EvaluateJobType, jobs.AlertsEvaluate, env, now, now)
	return err
}

// Create implements application.AlertStore. The limit check and the insert are one statement, and
// an advisory lock keyed by the owner serialises the creates of one owner: the count runs over rows
// that may not exist yet, so there is no row to lock, and a later statement sees every create
// committed before it.
func (s *Store) Create(ctx context.Context, n application.NewAlert) (application.AlertID, bool, error) {
	owner, err := ownerDB(n.Owner)
	if err != nil {
		return 0, false, err
	}
	var location *int64
	if l, ok := n.Spec.Scope.LocationID(); ok {
		if l > 1<<63-1 {
			return 0, false, fault.New(fault.Validation, "Unknown location.")
		}
		v := int64(l)
		location = &v
	}
	var kind string
	var price, window *int64
	var percent *string
	if n.Spec.Threshold.IsAbsolute() {
		kind = "price"
		v := n.Spec.Threshold.Amount().Hundredths()
		price = &v
	} else {
		kind = "average"
		days, _ := n.Spec.Threshold.WindowDays()
		w, p := int64(days), n.Spec.Threshold.Percent().String()
		window, percent = &w, &p
	}
	side := "sell"
	if n.Spec.Side == market.Buy {
		side = "buy"
	}
	var created application.AlertID
	var ok bool
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		created, ok = 0, false
		if _, err := tx.Exec(ctx, lockOwner, owner); err != nil {
			return err
		}
		var aid int64
		switch err := tx.QueryRow(ctx, insertAlert, n.DemandKey, owner, int64(n.Spec.Market.Region), int64(n.Spec.Market.Type), n.Spec.Scope.Kind(),
			location, side, kind, n.Spec.Threshold.Direction().String(), price, percent, window, boolInt(n.Spec.Repeat),
			int64(min(n.CooldownMs, 1<<63-1)), int64(n.Now), int64(n.Now), int64(n.Max)).Scan(&aid); {
		case errors.Is(err, pg.ErrNoRows):
			return nil // at the limit
		case err != nil:
			return err
		}
		if err := enqueueEvaluation(ctx, tx, n.Kick(application.AlertID(aid)), n.Now); err != nil {
			return err
		}
		created, ok = application.AlertID(aid), true
		return nil
	})
	return created, ok, infra("create", err)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// Change implements application.AlertStore.
func (s *Store) Change(ctx context.Context, c application.Change) (application.ChangeResult, error) {
	owner, err := ownerDB(c.Owner)
	if err != nil {
		return application.ChangeResult{}, err
	}
	var res application.ChangeResult
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		res = application.ChangeResult{}
		// First lock of the transaction: an evaluation of this alert writes the same row, so it
		// waits here and then finds the new status (or loses its version check).
		var status string
		var region, typ int64
		switch err := tx.QueryRow(ctx, lockForChange, int64(c.ID), owner).Scan(&status, &region, &typ); {
		case errors.Is(err, pg.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		before, ok := application.ParseStatus(status)
		if !ok || region < 0 || region > 1<<32-1 || typ < 0 || typ > 1<<32-1 {
			return corrupt("status")
		}
		res = application.ChangeResult{Found: true, Before: before}
		if c.PauseEvent != 0 {
			// The row is locked, so an evaluation that is writing a newer crossing has committed
			// or not started: this read cannot miss it, and the pause and the check are one decision.
			var allowed bool
			if err := tx.QueryRow(ctx, pauseAllowed, c.PauseEvent, int64(c.ID)).Scan(&allowed); err != nil {
				return err
			}
			if !allowed {
				res.Superseded = true
				return nil
			}
		}
		for _, f := range c.From {
			if f == before {
				res.Applied = true
			}
		}
		if !res.Applied {
			return nil
		}
		// Activation is a new obligation: the phase and earlier coverage proof do not carry over, so
		// a condition that became true while paused triggers once (the cooldown still applies).
		var version int64
		if err := tx.QueryRow(ctx, applyChange, c.To.String(), int64(c.Now), c.To == application.Active, int64(c.ID)).Scan(&version); err != nil {
			return err
		}
		if c.To == application.Paused || c.To == application.Deleted {
			if _, err := tx.Exec(ctx, cancelNotifications, int64(c.ID)); err != nil {
				return err
			}
		}
		if c.To == application.Active && c.Kick != nil {
			m := market.Market{Region: id.Region(region), Type: id.Type(typ)}
			return enqueueEvaluation(ctx, tx, c.Kick(m, version), c.Now)
		}
		return nil
	})
	return res, infra("change", err)
}

// RecordUnusable implements application.AlertStore.
func (s *Store) RecordUnusable(ctx context.Context, alertID application.AlertID, observedAt clock.Millis) error {
	_, err := s.db.Exec(ctx, recordUnusable, int64(observedAt), int64(alertID))
	return infra("record unusable", err)
}

func eventKey(alertID application.AlertID, version int64) string {
	return fmt.Sprintf("alert:%d:v%d", alertID, version)
}

// WriteEvaluation implements application.AlertStore.
func (s *Store) WriteEvaluation(ctx context.Context, w application.EvaluationWrite) (application.WriteResult, error) {
	var res application.WriteResult
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		res = application.WriteResult{}
		status := application.Active
		if w.State.Completed {
			status = application.Completed
		}
		var lastTrigger, revision *int64
		if w.State.LastTrigger != nil {
			v := int64(*w.State.LastTrigger)
			lastTrigger = &v
		}
		if w.BaselineRevision != nil {
			v := int64(*w.BaselineRevision)
			revision = &v
		}
		n, err := tx.Exec(ctx, writeEvaluation, w.State.Phase.String(), lastTrigger, status.String(), int64(w.ObservedAt), int64(w.Now),
			revision, int64(w.ID), w.ExpectedVersion)
		if err != nil {
			return err
		}
		if n != 1 {
			return nil // another writer got there first; nothing of this evaluation is kept
		}
		res.Written = true
		if w.Crossing == nil {
			return nil
		}
		c := w.Crossing
		owner, err := ownerDB(c.Owner)
		if err != nil {
			return err
		}
		outcome := "cooldown"
		if c.Triggered {
			outcome = "triggered"
		}
		var deviation *string
		if c.Deviation != "" {
			deviation = &c.Deviation
		}
		// The version this write produced is unique per alert, and so is the key.
		var eventID int64
		switch err := tx.QueryRow(ctx, insertEvent, eventKey(w.ID, w.ExpectedVersion+1), int64(c.Alert), owner, outcome, c.Price.Hundredths(),
			priceOrNil(c.Baseline), deviation, int64(c.ObservedAt), string(c.Delivery), int64(c.CreatedAt)).Scan(&eventID); {
		case errors.Is(err, pg.ErrNoRows):
			return nil // a repeated crossing
		case err != nil:
			return err
		}
		res.Recorded = true
		if c.Delivery != application.DeliveryPending {
			return nil
		}
		if _, err := tx.Exec(ctx, queueNotification, eventID, int64(w.Now)); err != nil {
			return err
		}
		return s.enqueueSend(ctx, tx, eventID, 1, w.Correlation, w.Now, w.Now)
	})
	return res, infra("write evaluation", err)
}

func priceOrNil(p *money.Price) *int64 {
	if p == nil {
		return nil
	}
	v := p.Hundredths()
	return &v
}

// enqueueSend queues one SendNotification attempt. The key makes a repeated queueing of the same
// attempt write nothing.
func (s *Store) enqueueSend(ctx context.Context, tx *pg.Tx, eventID int64, attempt uint32, correlation string, now, due clock.Millis) error {
	payload, _ := json.Marshal(application.SendJob{EventID: eventID, Attempt: attempt}) // plain struct: cannot fail
	env := job.Envelope{JobID: s.ids.New(), JobType: application.SendJobType, SchemaVersion: 1, CreatedAt: int64(now), ScheduledFor: int64(due),
		CorrelationID: correlation, IdempotencyKey: fmt.Sprintf("market-dm:%d:%d", eventID, attempt), Payload: payload}
	_, err := jobstore.Enqueue(ctx, tx, application.SendJobType, jobs.Notifications, env, now, due)
	return err
}

// ---- notifications

// Load implements application.NotificationStore.
func (s *Store) Load(ctx context.Context, eventID int64, attempt uint32, now, staleBefore clock.Millis) (*application.PendingNotification, error) {
	var alertID, owner, price, observed, created, updated int64
	var baseline *int64
	var deviation, lastErr *string
	var state string
	switch err := s.db.QueryRow(ctx, loadNotification, eventID, int64(attempt), int64(now)).Scan(&alertID, &owner, &price, &baseline, &deviation,
		&observed, &created, &state, &lastErr, &updated); {
	case errors.Is(err, pg.ErrNoRows):
		// A process can die between the send and the save of its result. Never guess that Discord
		// refused or accepted the message, and never send an unconfirmed message again.
		_, err := s.db.Exec(ctx, settleUnconfirmed, eventID, int64(staleBefore))
		return nil, infra("settle", err)
	case err != nil:
		return nil, infra("load notification", err)
	}
	a, err := s.Get(ctx, application.AlertID(alertID))
	if err != nil || a == nil {
		return nil, err // nil: the owner's data was erased after the row was read (ADR 0025)
	}
	p, perr := money.NewPrice(price)
	ownerID, oerr := id.DiscordUserFromDB(owner)
	if perr != nil || oerr != nil || ownerID != a.Owner {
		return nil, corrupt("crossing")
	}
	c := application.Crossing{Alert: a.ID, Owner: ownerID, Triggered: true, Price: p, ObservedAt: clock.Millis(observed), Delivery: application.DeliveryPending, CreatedAt: clock.Millis(created)}
	if baseline != nil {
		b, err := money.NewPrice(*baseline)
		if err != nil {
			return nil, corrupt("baseline")
		}
		c.Baseline = &b
	}
	if deviation != nil {
		c.Deviation = *deviation
	}
	out := &application.PendingNotification{Crossing: c, Alert: *a, State: state, UpdatedAt: clock.Millis(updated)}
	if lastErr != nil {
		out.LastError = *lastErr
	}
	return out, nil
}

// Claim implements application.NotificationStore.
func (s *Store) Claim(ctx context.Context, eventID int64, attempt uint32, now clock.Millis, state string) (bool, error) {
	n, err := s.db.Exec(ctx, claimNotification, state, boolInt(state == "sending"), int64(now), eventID, int64(attempt))
	return n == 1, infra("claim", err)
}

// Finish implements application.NotificationStore.
func (s *Store) Finish(ctx context.Context, f application.Finish) (string, bool, error) {
	var outcome string
	found := false
	err := s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		outcome, found = "", false
		var code *string
		if f.Code != "" {
			code = &f.Code
		}
		var due *int64
		if f.Due != nil {
			v := int64(*f.Due)
			due = &v
		}
		switch err := tx.QueryRow(ctx, finishNotification, f.State, code, int64(f.StartedAt), due, f.EventID, int64(f.Attempt)).Scan(&outcome); {
		case errors.Is(err, pg.ErrNoRows):
			// The owner's data was erased while the message was in flight (ADR 0025): there is
			// nothing left to record. Any other mismatch stays an error, so a result is never lost.
			var exists bool
			if err := tx.QueryRow(ctx, notificationExists, f.EventID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return fault.New(fault.TransientInfra, "notification result not saved")
			}
			return nil
		case err != nil:
			return err
		}
		found = true
		if outcome == "pending" && f.Due != nil {
			return s.enqueueSend(ctx, tx, f.EventID, f.Attempt+1, f.Correlation, f.Now, *f.Due)
		}
		return nil
	})
	return outcome, found, infra("finish", err)
}

// FinishBlock implements application.NotificationStore.
func (s *Store) FinishBlock(ctx context.Context, eventID int64) error {
	_, err := s.db.Exec(ctx, finishBlock, eventID)
	return infra("finish block", err)
}

// ---- erasure

// MarkOwnerDeleted implements application.EraseStore.
func (s *Store) MarkOwnerDeleted(ctx context.Context, owner id.DiscordUser, now clock.Millis) ([]string, error) {
	o, err := ownerDB(owner)
	if err != nil {
		return nil, err
	}
	var keys []string
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		keys = nil
		if _, err := tx.Exec(ctx, markOwnerDeleted, int64(now), o); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, ownerDemandKeys, o)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				return err
			}
			keys = append(keys, k)
		}
		return rows.Err()
	})
	return keys, infra("mark deleted", err)
}

// DeleteOwner implements application.EraseStore. Crossings are reached through the owner's alert
// ids, because owner_id on crossings has no index.
func (s *Store) DeleteOwner(ctx context.Context, owner id.DiscordUser) (uint64, error) {
	o, err := ownerDB(owner)
	if err != nil {
		return 0, err
	}
	var removed uint64
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		// Lock the owner's alerts, in id order, before any dependent row is deleted.
		rows, err := tx.Query(ctx, lockOwnerAlerts, o)
		if err != nil {
			return err
		}
		for rows.Next() {
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, st := range []pg.Stmt{deleteOwnerNotifications, deleteOwnerEvents, deleteOwnerAlerts} {
			n, err := tx.Exec(ctx, st, o)
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		return nil
	})
	return removed, infra("delete owner", err)
}

// ---- reads for the Discord commands and the buttons under a notification

var (
	lastTrigger = pg.Static("marketalerts.events.last_trigger",
		`SELECT e.created_at, COALESCE(n.state, e.delivery) FROM market_alerts_events e
LEFT JOIN market_alerts_notifications n USING (event_id)
WHERE e.alert_id = $1 AND e.outcome = 'triggered' ORDER BY e.event_id DESC LIMIT 1`)
	sentAlert = pg.Static("marketalerts.notifications.sent_alert",
		`SELECT e.alert_id FROM market_alerts_events e
JOIN market_alerts_notifications n USING (event_id) JOIN market_alerts_alerts a USING (alert_id)
WHERE e.event_id = $1 AND e.owner_id = $2 AND a.owner_id = e.owner_id AND a.status <> 'deleted' AND n.state = 'sent'`)
	pauseAllowed = pg.Static("marketalerts.notifications.pause_allowed",
		`SELECT EXISTS (SELECT 1 FROM market_alerts_notifications n JOIN market_alerts_events e USING (event_id)
WHERE n.event_id = $1 AND e.alert_id = $2 AND n.state = 'sent' AND n.pause_enabled = 1
AND n.event_id = (SELECT MAX(event_id) FROM market_alerts_events WHERE alert_id = $2 AND outcome = 'triggered'))`)
)

// LastTrigger implements application.ActionStore.
func (s *Store) LastTrigger(ctx context.Context, alertID application.AlertID) (*application.Trigger, error) {
	var at int64
	var state string
	switch err := s.db.QueryRow(ctx, lastTrigger, int64(alertID)).Scan(&at, &state); {
	case errors.Is(err, pg.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, infra("last trigger", err)
	}
	return &application.Trigger{At: clock.Millis(at), Delivery: state}, nil
}

// SentAlert implements application.ActionStore.
func (s *Store) SentAlert(ctx context.Context, owner id.DiscordUser, event int64) (application.AlertID, bool, error) {
	o, err := ownerDB(owner)
	if err != nil {
		return 0, false, nil // an owner id the database cannot hold has no alerts
	}
	var alertID int64
	switch err := s.db.QueryRow(ctx, sentAlert, event, o).Scan(&alertID); {
	case errors.Is(err, pg.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, infra("sent alert", err)
	}
	return application.AlertID(alertID), true, nil
}
