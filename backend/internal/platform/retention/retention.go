// Package retention is the RunRetention job: it applies the configured retention periods through
// narrow pruning interfaces that each owner of the data implements (ADR 0014 at the Rust
// reference; the L02 behaviour is kept exactly). It orchestrates several modules, which may not
// depend on each other, so it knows only the interfaces below and the composition root wires the
// stores in.
//
// A run works in rounds of at most Batch rows per kind and stops after MaxRounds, when nothing is
// left to remove, or when its context ends, so a large backlog is cleared over several scheduled
// runs instead of one long series of transactions. Every call is idempotent: rows already removed
// are not found again, a crash between rounds loses nothing, and a repeated or overlapping run
// removes each row once (the stores select with SKIP LOCKED). Work that is not final is never
// removed, and completion guards of removed successes are kept indefinitely.
package retention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
)

const (
	// JobType is the job type of the periodic run (contracts/messages/RunRetention).
	JobType = "RunRetention"
	// ScheduleKey names the persisted schedule that fires the job.
	ScheduleKey = "retention"
	// Interval is how often the job runs.
	Interval = 10 * time.Minute

	timeout   = 300 * time.Second
	msPerDay  = 86_400_000
	batchSize = 500
	maxRounds = 20
)

// MarketPolicy is what to keep of market data.
type MarketPolicy struct {
	SnapshotDays      uint32
	HistoryDays       uint32
	BaselineFloorDays uint32
}

// MarketPruned counts the market-data rows one call removed.
type MarketPruned struct{ Snapshots, HistoryRows int64 }

// AlertsPruned counts the alert-history rows one call removed.
type AlertsPruned struct{ Events, Alerts int64 }

// Jobs removes finished jobs: published outbox rows whose job is final with their execution rows,
// and old final executions without an outbox row. It returns how many rows it removed, at most
// batch, and never removes work that is not final or a row at exactly the cutoff.
type Jobs interface {
	PruneJobs(ctx context.Context, cutoff clock.Millis, batch int) (int64, error)
}

// Market removes unwanted snapshots and history older than the policy allows, at most batch of
// each kind per call.
type Market interface {
	PruneMarket(ctx context.Context, now clock.Millis, policy MarketPolicy, batch int) (MarketPruned, error)
}

// Alerts removes finished alert history and deleted alerts nothing refers to, created before
// cutoff, at most batch of each kind per call.
type Alerts interface {
	PruneAlerts(ctx context.Context, cutoff clock.Millis, batch int) (AlertsPruned, error)
}

// Monitoring removes monitoring buckets and resolved incidents older than its own seven-day
// window, at most batch of each kind per call.
type Monitoring interface {
	PruneMonitoring(ctx context.Context, now clock.Millis, batch int) (buckets, incidents int64, err error)
}

// Settings are what to keep and how much to do per run.
type Settings struct {
	SnapshotDays, HistoryDays, JobDays, EventDays uint32
	// BaselineFloorDays is the longest baseline window; history is never pruned below it.
	BaselineFloorDays uint32
	// Batch is the rows per kind per round, MaxRounds the rounds per run.
	Batch, MaxRounds uint32
}

// SettingsFrom reads the retention periods from the configuration. The batch (500 rows per kind)
// and the round limit (20) are fixed, as in the reference.
func SettingsFrom(cfg *config.Config) Settings {
	var floor uint32
	for _, d := range cfg.Market.SupportedPeriodsDays {
		floor = max(floor, d)
	}
	db := cfg.Database
	return Settings{
		SnapshotDays: db.SnapshotRetentionDays, HistoryDays: db.HistoryRetentionDays,
		JobDays: db.JobRetentionDays, EventDays: db.EventRetentionDays,
		BaselineFloorDays: floor, Batch: batchSize, MaxRounds: maxRounds,
	}
}

// Totals are the rows removed by one run.
type Totals struct {
	Jobs, Snapshots, HistoryRows, Events, Alerts int64
	// MonitoringBuckets and MonitoringIncidents: history older than seven days.
	MonitoringBuckets, MonitoringIncidents int64
	// Rounds that removed something.
	Rounds uint32
	// More: the run stopped at MaxRounds with work possibly left.
	More bool
}

// Runner applies the retention periods once per Run.
type Runner struct {
	Jobs       Jobs
	Market     Market
	Alerts     Alerts
	Monitoring Monitoring
	Clock      clock.Clock
	Settings   Settings
}

// cutoff is now minus days, saturating instead of wrapping.
func cutoff(now clock.Millis, days uint32) clock.Millis {
	back := int64(days) * msPerDay
	if int64(now) < math.MinInt64+back {
		return math.MinInt64
	}
	return now - clock.Millis(back)
}

func transient(err error) error {
	return fault.Wrap(fault.TransientInfra, "retention: "+err.Error(), err)
}

// Run runs retention rounds until nothing is left, MaxRounds is reached or ctx ends. A run whose
// context ended returns what it did so far and no error: the next scheduled run continues.
func (r Runner) Run(ctx context.Context) (Totals, error) {
	var t Totals
	s := r.Settings
	batch := int(s.Batch)
	for range s.MaxRounds {
		if ctx.Err() != nil {
			return t, nil
		}
		now := r.Clock.Now()
		jobs, err := r.Jobs.PruneJobs(ctx, cutoff(now, s.JobDays), batch)
		if err != nil {
			return t, transient(err)
		}
		mk, err := r.Market.PruneMarket(ctx, now, MarketPolicy{SnapshotDays: s.SnapshotDays, HistoryDays: s.HistoryDays, BaselineFloorDays: s.BaselineFloorDays}, batch)
		if err != nil {
			return t, transient(err)
		}
		al, err := r.Alerts.PruneAlerts(ctx, cutoff(now, s.EventDays), batch)
		if err != nil {
			return t, transient(err)
		}
		buckets, incidents, err := r.Monitoring.PruneMonitoring(ctx, now, batch)
		if err != nil {
			return t, transient(err)
		}
		if jobs == 0 && mk == (MarketPruned{}) && al == (AlertsPruned{}) && buckets == 0 && incidents == 0 {
			return t, nil
		}
		t.Jobs += jobs
		t.Snapshots += mk.Snapshots
		t.HistoryRows += mk.HistoryRows
		t.Events += al.Events
		t.Alerts += al.Alerts
		t.MonitoringBuckets += buckets
		t.MonitoringIncidents += incidents
		t.Rounds++
	}
	t.More = true
	return t, nil
}

// strictEmpty accepts exactly one JSON object with no members.
func strictEmpty(raw []byte) bool {
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
		return false // null is not an object
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p struct{}
	if err := dec.Decode(&p); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

// Registration is the handler of RunRetention: one at a time, bounded by a timeout, the engine's
// default attempt limit.
func Registration(r Runner, log *slog.Logger) platform.Registration {
	return platform.Registration{
		Type: JobType, Queue: platform.Maintenance, Min: 1, Current: 1,
		Options: platform.Options{Timeout: timeout, Concurrency: 1},
		Handler: func(ctx context.Context, jc platform.JobContext, env job.Envelope) error {
			if !strictEmpty(env.Payload) {
				return fault.New(fault.Validation, "malformed "+JobType+" payload")
			}
			t, err := r.Run(ctx)
			if err != nil {
				return err
			}
			log.Info("retention run finished", "correlation_id", jc.CorrelationID,
				"jobs", t.Jobs, "snapshots", t.Snapshots, "history_rows", t.HistoryRows,
				"events", t.Events, "alerts", t.Alerts,
				"monitoring_buckets", t.MonitoringBuckets, "monitoring_incidents", t.MonitoringIncidents,
				"rounds", t.Rounds, "more", t.More)
			return nil
		},
	}
}

// EnsureSchedule makes sure the periodic run is scheduled. Safe to run at every start: an existing
// schedule keeps its place (a switch-over that moved its next run is honoured) and only its
// interval is brought back to the current one.
func EnsureSchedule(ctx context.Context, db jobstore.DB, now clock.Millis) error {
	spec := jobstore.ScheduleSpec{Key: ScheduleKey, Queue: platform.Maintenance, JobType: JobType, SchemaVersion: 1,
		Payload: []byte(`{}`), Interval: Interval, FirstRunAt: now}
	added, err := jobstore.InsertScheduleIfAbsent(ctx, db, spec, now)
	if err != nil {
		return err
	}
	if !added {
		return jobstore.SetScheduleInterval(ctx, db, ScheduleKey, Interval, now)
	}
	return nil
}
