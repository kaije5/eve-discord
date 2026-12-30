package monitoring_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	k "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

// reading is what a live stage reports: current, outstanding for a reason, the age of the backlog.
type reading struct {
	current, out uint64
	reason       k.Reason
	age          time.Duration
}

// live is a stage provider answering from state a test changes, so the "system" can be made to
// stall, recover or fail between samples.
type live struct {
	stage k.Stage
	mu    sync.Mutex
	r     *reading
	err   error
	hang  bool
	calls int
}

func (l *live) Stage() k.Stage { return l.stage }

func (l *live) set(r *reading, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.r, l.err = r, err
}

func (l *live) Collect(ctx context.Context, cutoff clock.Millis) (k.StageEvidence, error) {
	l.mu.Lock()
	r, err, hang := l.r, l.err, l.hang
	l.calls++
	l.mu.Unlock()
	if hang {
		<-ctx.Done()
		return k.StageEvidence{}, ctx.Err()
	}
	if err != nil {
		return k.StageEvidence{}, err
	}
	e := k.StageEvidence{ObservedAt: cutoff, Expected: 1, Current: 1, Outstanding: map[k.Reason]uint64{}, Outcomes: map[k.Outcome]uint64{}, DueUnits: map[uint64]clock.Millis{}}
	if r != nil {
		e.Expected, e.Current = r.current+r.out, r.current
		e.Outstanding[r.reason] = r.out
		since := cutoff.Plus(-r.age)
		e.OldestDueSince = &since
		// The same unfinished work on every sample; a large id like the real ones.
		e.DueUnits[^uint64(0)-7] = since
	}
	return e, nil
}

type platform struct {
	mu   sync.Mutex
	redo func(*k.PlatformEvidence)
	err  error
}

func (p *platform) Collect(_ context.Context, cutoff clock.Millis) (k.PlatformEvidence, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return k.PlatformEvidence{}, p.err
	}
	e := *platformUp()
	e.ObservedAt = cutoff
	if p.redo != nil {
		p.redo(&e)
	}
	return e, nil
}

type samplerRig struct {
	rig
	clk        *clock.Manual
	collection *live
	evaluation *live
	delivery   *live
	platform   *platform
	log        *bytes.Buffer
	sampler    *monitoring.Sampler
}

func newSamplerRig(t *testing.T) *samplerRig {
	t.Helper()
	r := &samplerRig{rig: newRig(t), clk: clock.NewManual(day + 60_000), log: &bytes.Buffer{}, platform: &platform{}}
	r.collection, r.evaluation, r.delivery = &live{stage: k.Collection}, &live{stage: k.Evaluation}, &live{stage: k.Delivery}
	r.sampler = r.build(r.collection, r.evaluation, r.delivery)
	return r
}

func (r *samplerRig) build(stages ...k.StageProvider) *monitoring.Sampler {
	return monitoring.NewSampler(monitoring.SamplerConfig{Stages: stages, Platform: r.platform, Store: r.store, Limits: limits(), Clock: r.clk,
		Timeout: 2 * time.Second, Log: slog.New(slog.NewJSONHandler(r.log, nil))})
}

func (r *samplerRig) sample(t *testing.T, slot clock.Millis) monitoring.Recorded {
	t.Helper()
	got, err := r.sampler.Sample(context.Background(), slot)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestASampleStoresTheAssessmentAtTheInjectedClockTime(t *testing.T) {
	r := newSamplerRig(t)
	got := r.sample(t, day+60_000)
	if !got.Applied {
		t.Fatal("not applied")
	}
	cur, _ := r.store.Current(context.Background())
	if cur.SampledAt != day+60_000 || cur.Assessment.Status != k.Healthy {
		t.Fatalf("%+v", cur)
	}
	// The slot is the schedule's; the sample is stamped with the clock at run time.
	r.clk.Advance(5 * time.Second)
	r.sample(t, day+120_000)
	cur, _ = r.store.Current(context.Background())
	if cur.SampledAt != day+65_000 {
		t.Fatalf("sampled at %d", cur.SampledAt)
	}
}

func TestReplayingASlotHasOneEffectAndDoesNotCountTwice(t *testing.T) {
	r := newSamplerRig(t)
	r.sample(t, day+60_000)
	r.clk.Advance(5 * time.Second)
	if again := r.sample(t, day+60_000); again.Applied {
		t.Fatal("a replay was applied")
	}
	if h := history(t, r.rig, day, day+monitoring.BucketMs); h[0].Coverage.Samples != 1 {
		t.Fatalf("%+v", h[0].Coverage)
	}
}

func TestARestartContinuesTheHistoryAndRecordsTheDowntimeAsAGap(t *testing.T) {
	r := newSamplerRig(t)
	r.sample(t, day+60_000)
	// The process stops for ten minutes; a new sampler over the same database resumes.
	r.clk.Advance(10 * time.Minute)
	restarted := r.build(r.collection, r.evaluation, r.delivery)
	got, err := restarted.Sample(context.Background(), day+660_000)
	if err != nil || !got.Applied {
		t.Fatalf("%v %+v", err, got)
	}
	b := history(t, r.rig, day, day+monitoring.BucketMs)[0]
	if b.Coverage.Samples != 2 || b.Coverage.MaxGapMs != 600_000 || b.Complete() {
		t.Fatalf("downtime must not look like continuous health: %+v", b.Coverage)
	}
}

func TestAFailedProviderIsRecordedAsUnknownNotHealthy(t *testing.T) {
	r := newSamplerRig(t)
	r.evaluation.set(nil, errors.New("password=hunter2 refused for postgres://user@10.0.0.7:5432/db"))
	r.sample(t, day+60_000)
	cur, _ := r.store.Current(context.Background())
	if cur.Assessment.Status != k.Unknown {
		t.Fatalf("%s", cur.Assessment.Status)
	}
	var eval k.StageAssessment
	for _, s := range cur.Assessment.Stages {
		if s.Stage == k.Evaluation {
			eval = s
		}
	}
	if eval.Status != k.Unknown || eval.Reasons[0] != k.EvidenceMissing {
		t.Fatalf("%+v", eval)
	}
	if h := history(t, r.rig, day, day+monitoring.BucketMs); h[0].Coverage.UnknownSamples != 1 {
		t.Fatalf("%+v", h[0].Coverage)
	}
	// Privacy: the log names the stage and the error class, never the provider's error text.
	for _, secret := range []string{"hunter2", "10.0.0.7", "postgres://"} {
		if strings.Contains(r.log.String(), secret) {
			t.Fatalf("the log leaks %q:\n%s", secret, r.log.String())
		}
	}
	if !strings.Contains(r.log.String(), `"stage":"evaluation"`) {
		t.Fatalf("the failure is not logged by stage:\n%s", r.log.String())
	}
	if strings.Contains(storedAssessment(t, r.rig), "hunter2") {
		t.Fatal("the stored assessment carries error text")
	}
}

func storedAssessment(t *testing.T, r rig) string {
	t.Helper()
	var s string
	if err := pgtest.Connect(t, r.db).QueryRow(context.Background(), `SELECT assessment FROM monitoring_state WHERE id = 1`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAHungProviderIsBoundedAndOnlyItsSlotIsEmpty(t *testing.T) {
	r := newSamplerRig(t)
	r.evaluation.hang = true
	s := monitoring.NewSampler(monitoring.SamplerConfig{Stages: []k.StageProvider{r.collection, r.evaluation, r.delivery}, Platform: r.platform, Store: r.store,
		Limits: limits(), Clock: r.clk, Timeout: 30 * time.Millisecond, Log: slog.New(slog.NewJSONHandler(r.log, nil))})
	if _, err := s.Sample(context.Background(), day+60_000); err != nil {
		t.Fatal(err)
	}
	cur, _ := r.store.Current(context.Background())
	got := map[k.Stage]k.Status{}
	for _, st := range cur.Assessment.Stages {
		got[st.Stage] = st.Status
	}
	if got[k.Evaluation] != k.Unknown || got[k.Collection] != k.Healthy || got[k.Delivery] != k.Healthy || cur.Assessment.Platform.Status != k.Healthy {
		t.Fatalf("%v", got)
	}
}

func TestAModuleWithoutAProviderIsUnknownNeverHealthy(t *testing.T) {
	// A module switched off or not wired reports nothing; the stage is missing evidence rather
	// than healthy, and the others are unaffected.
	r := newSamplerRig(t)
	s := r.build(r.collection, r.delivery)
	if _, err := s.Sample(context.Background(), day+60_000); err != nil {
		t.Fatal(err)
	}
	cur, _ := r.store.Current(context.Background())
	for _, st := range cur.Assessment.Stages {
		switch st.Stage {
		case k.Evaluation:
			if st.Status != k.Unknown || st.Reasons[0] != k.EvidenceMissing {
				t.Fatalf("%+v", st)
			}
		default:
			if st.Status != k.Healthy {
				t.Fatalf("%+v", st)
			}
		}
	}
	// No platform provider is missing platform evidence, not a healthy platform.
	bare := monitoring.NewSampler(monitoring.SamplerConfig{Store: r.store, Limits: limits(), Clock: r.clk, Log: slog.New(slog.NewJSONHandler(r.log, nil))})
	r.clk.Advance(time.Minute)
	if _, err := bare.Sample(context.Background(), day+120_000); err != nil {
		t.Fatal(err)
	}
	cur, _ = r.store.Current(context.Background())
	if cur.Assessment.Status != k.Unknown || cur.Assessment.Platform.Reasons[0] != k.EvidenceMissing {
		t.Fatalf("%+v", cur.Assessment)
	}
}

func TestAStalledStageOpensAnIncidentAndRecoveryResolvesIt(t *testing.T) {
	r := newSamplerRig(t)
	r.evaluation.set(&reading{current: 2, out: 3, reason: k.AlertPending, age: 200 * time.Second}, nil)
	first := r.sample(t, day+60_000)
	if len(first.Transitions) != 1 || first.Transitions[0].Kind != monitoring.Opened {
		t.Fatalf("%+v", first.Transitions)
	}
	r.clk.Advance(time.Minute)
	r.evaluation.set(nil, nil)
	second := r.sample(t, day+120_000)
	if len(second.Transitions) != 1 || second.Transitions[0].Kind != monitoring.Resolved {
		t.Fatalf("%+v", second.Transitions)
	}
	if all := allIncidents(t, r.rig); len(all) != 1 || all[0].ResolvedAt == nil {
		t.Fatalf("%+v", all)
	}
	// The transitions are logged with fixed fields only.
	var seen []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(r.log.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["msg"] == "monitoring incident" {
			seen = append(seen, m)
		}
	}
	if len(seen) != 2 || seen[0]["transition"] != "opened" || seen[1]["transition"] != "resolved" || seen[0]["reason"] != "alert_pending" || seen[0]["affected"] != float64(3) {
		t.Fatalf("%v\n%s", seen, r.log.String())
	}
	for _, m := range seen {
		for key := range m {
			switch key {
			case "time", "level", "msg", "transition", "component", "reason", "severity", "affected":
			default:
				t.Errorf("unexpected log field %q", key)
			}
		}
	}
}

func TestAnOutageOfARequiredDependencyIsAPlatformIncidentUntilItReturns(t *testing.T) {
	r := newSamplerRig(t)
	r.platform.redo = func(e *k.PlatformEvidence) { e.Dependencies[1].Available = ptr(false) }
	got := r.sample(t, day+60_000)
	if len(got.Transitions) != 1 || got.Transitions[0].Component != "platform" || got.Transitions[0].Reason != k.DependencyUnavailable || got.Transitions[0].Severity != k.Failing {
		t.Fatalf("%+v", got.Transitions)
	}
	// While the platform cannot be read at all the incident stays open: no evidence is not recovery.
	r.clk.Advance(time.Minute)
	r.platform.err = errors.New("boom")
	if got := r.sample(t, day+120_000); len(got.Transitions) != 0 {
		t.Fatalf("%+v", got.Transitions)
	}
	if open, _ := r.store.OpenIncidentCounts(context.Background()); open[k.Failing] != 1 {
		t.Fatalf("%v", open)
	}
	r.clk.Advance(time.Minute)
	r.platform.err, r.platform.redo = nil, nil
	if got := r.sample(t, day+180_000); len(got.Transitions) != 1 || got.Transitions[0].Kind != monitoring.Resolved {
		t.Fatalf("%+v", got.Transitions)
	}
}

func TestANewerSnapshotDoesNotResetAStalledStage(t *testing.T) {
	r := newSamplerRig(t)
	r.evaluation.set(&reading{current: 2, out: 3, reason: k.AlertPending, age: 200 * time.Second}, nil)
	r.sample(t, day+60_000)
	// A minute later a fresh snapshot makes the provider report a 10 s old backlog.
	r.clk.Advance(time.Minute)
	r.evaluation.set(&reading{current: 2, out: 3, reason: k.AlertPending, age: 10 * time.Second}, nil)
	r.sample(t, day+120_000)
	cur, _ := r.store.Current(context.Background())
	for _, s := range cur.Assessment.Stages {
		if s.Stage == k.Evaluation && (*s.OldestDueAgeSecs != 260 || s.Status != k.Failing) {
			t.Fatalf("%+v", s)
		}
	}
	// After a long outage the earlier age cannot be vouched for.
	r.clk.Advance(10 * time.Minute)
	r.evaluation.set(&reading{current: 2, out: 3, reason: k.AlertPending, age: 10 * time.Second}, nil)
	r.sample(t, day+720_000)
	cur, _ = r.store.Current(context.Background())
	for _, s := range cur.Assessment.Stages {
		if s.Stage == k.Evaluation && *s.OldestDueAgeSecs != 10 {
			t.Fatalf("carried across a gap: %+v", s)
		}
	}
}

func TestSampleAgeGrowsWithTheClockWhenTheSchedulerStops(t *testing.T) {
	r := newSamplerRig(t)
	if age, err := monitoring.SampleAge(context.Background(), r.store, r.clk); err != nil || age != nil {
		t.Fatalf("%v %v", age, err)
	}
	r.sample(t, day+60_000)
	age, _ := monitoring.SampleAge(context.Background(), r.store, r.clk)
	if age == nil || *age != 0 {
		t.Fatalf("%v", age)
	}
	r.clk.Advance(10 * time.Minute)
	age, _ = monitoring.SampleAge(context.Background(), r.store, r.clk)
	if *age != 10*time.Minute {
		t.Fatalf("%v", *age)
	}
}

func TestTheScheduleIsOneRowPerMinuteAndPreparingTwiceKeepsOne(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for range 2 {
		if err := monitoring.EnsureSchedule(ctx, r.pool, day); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var key, queue, jobType, payload string
	var interval, next int64
	var version int
	if err := pgtest.Connect(t, r.db).QueryRow(ctx, `SELECT count(*) FROM scheduled_jobs`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d rows %v", n, err)
	}
	if err := pgtest.Connect(t, r.db).QueryRow(ctx, `SELECT schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at FROM scheduled_jobs`).
		Scan(&key, &queue, &jobType, &version, &payload, &interval, &next); err != nil {
		t.Fatal(err)
	}
	if key != "monitoring-sample" || queue != "jobs:maintenance" || jobType != "SampleMonitoring" || version != 1 || interval != 60_000 || next != int64(day) {
		t.Fatalf("%s %s %s %d %s %d %d", key, queue, jobType, version, payload, interval, next)
	}
	var obj map[string]any
	if json.Unmarshal([]byte(payload), &obj) != nil || len(obj) != 0 {
		t.Fatalf("payload %q", payload)
	}
	// A schedule switched off stays off when the process starts again.
	if err := jobstore.NewSchedules(r.pool).SetEnabled(ctx, "monitoring-sample", false, day); err != nil {
		t.Fatal(err)
	}
	if err := monitoring.EnsureSchedule(ctx, r.pool, day+1); err != nil {
		t.Fatal(err)
	}
	var enabled int
	_ = pgtest.Connect(t, r.db).QueryRow(ctx, `SELECT enabled FROM scheduled_jobs`).Scan(&enabled)
	if enabled != 0 {
		t.Fatal("starting again re-enabled a schedule an operator switched off")
	}
}

func TestSlotComesFromTheScheduleIdempotencyKey(t *testing.T) {
	for key, want := range map[string]*clock.Millis{
		"monitoring-sample@1800057660000": ptr(clock.Millis(1_800_057_660_000)),
		"monitoring-sample@":              nil, "retention@5": nil, "monitoring-sample@x": nil, "monitoring-sample": nil,
	} {
		got, ok := monitoring.SlotOf(key)
		if (want == nil) == ok || (ok && got != *want) {
			t.Errorf("%q: %d %v", key, got, ok)
		}
	}
}

func TestTheJobIsBoundedAndSingleAndRefusesAMalformedKeyOrPayload(t *testing.T) {
	r := newSamplerRig(t)
	reg := monitoring.Registration(r.sampler)
	if reg.Type != "SampleMonitoring" || reg.Queue != jobs.Maintenance || reg.Min != 1 || reg.Current != 1 ||
		reg.Options.Concurrency != 1 || reg.Options.MaxAttempts != 1 || reg.Options.Timeout <= 0 || reg.Options.Timeout > 30*time.Second {
		t.Fatalf("%+v", reg)
	}
	ctx := context.Background()
	run := func(key, payload string) error {
		return reg.Handler(ctx, jobs.JobContext{IdempotencyKey: key}, job.Envelope{Payload: json.RawMessage(payload)})
	}
	if err := run("monitoring-sample@x", `{}`); fault.CategoryOf(err) != fault.Validation {
		t.Fatalf("a malformed slot key: %v", err)
	}
	if err := run("monitoring-sample@1", `{"x":1}`); fault.CategoryOf(err) != fault.Validation {
		t.Fatalf("an unknown payload member: %v", err)
	}
	if err := run("monitoring-sample@1", `null`); fault.CategoryOf(err) != fault.Validation {
		t.Fatalf("a null payload: %v", err)
	}
	if cur, _ := r.store.Current(ctx); cur != nil {
		t.Fatal("a refused job recorded a sample")
	}
	if err := run("monitoring-sample@"+itoa(day+60_000), `{}`); err != nil {
		t.Fatal(err)
	}
	if cur, _ := r.store.Current(ctx); cur == nil || cur.SampledAt != day+60_000 {
		t.Fatalf("%+v", cur)
	}
}

func itoa(m clock.Millis) string { b, _ := json.Marshal(int64(m)); return string(b) }

// failingDB stands for a database that cannot be used for the write.
type failingDB struct{ monitoring.DB }

func (failingDB) InTx(context.Context, pg.TxOptions, func(context.Context, *pg.Tx) error) error {
	return errors.New("connection refused")
}

func TestAStorageFailureFailsTheJobAsTransientAndLeavesNothingHalfRecorded(t *testing.T) {
	r := newSamplerRig(t)
	broken := monitoring.NewSampler(monitoring.SamplerConfig{Stages: []k.StageProvider{r.collection, r.evaluation, r.delivery}, Platform: r.platform,
		Store: monitoring.NewStore(failingDB{r.pool}), Limits: limits(), Clock: r.clk, Log: slog.New(slog.NewJSONHandler(r.log, nil))})
	err := monitoring.Registration(broken).Handler(context.Background(), jobs.JobContext{IdempotencyKey: "monitoring-sample@" + itoa(day+60_000)}, job.Envelope{Payload: json.RawMessage(`{}`)})
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("the job error carries the cause text: %v", err)
	}
	if cur, _ := r.store.Current(context.Background()); cur != nil {
		t.Fatal("a failed write left a sample")
	}
	// The next slot is a fresh sample, not a retry of the failed one.
	r.clk.Advance(time.Minute)
	if got := r.sample(t, day+120_000); !got.Applied {
		t.Fatal("the next slot was not recorded")
	}
}

func TestProvidersAreReadOncePerSampleAtOneSharedCutoff(t *testing.T) {
	r := newSamplerRig(t)
	r.sample(t, day+60_000)
	for _, l := range []*live{r.collection, r.evaluation, r.delivery} {
		if l.calls != 1 {
			t.Errorf("%s read %d times", l.stage, l.calls)
		}
	}
	cur, _ := r.store.Current(context.Background())
	for _, s := range cur.Assessment.Stages {
		if *s.ObservedAt != day+60_000 {
			t.Errorf("%s observed at %d", s.Stage, *s.ObservedAt)
		}
	}
}

// --- metrics ---

func render(cur *monitoring.Current, open map[k.Status]uint64, now clock.Millis) string {
	var p observe.Prom
	monitoring.RenderMetrics(&p, cur, open, now)
	return p.String()
}

func TestAnUnreadableIncidentCountOmitsTheFamilyInsteadOfReportingZero(t *testing.T) {
	if text := render(nil, nil, day); strings.Contains(text, "monitoring_open_incidents") {
		t.Fatal(text)
	}
	if text := render(nil, map[k.Status]uint64{}, day); !strings.Contains(text, `monitoring_open_incidents{severity="failing"} 0`) {
		t.Fatal(text)
	}
}

func TestMetricsUseFixedLabelsAndReportSampleAge(t *testing.T) {
	r := newSamplerRig(t)
	r.evaluation.set(&reading{current: 2, out: 3, reason: k.AlertPending, age: 200 * time.Second}, nil)
	r.sample(t, day+60_000)
	cur, _ := r.store.Current(context.Background())
	text := render(cur, map[k.Status]uint64{k.Failing: 1}, day+90_000)
	for _, want := range []string{
		"monitoring_sample_age_seconds 30",
		`monitoring_status{component="evaluation",status="failing"} 1`,
		`monitoring_status{component="evaluation",status="healthy"} 0`,
		`monitoring_status{component="overall",status="failing"} 1`,
		`monitoring_open_incidents{severity="failing"} 1`,
		`monitoring_open_incidents{severity="degraded"} 0`,
		`monitoring_oldest_due_age_seconds{component="evaluation"} 200`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	series := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "monitoring_status{") {
			series++
		}
		if strings.HasPrefix(line, "monitoring_") && strings.Contains(line, "{") {
			labels := line[strings.Index(line, "{")+1 : strings.Index(line, "}")]
			for _, pair := range strings.Split(labels, ",") {
				switch strings.SplitN(pair, "=", 2)[0] {
				case "component", "status", "severity":
				default:
					t.Errorf("unexpected label in %s", line)
				}
			}
		}
	}
	if series != 25 {
		t.Fatalf("5 components x 5 statuses, got %d", series)
	}
}

func TestAStaleSampleReadsAsUnknownInMetricsNeverHealthy(t *testing.T) {
	r := newSamplerRig(t)
	r.sample(t, day+60_000)
	cur, _ := r.store.Current(context.Background())
	text := render(cur, map[k.Status]uint64{}, day+60_000+121_000)
	if !strings.Contains(text, "monitoring_sample_age_seconds 121") || !strings.Contains(text, `monitoring_status{component="overall",status="unknown"} 1`) ||
		!strings.Contains(text, `monitoring_status{component="overall",status="healthy"} 0`) {
		t.Fatal(text)
	}
	if strings.Contains(text, "monitoring_oldest_due_age_seconds{") {
		t.Fatal("a stale sample must not report a backlog age")
	}
	// At exactly the limit the sample is still current.
	if text := render(cur, map[k.Status]uint64{}, day+60_000+120_000); !strings.Contains(text, `monitoring_status{component="overall",status="healthy"} 1`) {
		t.Fatal(text)
	}
}

func TestBeforeTheFirstSampleThereIsNoAgeAndNoStatus(t *testing.T) {
	text := render(nil, map[k.Status]uint64{}, day)
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "#") && (strings.HasPrefix(line, "monitoring_sample_age_seconds") || strings.HasPrefix(line, "monitoring_status")) {
			t.Fatalf("%s", line)
		}
	}
}

// --- the platform evidence ---

type pinger struct {
	mu   sync.Mutex
	err  error
	hang bool
}

func (p *pinger) ping(ctx context.Context) error {
	p.mu.Lock()
	err, hang := p.err, p.hang
	p.mu.Unlock()
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

func newPlatform(r rig, db, redis *pinger, gateway func() *bool) *monitoring.PlatformMonitor {
	return monitoring.NewPlatformMonitor(monitoring.PlatformConfig{Database: db.ping, Redis: redis.ping, Due: r.pool, Gateway: gateway, Timeout: time.Second,
		ESILastSuccess: func() *clock.Millis { return ptr(day) }})
}

func collectPlatform(t *testing.T, m *monitoring.PlatformMonitor, at clock.Millis) k.PlatformEvidence {
	t.Helper()
	e, err := m.Collect(context.Background(), at)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func available(e k.PlatformEvidence, d k.Dependency) *bool {
	for _, c := range e.Dependencies {
		if c.Dependency == d {
			return c.Available
		}
	}
	panic("no dependency " + string(d))
}

func TestHealthyPlatformReportsEveryDependencyAvailable(t *testing.T) {
	r := newRig(t)
	e := collectPlatform(t, newPlatform(r, &pinger{}, &pinger{}, func() *bool { return ptr(true) }), day)
	if len(e.Dependencies) != 3 || e.ObservedAt != day || e.OldestDueSince != nil || *e.LastESISuccess != day {
		t.Fatalf("%+v", e)
	}
	for _, c := range e.Dependencies {
		if c.Available == nil || !*c.Available || c.Required == (c.Dependency == k.Gateway) {
			t.Fatalf("%+v", c)
		}
	}
}

func TestALostRedisIsUnavailableAndAGatewayDisconnectIsVisible(t *testing.T) {
	r := newRig(t)
	e := collectPlatform(t, newPlatform(r, &pinger{}, &pinger{err: errors.New("down")}, func() *bool { return ptr(false) }), day)
	if *available(e, k.Redis) || !*available(e, k.Database) || *available(e, k.Gateway) {
		t.Fatalf("%+v", e.Dependencies)
	}
	a := k.Assess(day, k.Evidence{Platform: &e}, limits())
	if a.Platform.Status != k.Failing {
		t.Fatalf("%s", a.Platform.Status)
	}
}

func TestAGatewayThatNeverReportedIsUnknownNotDown(t *testing.T) {
	r := newRig(t)
	e := collectPlatform(t, newPlatform(r, &pinger{}, &pinger{}, func() *bool { return nil }), day)
	if available(e, k.Gateway) != nil {
		t.Fatal("an unreported gateway must be unknown")
	}
}

func TestABuildWithoutAGatewayListsNoGatewayDependency(t *testing.T) {
	r := newRig(t)
	e := collectPlatform(t, newPlatform(r, &pinger{}, &pinger{}, nil), day)
	if len(e.Dependencies) != 2 {
		t.Fatalf("%+v", e.Dependencies)
	}
	if a := k.Assess(day, k.Evidence{Platform: &e}, limits()); a.Platform.Status != k.Healthy {
		t.Fatalf("a build that has no gateway must not read permanently unknown: %s", a.Platform.Status)
	}
}

func TestAHungRedisProbeIsUnknownAfterTheTimeoutAndDoesNotFailTheRest(t *testing.T) {
	r := newRig(t)
	m := monitoring.NewPlatformMonitor(monitoring.PlatformConfig{Database: (&pinger{}).ping, Redis: (&pinger{hang: true}).ping, Due: r.pool,
		Timeout: time.Second, RedisTimeout: 20 * time.Millisecond})
	e := collectPlatform(t, m, day)
	if available(e, k.Redis) != nil || !*available(e, k.Database) {
		t.Fatalf("%+v", e.Dependencies)
	}
}

func TestDueWorkIsReportedFromItsDueTime(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	conn := pgtest.Connect(t, r.db)
	m := newPlatform(r, &pinger{}, &pinger{}, nil)
	add := func(key string, next int64, enabled int) {
		t.Helper()
		if _, err := conn.Exec(ctx, `INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at)
VALUES ($1, 'jobs:maintenance', 'T', 1, '{}', 60000, $2, $3, 0)`, key, next, enabled); err != nil {
			t.Fatal(err)
		}
	}
	// Future schedules and switched-off schedules are not due.
	add("future", int64(day)+1, 1)
	add("off", int64(day)-5_000_000, 0)
	if e := collectPlatform(t, m, day); e.OldestDueSince != nil {
		t.Fatalf("%v", *e.OldestDueSince)
	}
	add("due-newer", int64(day)-1_000, 1)
	add("due-older", int64(day)-90_000, 1)
	if e := collectPlatform(t, m, day); e.OldestDueSince == nil || *e.OldestDueSince != day-90_000 {
		t.Fatalf("%v", e.OldestDueSince)
	}
	// Outbox rows: pending and available count; delayed retries, failed and published rows do not.
	out := func(key, status string, available int64) {
		t.Helper()
		if _, err := conn.Exec(ctx, `INSERT INTO outbox (event_id, event_type, queue, idempotency_key, envelope, status, available_at, created_at)
VALUES ($1, 'X', 'jobs:maintenance', $1, '{}', $2, $3, $3)`, key, status, available); err != nil {
			t.Fatal(err)
		}
	}
	out("delayed", "pending", int64(day)+10)
	out("failed", "failed", int64(day)-9_000_000)
	out("published", "published", int64(day)-9_000_000)
	if e := collectPlatform(t, m, day); *e.OldestDueSince != day-90_000 {
		t.Fatalf("%d", *e.OldestDueSince)
	}
	out("pending-old", "pending", int64(day)-300_000)
	if e := collectPlatform(t, m, day); *e.OldestDueSince != day-300_000 {
		t.Fatalf("%d", *e.OldestDueSince)
	}
}

func TestAnUnreadableDueWorkReadIsAProviderFailureNotNothingDue(t *testing.T) {
	r := newRig(t)
	m := monitoring.NewPlatformMonitor(monitoring.PlatformConfig{Database: (&pinger{}).ping, Redis: (&pinger{}).ping, Due: brokenDue{}, Timeout: time.Second})
	if _, err := m.Collect(context.Background(), day); err == nil {
		t.Fatal("an unreadable due-work read was reported as no due work")
	}
	_ = r
}

type brokenDue struct{}

func (brokenDue) QueryRow(context.Context, pg.Stmt, ...any) pg.Row { return errRow{} }

type errRow struct{}

func (errRow) Scan(...any) error { return errors.New("connection reset") }

func TestTheSamplerPlatformEvidenceRunsOnRealDependenciesAtTheManualClock(t *testing.T) {
	// The whole chain on a real database: platform monitor, sampler, store, with nothing due.
	r := newRig(t)
	clk := clock.NewManual(day + 60_000)
	s := monitoring.NewSampler(monitoring.SamplerConfig{Platform: newPlatform(r, &pinger{}, &pinger{}, nil), Store: r.store, Limits: limits(), Clock: clk,
		Log: slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))})
	if _, err := s.Sample(context.Background(), day+60_000); err != nil {
		t.Fatal(err)
	}
	cur, _ := r.store.Current(context.Background())
	if cur.Assessment.Platform.Status != k.Healthy || cur.Assessment.Platform.ObservedAt == nil || *cur.Assessment.Platform.ObservedAt != day+60_000 {
		t.Fatalf("%+v", cur.Assessment.Platform)
	}
}
