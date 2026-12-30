package monitoring_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	k "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// day is 2027-01-15 00:00:00 UTC, a bucket boundary.
const day clock.Millis = 1_800_057_600_000

func ptr[T any](v T) *T { return &v }

type rig struct {
	pool  *pg.Pool
	store *monitoring.Store
	db    pgtest.Database
}

func newRig(t *testing.T) rig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 8, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return rig{pool: pool, store: monitoring.NewStore(pool), db: db}
}

func limits() k.Thresholds { return k.NewThresholds(300*time.Second, 900*time.Second) }

func stage(expected, current uint64) *k.StageEvidence {
	return &k.StageEvidence{Expected: expected, Current: current, Outstanding: map[k.Reason]uint64{}, Outcomes: map[k.Outcome]uint64{}, DueUnits: map[uint64]clock.Millis{}}
}

func platformUp() *k.PlatformEvidence {
	return &k.PlatformEvidence{Dependencies: []k.DependencyCheck{
		{Dependency: k.Database, Available: ptr(true), Required: true},
		{Dependency: k.Redis, Available: ptr(true), Required: true},
		{Dependency: k.Gateway, Available: ptr(true)},
	}}
}

type opt func(*k.Evidence)

// stalledEvaluation puts n alerts of the evaluation stage overdue by age.
func stalledEvaluation(n uint64, age time.Duration, at clock.Millis) opt {
	return func(e *k.Evidence) {
		s := stage(n+1, 1)
		s.ObservedAt = at
		s.Outstanding[k.AlertPending] = n
		s.OldestDueSince = ptr(at.Plus(-age))
		e.Evaluation = s
	}
}

func without(f func(*k.Evidence)) opt { return f }

// assessAt builds the assessment of a healthy system at at, changed by opts.
func assessAt(at clock.Millis, opts ...opt) k.Assessment {
	ev := k.Evidence{Collection: stage(1, 1), Evaluation: stage(1, 1), Delivery: stage(1, 1), Platform: platformUp()}
	for _, s := range []*k.StageEvidence{ev.Collection, ev.Evaluation, ev.Delivery} {
		s.ObservedAt = at
	}
	ev.Platform.ObservedAt = at
	for _, o := range opts {
		o(&ev)
	}
	return k.Assess(at, ev, limits())
}

func record(t *testing.T, r rig, slot clock.Millis, a k.Assessment) monitoring.Recorded {
	t.Helper()
	got, err := r.store.Record(context.Background(), slot, a)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func history(t *testing.T, r rig, from, to clock.Millis) []monitoring.Bucket {
	t.Helper()
	h, err := r.store.History(context.Background(), from, to)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// The reference stores an empty object for a series without outcomes, never JSON null; the parity
// harness compares the column byte for byte.
func TestEverySeriesStoresAnEmptyObjectWhenItHasNoOutcomes(t *testing.T) {
	r := newRig(t)
	a := assessAt(day + 1_000)
	for i := range a.Stages {
		a.Stages[i].Outcomes = nil
	}
	record(t, r, day+1_000, a)
	rows, err := pgtest.Connect(t, r.db).Query(context.Background(), `SELECT series, outcomes FROM monitoring_bucket_series ORDER BY series`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var series, outcomes string
		if err := rows.Scan(&series, &outcomes); err != nil {
			t.Fatal(err)
		}
		if outcomes != "{}" {
			t.Errorf("%s stored %q", series, outcomes)
		}
		n++
	}
	if n != 5 {
		t.Fatalf("%d series", n)
	}
}

func TestNoSampleYetReadsAsNone(t *testing.T) {
	r := newRig(t)
	cur, err := r.store.Current(context.Background())
	if err != nil || cur != nil {
		t.Fatalf("%v %v", cur, err)
	}
}

func TestRecordingASlotTwiceHasOneEffect(t *testing.T) {
	r := newRig(t)
	first := record(t, r, day+60_000, assessAt(day+60_000))
	again := record(t, r, day+60_000, assessAt(day+65_000))
	if !first.Applied || again.Applied {
		t.Fatalf("%+v %+v", first, again)
	}
	h := history(t, r, day, day+monitoring.BucketMs)
	if h[0].Coverage.Samples != 1 {
		t.Fatalf("%+v", h[0].Coverage)
	}
}

func TestAnOlderSlotAfterANewerOneIsIgnored(t *testing.T) {
	r := newRig(t)
	record(t, r, day+120_000, assessAt(day+120_000))
	old := record(t, r, day+60_000, assessAt(day+60_000))
	if old.Applied {
		t.Fatal("an older slot was applied")
	}
	cur, _ := r.store.Current(context.Background())
	if cur.SampledAt != day+120_000 {
		t.Fatalf("%d", cur.SampledAt)
	}
}

func TestCurrentKeepsTheOriginalSampleTimeSoAgeCanGrow(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000))
	cur, err := r.store.Current(context.Background())
	if err != nil || cur == nil {
		t.Fatal(err)
	}
	if cur.SampledAt != day+60_000 || cur.Assessment.CheckedAt != day+60_000 || cur.Assessment.Status != k.Healthy {
		t.Fatalf("%+v", cur)
	}
}

func TestSamplesInOneBucketCountOnceEachAndKeepTheLastGauge(t *testing.T) {
	r := newRig(t)
	for i := range 3 {
		at := day + clock.Millis(60_000*(i+1))
		record(t, r, at, assessAt(at, stalledEvaluation(uint64(i+1), 10*time.Second, at)))
	}
	b := history(t, r, day, day+monitoring.BucketMs)[0]
	if b.Coverage.Samples != 3 || b.Coverage.UnknownSamples != 0 || b.Coverage.FirstSampledAt != day+60_000 || b.Coverage.LastSampledAt != day+180_000 {
		t.Fatalf("%+v", b.Coverage)
	}
	var eval *monitoring.SeriesPoint
	for i := range b.Series {
		if b.Series[i].Series == "evaluation" {
			eval = &b.Series[i]
		}
	}
	if eval == nil || *eval.Outstanding != 3 || *eval.Expected != 4 || *eval.Current != 1 {
		t.Fatalf("last gauge not kept: %+v", eval)
	}
	if len(b.Series) != 5 {
		t.Fatalf("series %+v", b.Series)
	}
}

func TestWorstStatusNeverImprovesInsideABucket(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000))
	record(t, r, day+120_000, assessAt(day+120_000, stalledEvaluation(2, 200*time.Second, day+120_000)))
	record(t, r, day+180_000, assessAt(day+180_000))
	for _, s := range history(t, r, day, day+monitoring.BucketMs)[0].Series {
		if s.Series == "evaluation" && (s.LastStatus != k.Healthy || s.WorstStatus != k.Failing) {
			t.Fatalf("%+v", s)
		}
		if s.Series == "overall" && s.WorstStatus != k.Failing {
			t.Fatalf("%+v", s)
		}
	}
}

func TestDowntimeShowsAsMissingBucketsAndALongGapIsNeverComplete(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000))
	// The process stops for ten minutes, then the next slot is recorded.
	record(t, r, day+660_000, assessAt(day+660_000))
	// Whole buckets without a sample, then the sample after them.
	record(t, r, day+3*monitoring.BucketMs+60_000, assessAt(day+3*monitoring.BucketMs+60_000))
	h := history(t, r, day, day+4*monitoring.BucketMs)
	if len(h) != 4 {
		t.Fatalf("%d buckets", len(h))
	}
	if h[0].Coverage == nil || h[0].Coverage.MaxGapMs != 600_000 || h[0].Complete() {
		t.Fatalf("a ten minute gap looks complete: %+v", h[0])
	}
	for i := 1; i <= 2; i++ {
		if h[i].Coverage != nil || h[i].Complete() || len(h[i].Series) != 0 {
			t.Fatalf("bucket %d must be an explicit gap: %+v", i, h[i])
		}
	}
	if h[3].Complete() {
		t.Fatal("a bucket after a long outage is not complete")
	}
}

func TestASteadyMinuteCadenceIsComplete(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 15; i++ {
		at := day + clock.Millis(60_000*i)
		record(t, r, at, assessAt(at))
	}
	b := history(t, r, day, day+monitoring.BucketMs)[0]
	// The first sample ever has no predecessor, so its gap is zero.
	if !b.Complete() || b.Coverage.Samples != 15 || b.Coverage.MaxGapMs != 60_000 {
		t.Fatalf("%+v", b.Coverage)
	}
	// A gap of exactly two and a half intervals is still continuous; one millisecond more is not.
	edge := monitoring.Bucket{BucketStart: day, Coverage: &monitoring.Coverage{MaxGapMs: monitoring.MaxGapMs, FirstSampledAt: day}}
	if !edge.Complete() {
		t.Fatal("150 s is continuous")
	}
	edge.Coverage.MaxGapMs++
	if edge.Complete() {
		t.Fatal("150.001 s is a gap")
	}
	late := monitoring.Bucket{BucketStart: day, Coverage: &monitoring.Coverage{FirstSampledAt: day + monitoring.MaxGapMs + 1}}
	if late.Complete() {
		t.Fatal("a first sample long after the bucket start is not complete")
	}
}

func TestSamplesAcrossUTCMidnightLandInTheirOwnBuckets(t *testing.T) {
	r := newRig(t)
	midnight := day + 24*60*60*1000
	record(t, r, midnight-30_000, assessAt(midnight-30_000))
	record(t, r, midnight+30_000, assessAt(midnight+30_000))
	h := history(t, r, midnight-monitoring.BucketMs, midnight+monitoring.BucketMs)
	if len(h) != 2 || h[0].Coverage.Samples != 1 || h[1].Coverage.Samples != 1 || h[1].BucketStart != midnight {
		t.Fatalf("%+v", h)
	}
}

func TestHistoryRangesAreBoundedAndHalfOpen(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for _, c := range []struct{ from, to clock.Millis }{{day, day}, {day + 10, day}, {day, day + monitoring.MaxRangeMs + 1}} {
		if _, err := r.store.History(ctx, c.from, c.to); err == nil {
			t.Errorf("%d..%d must be refused", c.from, c.to)
		}
	}
	if _, err := r.store.History(ctx, day, day+monitoring.MaxRangeMs); err != nil {
		t.Fatalf("exactly seven days: %v", err)
	}
	record(t, r, day+monitoring.BucketMs+1, assessAt(day+monitoring.BucketMs+1))
	if h := history(t, r, day, day+monitoring.BucketMs); len(h) != 1 || h[0].Coverage != nil {
		t.Fatalf("the end is exclusive: %+v", h)
	}
	if h := history(t, r, day+1, day+monitoring.BucketMs+1); len(h) != 2 || h[0].BucketStart != day {
		t.Fatalf("a start inside a bucket reads that bucket: %+v", h)
	}
}

func TestAPartialReadIsStoredAsUnknownAndCountedSeparately(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000))
	record(t, r, day+120_000, assessAt(day+120_000, without(func(e *k.Evidence) { e.Evaluation = nil })))
	b := history(t, r, day, day+monitoring.BucketMs)[0]
	if b.Coverage.Samples != 2 || b.Coverage.UnknownSamples != 1 {
		t.Fatalf("%+v", b.Coverage)
	}
	cur, _ := r.store.Current(context.Background())
	if cur.Assessment.Status != k.Unknown {
		t.Fatalf("%s", cur.Assessment.Status)
	}
}

func allIncidents(t *testing.T, r rig) []monitoring.Incident {
	t.Helper()
	all, err := r.store.Incidents(context.Background(), nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestIncidentOpensUpdatesInPlaceAndResolvesOnRecovery(t *testing.T) {
	r := newRig(t)
	first := record(t, r, day+60_000, assessAt(day+60_000, stalledEvaluation(3, 200*time.Second, day+60_000)))
	if len(first.Transitions) != 1 || first.Transitions[0].Kind != monitoring.Opened || first.Transitions[0].Affected != 3 {
		t.Fatalf("%+v", first.Transitions)
	}
	// The same condition again is neither a new incident nor a transition.
	same := record(t, r, day+120_000, assessAt(day+120_000, stalledEvaluation(3, 260*time.Second, day+120_000)))
	if len(same.Transitions) != 0 {
		t.Fatalf("%+v", same.Transitions)
	}
	changed := record(t, r, day+180_000, assessAt(day+180_000, stalledEvaluation(5, 320*time.Second, day+180_000)))
	if len(changed.Transitions) != 1 || changed.Transitions[0].Kind != monitoring.Changed || changed.Transitions[0].Affected != 5 {
		t.Fatalf("%+v", changed.Transitions)
	}
	resolved := record(t, r, day+240_000, assessAt(day+240_000))
	if len(resolved.Transitions) != 1 || resolved.Transitions[0].Kind != monitoring.Resolved {
		t.Fatalf("%+v", resolved.Transitions)
	}
	all := allIncidents(t, r)
	if len(all) != 1 {
		t.Fatalf("one incident for one condition: %+v", all)
	}
	in := all[0]
	if in.Component != "evaluation" || in.Reason != k.AlertPending || in.Severity != k.Failing || in.Affected != 5 ||
		in.OpenedAt != day+60_000 || in.UpdatedAt != day+240_000 || in.ResolvedAt == nil || *in.ResolvedAt != day+240_000 {
		t.Fatalf("%+v", in)
	}
}

func staleMarket(age time.Duration, at clock.Millis) opt {
	return func(e *k.Evidence) {
		s := stage(2, 1)
		s.ObservedAt = at
		s.Outstanding[k.MarketStale] = 1
		s.OldestDueSince = ptr(at.Plus(-age))
		e.Collection = s
	}
}

func TestEscalationChangesSeverityOfTheSameIncident(t *testing.T) {
	r := newRig(t)
	a := record(t, r, day+60_000, assessAt(day+60_000, staleMarket(700*time.Second, day+60_000)))
	b := record(t, r, day+120_000, assessAt(day+120_000, staleMarket(1000*time.Second, day+120_000)))
	if a.Transitions[0].Severity != k.Degraded || len(b.Transitions) != 1 || b.Transitions[0].Kind != monitoring.Changed || b.Transitions[0].Severity != k.Failing {
		t.Fatalf("%+v %+v", a.Transitions, b.Transitions)
	}
	if got := allIncidents(t, r); len(got) != 1 || got[0].Severity != k.Failing {
		t.Fatalf("%+v", got)
	}
}

func TestUnknownEvidenceNeverClearsAnIncident(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000, stalledEvaluation(2, 200*time.Second, day+60_000)))
	got := record(t, r, day+120_000, assessAt(day+120_000, without(func(e *k.Evidence) { e.Evaluation = nil })))
	if len(got.Transitions) != 0 {
		t.Fatalf("%+v", got.Transitions)
	}
	if in := allIncidents(t, r); len(in) != 1 || in[0].ResolvedAt != nil {
		t.Fatalf("%+v", in)
	}
}

func TestAStaleWholeSampleDoesNotClearIncidents(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000, stalledEvaluation(2, 200*time.Second, day+60_000)))
	// Evidence observed two minutes and a second before the assessment: unknown everywhere.
	at := day + 180_000
	ev := k.Evidence{Collection: stage(1, 1), Evaluation: stage(1, 1), Delivery: stage(1, 1), Platform: platformUp()}
	for _, s := range []*k.StageEvidence{ev.Collection, ev.Evaluation, ev.Delivery} {
		s.ObservedAt = at.Plus(-121 * time.Second)
	}
	ev.Platform.ObservedAt = at.Plus(-121 * time.Second)
	stale := k.Assess(at, ev, limits())
	if stale.Status != k.Unknown {
		t.Fatalf("setup: %s", stale.Status)
	}
	if got := record(t, r, at, stale); len(got.Transitions) != 0 {
		t.Fatalf("%+v", got.Transitions)
	}
	if in := allIncidents(t, r); in[0].ResolvedAt != nil {
		t.Fatal("a stale whole sample cleared an incident")
	}
}

func TestARecurringConditionOpensANewIncidentAfterResolution(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000, stalledEvaluation(1, 200*time.Second, day+60_000)))
	record(t, r, day+120_000, assessAt(day+120_000))
	got := record(t, r, day+180_000, assessAt(day+180_000, stalledEvaluation(1, 200*time.Second, day+180_000)))
	if got.Transitions[0].Kind != monitoring.Opened {
		t.Fatalf("%+v", got.Transitions)
	}
	all := allIncidents(t, r)
	if len(all) != 2 || all[0].ResolvedAt != nil || all[1].ResolvedAt == nil || all[0].ID <= all[1].ID {
		t.Fatalf("%+v", all)
	}
}

func failedDeliveries(n uint64, at clock.Millis) opt {
	return func(e *k.Evidence) {
		d := stage(n, n)
		d.ObservedAt = at
		d.Outcomes[k.Failed] = n
		e.Delivery = d
	}
}

func TestTerminalDeliveryFailuresWarnUntilTheyLeaveTheWindow(t *testing.T) {
	r := newRig(t)
	got := record(t, r, day+60_000, assessAt(day+60_000, failedDeliveries(2, day+60_000)))
	if len(got.Transitions) != 1 || got.Transitions[0].Reason != k.DeliveryFailed || got.Transitions[0].Severity != k.Degraded || got.Transitions[0].Affected != 2 {
		t.Fatalf("%+v", got.Transitions)
	}
	gone := record(t, r, day+120_000, assessAt(day+120_000))
	if len(gone.Transitions) != 1 || gone.Transitions[0].Kind != monitoring.Resolved {
		t.Fatalf("%+v", gone.Transitions)
	}
}

func TestIncidentPagesAreNewestFirstWithACursor(t *testing.T) {
	r := newRig(t)
	for i := range 5 {
		at := day + clock.Millis(120_000*i)
		record(t, r, at, assessAt(at, stalledEvaluation(1, 200*time.Second, at)))
		record(t, r, at+60_000, assessAt(at+60_000))
	}
	ctx := context.Background()
	page1, err := r.store.Incidents(ctx, nil, 2)
	if err != nil || len(page1) != 2 || page1[0].ID <= page1[1].ID {
		t.Fatalf("%v %+v", err, page1)
	}
	page2, _ := r.store.Incidents(ctx, &page1[1].ID, 2)
	page3, _ := r.store.Incidents(ctx, &page2[1].ID, 2)
	if len(page2) != 2 || len(page3) != 1 || page2[0].ID >= page1[1].ID || page3[0].ID >= page2[1].ID {
		t.Fatalf("%+v %+v", page2, page3)
	}
	if many, _ := r.store.Incidents(ctx, nil, 10_000); len(many) > 100 {
		t.Fatal("the page size is capped at 100")
	}
}

func TestOpenIncidentCountsBySeverity(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000, stalledEvaluation(2, 200*time.Second, day+60_000), failedDeliveries(3, day+60_000)))
	got, err := r.store.OpenIncidentCounts(context.Background())
	if err != nil || got[k.Failing] != 1 || got[k.Degraded] != 1 {
		t.Fatalf("%v %v", err, got)
	}
}

func TestPruneRemovesWeekOldBucketsAndResolvedIncidentsButKeepsOpenOnes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	old := day
	record(t, r, old+60_000, assessAt(old+60_000, stalledEvaluation(1, 200*time.Second, old+60_000)))
	record(t, r, old+120_000, assessAt(old+120_000))
	// A condition that stays open past the week.
	missing := func(at clock.Millis) opt {
		return func(e *k.Evidence) {
			s := stage(2, 1)
			s.ObservedAt = at
			s.Outstanding[k.MarketMissing] = 1
			s.OldestDueSince = ptr(at.Plus(-time.Hour))
			e.Collection = s
		}
	}
	record(t, r, old+180_000, assessAt(old+180_000, missing(old+180_000)))
	fresh := day + monitoring.RetentionMs + 10*monitoring.BucketMs
	record(t, r, fresh, assessAt(fresh, missing(fresh)))

	// A row exactly at the cutoff stays.
	n, err := r.store.Prune(ctx, day+monitoring.RetentionMs, 100)
	if err != nil || n.Buckets != 0 {
		t.Fatalf("%v %+v", err, n)
	}
	n, err = r.store.Prune(ctx, fresh, 100)
	if err != nil || n.Buckets != 1 || n.Incidents != 1 {
		t.Fatalf("%v %+v", err, n)
	}
	rest := allIncidents(t, r)
	if len(rest) != 1 || rest[0].ResolvedAt != nil || rest[0].Component != "collection" {
		t.Fatalf("an open incident must outlive retention: %+v", rest)
	}
	if h := history(t, r, fresh, fresh+1); h[0].Coverage == nil {
		t.Fatal("recent history was removed")
	}
	var series int
	if err := pgtest.Connect(t, r.db).QueryRow(ctx, `SELECT count(*) FROM monitoring_bucket_series WHERE bucket_start < $1`, int64(fresh)-monitoring.RetentionMs).Scan(&series); err != nil || series != 0 {
		t.Fatalf("series of a removed bucket must go with it: %d %v", series, err)
	}
}

func TestPruneRespectsTheBatch(t *testing.T) {
	r := newRig(t)
	for i := range 5 {
		at := day + clock.Millis(i)*monitoring.BucketMs
		record(t, r, at+60_000, assessAt(at+60_000))
	}
	n, err := r.store.Prune(context.Background(), day+monitoring.RetentionMs+10*monitoring.BucketMs, 2)
	if err != nil || n.Buckets != 2 {
		t.Fatalf("%v %+v", err, n)
	}
	n, _ = r.store.Prune(context.Background(), day+monitoring.RetentionMs+10*monitoring.BucketMs, 10)
	if n.Buckets != 3 {
		t.Fatalf("%+v", n)
	}
}

func TestTwoRecordersOfTheSameSlotCountItOnce(t *testing.T) {
	r := newRig(t)
	var wg sync.WaitGroup
	applied := make(chan bool, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := r.store.Record(context.Background(), day+60_000, assessAt(day+60_000))
			if err != nil {
				t.Error(err)
			}
			applied <- got.Applied
		}()
	}
	wg.Wait()
	close(applied)
	n := 0
	for a := range applied {
		if a {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d recorders applied the slot", n)
	}
	if h := history(t, r, day, day+monitoring.BucketMs); h[0].Coverage.Samples != 1 {
		t.Fatalf("%+v", h[0].Coverage)
	}
}

func TestConcurrentRecordersWithDifferentSlotsLeaveTheNewestAsTheState(t *testing.T) {
	r := newRig(t)
	var wg sync.WaitGroup
	for i := 1; i <= 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			at := day + clock.Millis(60_000*i)
			if _, err := r.store.Record(context.Background(), at, assessAt(at)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	cur, _ := r.store.Current(context.Background())
	b := history(t, r, day, day+monitoring.BucketMs)[0]
	// Whatever the order the slots arrive in, the state is the newest applied slot and every
	// applied sample is counted once.
	if b.Coverage.Samples < 1 || b.Coverage.Samples > 6 || cur.SampledAt != b.Coverage.LastSampledAt {
		t.Fatalf("%+v current %d", b.Coverage, cur.SampledAt)
	}
	if cur.SampledAt != day+6*60_000 && b.Coverage.Samples == 6 {
		t.Fatalf("all six applied but the state is %d", cur.SampledAt)
	}
}

func TestStoredDataHasNoPersonalColumnsAndNoIdentifiers(t *testing.T) {
	r := newRig(t)
	record(t, r, day+60_000, assessAt(day+60_000, stalledEvaluation(1, 200*time.Second, day+60_000)))
	conn := pgtest.Connect(t, r.db)
	rows, err := conn.Query(context.Background(), `SELECT table_name, column_name FROM information_schema.columns
WHERE table_schema = 'public' AND table_name LIKE 'monitoring\_%' ORDER BY 1, 2`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	allowed := map[string]bool{}
	for _, c := range []string{"id", "last_slot", "sampled_at", "status", "assessment", "bucket_start", "samples", "unknown_samples", "first_sampled_at",
		"last_sampled_at", "max_gap_ms", "series", "last_status", "worst_status", "expected", "current", "outstanding", "oldest_due_age_secs", "outcomes",
		"component", "reason", "severity", "affected", "opened_at", "updated_at", "resolved_at"} {
		allowed[c] = true
	}
	n := 0
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		n++
		if !allowed[column] {
			t.Errorf("%s.%s is not an aggregate column", table, column)
		}
	}
	if n == 0 {
		t.Fatal("no monitoring columns were found")
	}
}
