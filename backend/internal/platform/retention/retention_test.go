package retention_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/retention"
)

const day = 86_400_000

var settings = retention.Settings{SnapshotDays: 30, HistoryDays: 365, JobDays: 14, EventDays: 90, BaselineFloorDays: 90, Batch: 2, MaxRounds: 20}

// backlog is a fake store of rows to remove: each call removes at most batch and counts the call.
type backlog struct {
	left  int64
	calls int
	err   error
	args  []int64 // cutoffs or now values the runner passed
	batch []int
}

func (b *backlog) take(batch int) int64 {
	b.calls++
	b.batch = append(b.batch, batch)
	n := min(b.left, int64(batch))
	b.left -= n
	return n
}

type jobsFake struct{ backlog }

func (j *jobsFake) PruneJobs(_ context.Context, cutoff clock.Millis, batch int) (int64, error) {
	j.args = append(j.args, int64(cutoff))
	return j.take(batch), j.err
}

type marketFake struct {
	snapshots, history backlog
	policy             retention.MarketPolicy
	now                clock.Millis
	err                error
}

func (m *marketFake) PruneMarket(_ context.Context, now clock.Millis, p retention.MarketPolicy, batch int) (retention.MarketPruned, error) {
	m.now, m.policy = now, p
	return retention.MarketPruned{Snapshots: m.snapshots.take(batch), HistoryRows: m.history.take(batch)}, m.err
}

type alertsFake struct {
	events, alerts backlog
	cutoff         clock.Millis
	err            error
}

func (a *alertsFake) PruneAlerts(_ context.Context, cutoff clock.Millis, batch int) (retention.AlertsPruned, error) {
	a.cutoff = cutoff
	return retention.AlertsPruned{Events: a.events.take(batch), Alerts: a.alerts.take(batch)}, a.err
}

type monitoringFake struct {
	buckets, incidents backlog
	now                clock.Millis
	err                error
}

func (m *monitoringFake) PruneMonitoring(_ context.Context, now clock.Millis, batch int) (int64, int64, error) {
	m.now = now
	return m.buckets.take(batch), m.incidents.take(batch), m.err
}

type rig struct {
	jobs *jobsFake
	mkt  *marketFake
	al   *alertsFake
	mon  *monitoringFake
	run  retention.Runner
}

func newRig(s retention.Settings, now clock.Millis) *rig {
	r := &rig{jobs: &jobsFake{}, mkt: &marketFake{}, al: &alertsFake{}, mon: &monitoringFake{}}
	r.run = retention.Runner{Jobs: r.jobs, Market: r.mkt, Alerts: r.al, Monitoring: r.mon, Clock: clock.NewManual(now), Settings: s}
	return r
}

func TestARunAppliesEveryPolicyInBoundedRoundsAndASecondRunIsANoOp(t *testing.T) {
	r := newRig(settings, 500*day)
	r.jobs.left, r.mkt.snapshots.left, r.mkt.history.left, r.al.events.left, r.al.alerts.left = 5, 1, 2, 2, 1
	r.mon.buckets.left, r.mon.incidents.left = 3, 1
	totals, err := r.run.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := retention.Totals{Jobs: 5, Snapshots: 1, HistoryRows: 2, Events: 2, Alerts: 1, MonitoringBuckets: 3, MonitoringIncidents: 1, Rounds: 3}
	if totals != want {
		t.Fatalf("totals %+v, want %+v", totals, want)
	}
	for _, b := range r.jobs.batch {
		if b != 2 {
			t.Fatalf("batch %d is not the setting", b)
		}
	}
	again, err := r.run.Run(context.Background())
	if err != nil || again != (retention.Totals{}) {
		t.Fatalf("a second run: %+v, %v", again, err)
	}
}

func TestRunsPassTheExactCutoffsOfEachKind(t *testing.T) {
	now := clock.Millis(500 * day)
	r := newRig(settings, now)
	r.jobs.left = 1
	if _, err := r.run.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := r.jobs.args[0], int64(now)-14*day; got != want {
		t.Fatalf("job cutoff %d, want now - 14 days = %d", got, want)
	}
	if got, want := int64(r.al.cutoff), int64(now)-90*day; got != want {
		t.Fatalf("event cutoff %d, want now - 90 days = %d", got, want)
	}
	if r.mkt.now != now || r.mon.now != now {
		t.Fatal("market data and monitoring take the instant, not a cutoff")
	}
	if r.mkt.policy != (retention.MarketPolicy{SnapshotDays: 30, HistoryDays: 365, BaselineFloorDays: 90}) {
		t.Fatalf("policy %+v", r.mkt.policy)
	}
}

func TestARunIsBoundedByMaxRoundsAndReportsThatMoreRemains(t *testing.T) {
	s := settings
	s.MaxRounds = 1
	r := newRig(s, 500*day)
	r.jobs.left = 9
	totals, err := r.run.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if totals.Rounds != 1 || !totals.More || totals.Jobs != 2 {
		t.Fatalf("%+v: one round of two rows, more left", totals)
	}
	if r.jobs.left != 7 {
		t.Fatalf("left %d", r.jobs.left)
	}
}

func TestACancelledRunStopsBeforeTouchingAnything(t *testing.T) {
	r := newRig(settings, 500*day)
	r.jobs.left = 9
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	totals, err := r.run.Run(ctx)
	if err != nil || totals != (retention.Totals{}) {
		t.Fatalf("%+v, %v", totals, err)
	}
	if r.jobs.calls != 0 || r.mkt.snapshots.calls != 0 || r.al.events.calls != 0 || r.mon.buckets.calls != 0 {
		t.Fatal("a cancelled run reached a store")
	}
}

func TestARunThatEndsExactlyAtMaxRoundsWithNothingLeftStillSaysMore(t *testing.T) {
	// Rust behaviour: the empty round that would prove the end is not run, so the flag is true.
	s := settings
	s.MaxRounds = 1
	r := newRig(s, 500*day)
	r.jobs.left = 2
	totals, _ := r.run.Run(context.Background())
	if !totals.More {
		t.Fatalf("%+v", totals)
	}
}

func TestEachStoreFailureStopsTheRunAsATransientInfrastructureError(t *testing.T) {
	boom := errors.New("connection reset")
	for name, fail := range map[string]func(*rig){
		"jobs":       func(r *rig) { r.jobs.err = boom },
		"market":     func(r *rig) { r.mkt.err = boom },
		"alerts":     func(r *rig) { r.al.err = boom },
		"monitoring": func(r *rig) { r.mon.err = boom },
	} {
		r := newRig(settings, 500*day)
		fail(r)
		_, err := r.run.Run(context.Background())
		if err == nil || fault.CategoryOf(err) != fault.TransientInfra || !errors.Is(err, boom) {
			t.Fatalf("%s: %v (category %v)", name, err, fault.CategoryOf(err))
		}
	}
}

func TestCutoffsSaturateInsteadOfWrapping(t *testing.T) {
	s := settings
	s.JobDays, s.EventDays = math.MaxUint32, math.MaxUint32
	r := newRig(s, 5)
	r.jobs.left = 1
	if _, err := r.run.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.jobs.args[0] >= 5 {
		t.Fatalf("a huge setting moved the cutoff forward: %d", r.jobs.args[0])
	}
	if r.al.cutoff >= 5 {
		t.Fatalf("event cutoff %d", r.al.cutoff)
	}
}

func TestSettingsComeFromTheConfigurationWithTheLongestBaselineAsFloor(t *testing.T) {
	var cfg config.Config
	cfg.Database.SnapshotRetentionDays, cfg.Database.HistoryRetentionDays = 30, 365
	cfg.Database.JobRetentionDays, cfg.Database.EventRetentionDays = 14, 90
	cfg.Market.SupportedPeriodsDays = []uint32{7, 90, 30}
	got := retention.SettingsFrom(&cfg)
	want := retention.Settings{SnapshotDays: 30, HistoryDays: 365, JobDays: 14, EventDays: 90, BaselineFloorDays: 90, Batch: 500, MaxRounds: 20}
	if got != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
	cfg.Market.SupportedPeriodsDays = nil
	if retention.SettingsFrom(&cfg).BaselineFloorDays != 0 {
		t.Fatal("no periods means no floor")
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func call(reg platform.Registration, ctx context.Context, payload string) error {
	return reg.Handler(ctx, platform.JobContext{CorrelationID: "corr-1"}, job.Envelope{JobType: reg.Type, Payload: json.RawMessage(payload)})
}

func TestTheJobIsRegisteredOnTheMaintenanceQueueOneAtATimeWithATimeout(t *testing.T) {
	reg := retention.Registration(newRig(settings, 0).run, quiet())
	if reg.Type != "RunRetention" || reg.Queue != platform.Maintenance || reg.Min != 1 || reg.Current != 1 {
		t.Fatalf("%+v", reg)
	}
	if reg.Options.Concurrency != 1 || reg.Options.Timeout != 300*time.Second || reg.Options.MaxAttempts != 0 {
		t.Fatalf("options %+v", reg.Options)
	}
}

func TestTheHandlerRunsRetentionAndRefusesAMalformedPayload(t *testing.T) {
	r := newRig(settings, 500*day)
	r.jobs.left = 3
	reg := retention.Registration(r.run, quiet())
	if err := call(reg, context.Background(), `{}`); err != nil {
		t.Fatal(err)
	}
	if r.jobs.left != 0 {
		t.Fatalf("left %d", r.jobs.left)
	}
	for _, bad := range []string{``, `null`, `[]`, `{"x":1}`, `{} {}`, `1`} {
		if err := call(reg, context.Background(), bad); fault.CategoryOf(err) != fault.Validation {
			t.Fatalf("payload %q: %v", bad, err)
		}
	}
}

func TestTheHandlerReturnsAStoreFailureForTheEngineToRetry(t *testing.T) {
	r := newRig(settings, 500*day)
	r.jobs.err = errors.New("down")
	if err := call(retention.Registration(r.run, quiet()), context.Background(), `{}`); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
}

func TestTheScheduleKeyIntervalAndPayloadMatchTheReference(t *testing.T) {
	if retention.ScheduleKey != "retention" || retention.Interval != 10*time.Minute || retention.JobType != "RunRetention" {
		t.Fatal("the reference schedule is key retention, every 600 s, job RunRetention")
	}
}
