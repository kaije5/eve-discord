package monitoring_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	m "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
)

const now clock.Millis = 1_800_057_660_000

func ptr[T any](v T) *T { return &v }

func ago(d time.Duration) *clock.Millis { return ptr(now.Plus(-d)) }

func thresholds() m.Thresholds {
	return m.NewThresholds(300*time.Second, 900*time.Second)
}

// idleStage is a stage with nothing expected.
func idleStage() *m.StageEvidence {
	return &m.StageEvidence{ObservedAt: now, Outstanding: map[m.Reason]uint64{}, Outcomes: map[m.Outcome]uint64{}, DueUnits: map[uint64]clock.Millis{}}
}

// currentStage has n units, all current.
func currentStage(n uint64) *m.StageEvidence {
	e := idleStage()
	e.Expected, e.Current = n, n
	return e
}

// lagging has current+out units, out of them outstanding for reason since age.
func lagging(current, out uint64, reason m.Reason, age time.Duration) *m.StageEvidence {
	e := idleStage()
	e.Expected, e.Current = current+out, current
	e.Outstanding[reason] = out
	e.OldestDueSince = ago(age)
	return e
}

func platformOK() *m.PlatformEvidence {
	return &m.PlatformEvidence{ObservedAt: now, Dependencies: []m.DependencyCheck{
		{Dependency: m.Database, Available: ptr(true), Required: true},
		{Dependency: m.Redis, Available: ptr(true), Required: true},
		{Dependency: m.Gateway, Available: ptr(true), Required: false},
	}}
}

func healthyEvidence() m.Evidence {
	return m.Evidence{Collection: currentStage(1), Evaluation: currentStage(1), Delivery: currentStage(1), Platform: platformOK()}
}

func stageOf(a m.Assessment, s m.Stage) m.StageAssessment {
	for _, st := range a.Stages {
		if st.Stage == s {
			return st
		}
	}
	panic("no stage")
}

func TestNoDemandIsIdleNotUnknown(t *testing.T) {
	a := m.Assess(now, m.Evidence{Collection: idleStage(), Evaluation: idleStage(), Delivery: idleStage(), Platform: platformOK()}, thresholds())
	if a.Status != m.Idle {
		t.Fatalf("status %s", a.Status)
	}
	for _, s := range a.Stages {
		if s.Status != m.Idle {
			t.Errorf("%s: %s", s.Stage, s.Status)
		}
	}
}

func TestMissingEvidenceIsUnknownNeverIdle(t *testing.T) {
	ev := healthyEvidence()
	ev.Evaluation = nil
	ev.Platform = nil
	a := m.Assess(now, ev, thresholds())
	e := stageOf(a, m.Evaluation)
	if e.Status != m.Unknown || len(e.Reasons) != 1 || e.Reasons[0] != m.EvidenceMissing {
		t.Fatalf("%+v", e)
	}
	if a.Platform.Status != m.Unknown || a.Platform.Reasons[0] != m.EvidenceMissing {
		t.Fatalf("%+v", a.Platform)
	}
	if a.Status != m.Unknown {
		t.Fatalf("overall %s", a.Status)
	}
}

func TestQuietButCurrentMarketIsHealthy(t *testing.T) {
	a := m.Assess(now, healthyEvidence(), thresholds())
	if a.Status != m.Healthy || len(a.Reasons) != 0 {
		t.Fatalf("%s %v", a.Status, a.Reasons)
	}
}

// A limit is exceeded only when the age is strictly greater; equal keeps the lower status.
func TestAgeBoundariesAreExclusive(t *testing.T) {
	cases := []struct {
		name  string
		stage m.Stage
		set   func(*m.Evidence, *m.StageEvidence)
		warn  time.Duration
		fail  time.Duration
	}{
		{"collection", m.Collection, func(e *m.Evidence, s *m.StageEvidence) { e.Collection = s }, 600 * time.Second, 900 * time.Second},
		{"evaluation", m.Evaluation, func(e *m.Evidence, s *m.StageEvidence) { e.Evaluation = s }, 0, 120 * time.Second},
		{"delivery", m.Delivery, func(e *m.Evidence, s *m.StageEvidence) { e.Delivery = s }, 0, 300 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			at := func(age time.Duration) m.Status {
				ev := healthyEvidence()
				c.set(&ev, lagging(1, 1, m.AlertPending, age))
				return stageOf(m.Assess(now, ev, thresholds()), c.stage).Status
			}
			if c.warn > 0 {
				if got := at(c.warn); got != m.Healthy {
					t.Errorf("at warn: %s", got)
				}
				if got := at(c.warn + time.Millisecond); got != m.Degraded {
					t.Errorf("past warn: %s", got)
				}
			}
			if got := at(c.fail); c.warn == 0 && got != m.Healthy {
				t.Errorf("at fail: %s", got)
			}
			if got := at(c.fail + time.Millisecond); got != m.Failing {
				t.Errorf("past fail: %s", got)
			}
		})
	}
}

func TestPlatformOverdueWarnsAfterTenMinutesAndRequiredDownFailsEvenWhenIdle(t *testing.T) {
	ev := healthyEvidence()
	ev.Platform.OldestDueSince = ago(600 * time.Second)
	if got := m.Assess(now, ev, thresholds()).Platform.Status; got != m.Healthy {
		t.Fatalf("at limit: %s", got)
	}
	ev.Platform.OldestDueSince = ago(600*time.Second + time.Millisecond)
	p := m.Assess(now, ev, thresholds()).Platform
	if p.Status != m.Degraded || p.Reasons[0] != m.PlatformWorkOverdue {
		t.Fatalf("%+v", p)
	}
	idle := m.Evidence{Collection: idleStage(), Evaluation: idleStage(), Delivery: idleStage(), Platform: platformOK()}
	idle.Platform.Dependencies[1].Available = ptr(false)
	a := m.Assess(now, idle, thresholds())
	if a.Platform.Status != m.Failing || a.Status != m.Failing {
		t.Fatalf("%+v", a)
	}
}

func TestOptionalDependencyDownDegradesAndUnreadableIsUnknown(t *testing.T) {
	ev := healthyEvidence()
	ev.Platform.Dependencies[2].Available = ptr(false)
	if got := m.Assess(now, ev, thresholds()).Platform; got.Status != m.Degraded || got.Reasons[0] != m.DependencyUnavailable {
		t.Fatalf("%+v", got)
	}
	ev = healthyEvidence()
	ev.Platform.Dependencies[2].Available = nil
	got := m.Assess(now, ev, thresholds()).Platform
	if got.Status != m.Unknown || got.Reasons[0] != m.EvidenceMissing {
		t.Fatalf("%+v", got)
	}
	// An unreadable dependency hides a mere overdue warning, but never a required outage.
	ev.Platform.OldestDueSince = ago(time.Hour)
	if got := m.Assess(now, ev, thresholds()).Platform.Status; got != m.Unknown {
		t.Fatalf("overdue + unreadable: %s", got)
	}
	ev.Platform.Dependencies[0].Available = ptr(false)
	if got := m.Assess(now, ev, thresholds()).Platform.Status; got != m.Failing {
		t.Fatalf("required down: %s", got)
	}
}

func TestOverallPriorityFailingUnknownDegraded(t *testing.T) {
	ev := healthyEvidence()
	ev.Collection = lagging(1, 1, m.MarketStale, 700*time.Second) // degraded
	if got := m.Assess(now, ev, thresholds()).Status; got != m.Degraded {
		t.Fatalf("%s", got)
	}
	ev.Evaluation = nil
	if got := m.Assess(now, ev, thresholds()).Status; got != m.Unknown {
		t.Fatalf("%s", got)
	}
	ev.Delivery = lagging(1, 1, m.DeliveryOverdue, 400*time.Second)
	if got := m.Assess(now, ev, thresholds()).Status; got != m.Failing {
		t.Fatalf("%s", got)
	}
}

func TestStaleEvidenceIsUnknownWithOriginalTimestamps(t *testing.T) {
	ev := healthyEvidence()
	old := now.Plus(-121 * time.Second)
	ev.Delivery = currentStage(2)
	ev.Delivery.ObservedAt = old
	ev.Delivery.LastSuccess = ptr(old)
	s := stageOf(m.Assess(now, ev, thresholds()), m.Delivery)
	if s.Status != m.Unknown || s.Reasons[0] != m.EvidenceStale || *s.ObservedAt != old || *s.LastSuccess != old {
		t.Fatalf("%+v", s)
	}
	ev.Delivery.ObservedAt = now.Plus(-120 * time.Second)
	if got := stageOf(m.Assess(now, ev, thresholds()), m.Delivery).Status; got != m.Healthy {
		t.Fatalf("at the limit: %s", got)
	}
}

func TestBrokenPartitionIsUnknown(t *testing.T) {
	for name, mut := range map[string]func(*m.StageEvidence){
		"sum differs":              func(e *m.StageEvidence) { e.Expected = 5 },
		"due work without a time":  func(e *m.StageEvidence) { e.OldestDueSince = nil },
		"time without due work":    func(e *m.StageEvidence) { e.Outstanding = map[m.Reason]uint64{}; e.Expected = e.Current },
		"waiting reason with time": func(e *m.StageEvidence) { e.Outstanding = map[m.Reason]uint64{m.AlertWaitingInputs: 1} },
		"units disagree with oldest": func(e *m.StageEvidence) {
			e.DueUnits = map[uint64]clock.Millis{1: *ago(10 * time.Second)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ev := healthyEvidence()
			e := lagging(1, 1, m.AlertPending, 30*time.Second)
			mut(e)
			ev.Evaluation = e
			s := stageOf(m.Assess(now, ev, thresholds()), m.Evaluation)
			if s.Status != m.Unknown || s.Reasons[0] != m.EvidenceInconsistent {
				t.Fatalf("%+v", s)
			}
		})
	}
	// Overflow is inconsistency too, not wrap-around.
	e := idleStage()
	e.Expected = 1
	e.Outstanding[m.AlertPending] = ^uint64(0)
	e.Outstanding[m.AlertDemandMissing] = 2
	ev := healthyEvidence()
	ev.Evaluation = e
	if s := stageOf(m.Assess(now, ev, thresholds()), m.Evaluation); s.Reasons[0] != m.EvidenceInconsistent {
		t.Fatalf("%+v", s)
	}
}

func TestWaitingIsReportedButNeverOverdue(t *testing.T) {
	e := idleStage()
	e.Expected, e.Current = 3, 1
	e.Outstanding[m.AlertWaitingInputs] = 2
	ev := healthyEvidence()
	ev.Evaluation = e
	s := stageOf(m.Assess(now, ev, thresholds()), m.Evaluation)
	if s.Status != m.Healthy || s.OldestDueAgeSecs != nil || s.Reasons[0] != m.AlertWaitingInputs {
		t.Fatalf("%+v", s)
	}
}

func TestLaggingStageListsOutstandingReasonsAndAge(t *testing.T) {
	ev := healthyEvidence()
	ev.Evaluation = lagging(2, 3, m.AlertPending, 200*time.Second+900*time.Millisecond)
	s := stageOf(m.Assess(now, ev, thresholds()), m.Evaluation)
	if s.Status != m.Failing || *s.OldestDueAgeSecs != 200 || *s.Expected != 5 || *s.Current != 2 || s.Outstanding[m.AlertPending] != 3 {
		t.Fatalf("%+v", s)
	}
}

func TestTerminalFailuresWarnButNeverMaskWorseStatus(t *testing.T) {
	ev := healthyEvidence()
	d := currentStage(4)
	d.Outcomes[m.Failed] = 1
	d.Outcomes[m.Unconfirmed] = 2
	ev.Delivery = d
	s := stageOf(m.Assess(now, ev, thresholds()), m.Delivery)
	if s.Status != m.Degraded || len(s.Reasons) != 2 || s.Reasons[0] != m.DeliveryFailed || s.Reasons[1] != m.DeliveryUnconfirmed {
		t.Fatalf("%+v", s)
	}
	// Rejected and suppressed never degrade.
	d2 := currentStage(4)
	d2.Outcomes[m.Rejected] = 2
	d2.Outcomes[m.Suppressed] = 2
	ev.Delivery = d2
	if got := stageOf(m.Assess(now, ev, thresholds()), m.Delivery).Status; got != m.Healthy {
		t.Fatalf("rejected: %s", got)
	}
	// Idle with failures warns; failing stays failing.
	d3 := idleStage()
	d3.Outcomes[m.Failed] = 1
	ev.Delivery = d3
	if got := stageOf(m.Assess(now, ev, thresholds()), m.Delivery).Status; got != m.Degraded {
		t.Fatalf("idle: %s", got)
	}
	d4 := lagging(1, 1, m.DeliveryOverdue, 400*time.Second)
	d4.Outcomes[m.Failed] = 1
	ev.Delivery = d4
	if got := stageOf(m.Assess(now, ev, thresholds()), m.Delivery).Status; got != m.Failing {
		t.Fatalf("failing: %s", got)
	}
}

func TestScheduledRetriesAndInFlightSendsAreWaiting(t *testing.T) {
	for _, r := range []m.Reason{m.DeliveryRetryScheduled, m.DeliveryInFlight, m.AlertWaitingInputs} {
		if !r.IsWaiting() {
			t.Errorf("%s should be waiting", r)
		}
	}
	for _, r := range []m.Reason{m.DeliveryOverdue, m.AlertPending, m.MarketStale} {
		if r.IsWaiting() {
			t.Errorf("%s should not be waiting", r)
		}
	}
}

func TestAssessmentReasonsAreSortedByEnumOrderWithoutDuplicates(t *testing.T) {
	ev := healthyEvidence()
	ev.Collection = lagging(1, 1, m.MarketStale, 700*time.Second)
	ev.Delivery = lagging(1, 1, m.DeliveryOverdue, 400*time.Second)
	ev.Evaluation = lagging(1, 1, m.AlertPending, 10*time.Second)
	a := m.Assess(now, ev, thresholds())
	var got []string
	for _, r := range a.Reasons {
		got = append(got, string(r))
	}
	if strings.Join(got, ",") != "market_stale,delivery_overdue" {
		t.Fatalf("%v", got)
	}
}

func TestDueUnitIDIsStableFNV1a(t *testing.T) {
	if m.DueUnitID() != 0xcbf29ce484222325 {
		t.Fatal("empty hash is the FNV offset basis")
	}
	if m.DueUnitID(1, 2) == m.DueUnitID(2, 1) || m.DueUnitID(1) == m.DueUnitID(1, 0) {
		t.Fatal("parts must distinguish")
	}
	// Pinned to values computed outside Go (FNV-1a over little-endian bytes): stored units are
	// compared with these ids across the cutover.
	if got := m.DueUnitID(1); got != 0x89cd31291d2aefa4 {
		t.Fatalf("DueUnitID(1) = %#x", got)
	}
	if got := m.DueUnitID(10, 20, -1); got != 0x0b4f3b56aeae9053 {
		t.Fatalf("DueUnitID(10,20,-1) = %#x", got)
	}
}

// --- incidents ---

func TestHealthySystemAsksForNoIncidentAndReadsEveryComponent(t *testing.T) {
	r := m.IncidentReport(m.Assess(now, healthyEvidence(), thresholds()))
	if len(r.Signals) != 0 || strings.Join(r.Readable, ",") != "collection,evaluation,delivery,platform" {
		t.Fatalf("%+v", r)
	}
}

func TestStalledStageOpensOneSignalPerReasonWithItsCount(t *testing.T) {
	ev := healthyEvidence()
	e := lagging(2, 3, m.AlertPending, 200*time.Second)
	e.Outstanding[m.AlertBaselineOutdated] = 0
	ev.Evaluation = e
	r := m.IncidentReport(m.Assess(now, ev, thresholds()))
	if len(r.Signals) != 1 {
		t.Fatalf("%+v", r.Signals)
	}
	s := r.Signals[0]
	if s.Component != "evaluation" || s.Reason != m.AlertPending || s.Severity != m.Failing || s.Affected != 3 {
		t.Fatalf("%+v", s)
	}
}

func TestWaitingAndEvidenceReasonsNeverBecomeIncidents(t *testing.T) {
	ev := healthyEvidence()
	e := lagging(1, 1, m.AlertPending, 200*time.Second)
	e.Outstanding[m.AlertWaitingInputs] = 1
	e.Expected++
	ev.Evaluation = e
	r := m.IncidentReport(m.Assess(now, ev, thresholds()))
	for _, s := range r.Signals {
		if s.Reason.IsWaiting() {
			t.Fatalf("%+v", s)
		}
	}
}

func TestUnknownComponentIsNotReadableSoItCannotClearAnIncident(t *testing.T) {
	ev := healthyEvidence()
	ev.Evaluation = nil
	ev.Platform = nil
	r := m.IncidentReport(m.Assess(now, ev, thresholds()))
	if strings.Join(r.Readable, ",") != "collection,delivery" || len(r.Signals) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestTerminalDeliveryWarningsAreDegradedWithOutcomeCounts(t *testing.T) {
	ev := healthyEvidence()
	d := currentStage(5)
	d.Outcomes[m.Failed] = 3
	d.Outcomes[m.Unconfirmed] = 2
	ev.Delivery = d
	r := m.IncidentReport(m.Assess(now, ev, thresholds()))
	if len(r.Signals) != 2 || r.Signals[0].Reason != m.DeliveryFailed || r.Signals[0].Affected != 3 || r.Signals[0].Severity != m.Degraded ||
		r.Signals[1].Reason != m.DeliveryUnconfirmed || r.Signals[1].Affected != 2 {
		t.Fatalf("%+v", r.Signals)
	}
}

func TestFailedWarningStaysDegradedWhileTheStageFailsForAnotherReason(t *testing.T) {
	ev := healthyEvidence()
	d := lagging(1, 2, m.DeliveryOverdue, 400*time.Second)
	d.Outcomes[m.Failed] = 1
	ev.Delivery = d
	r := m.IncidentReport(m.Assess(now, ev, thresholds()))
	got := map[m.Reason]m.Status{}
	for _, s := range r.Signals {
		got[s.Reason] = s.Severity
	}
	if got[m.DeliveryOverdue] != m.Failing || got[m.DeliveryFailed] != m.Degraded {
		t.Fatalf("%+v", got)
	}
}

func TestRequiredDependencyDownIsAPlatformIncidentCountingDependencies(t *testing.T) {
	ev := healthyEvidence()
	ev.Platform.Dependencies[0].Available = ptr(false)
	ev.Platform.Dependencies[1].Available = ptr(false)
	r := m.IncidentReport(m.Assess(now, ev, thresholds()))
	if len(r.Signals) != 1 || r.Signals[0].Component != "platform" || r.Signals[0].Affected != 2 || r.Signals[0].Severity != m.Failing {
		t.Fatalf("%+v", r.Signals)
	}
	ev = healthyEvidence()
	ev.Platform.OldestDueSince = ago(time.Hour)
	r = m.IncidentReport(m.Assess(now, ev, thresholds()))
	if len(r.Signals) != 1 || r.Signals[0].Reason != m.PlatformWorkOverdue || r.Signals[0].Affected != 1 {
		t.Fatalf("%+v", r.Signals)
	}
}

// --- carrying a backlog's age across samples ---

func unitStage(age time.Duration, units ...uint64) *m.StageEvidence {
	e := lagging(1, uint64(len(units)), m.AlertPending, age)
	for _, u := range units {
		e.DueUnits[u] = *ago(age)
	}
	return e
}

func TestANewerSnapshotCannotResetABacklog(t *testing.T) {
	ev := healthyEvidence()
	ev.Evaluation = unitStage(200*time.Second, 7)
	first := m.Assess(now, ev, thresholds())
	later := now.Plus(60 * time.Second)
	ev2 := m.Evidence{Evaluation: unitStage(10*time.Second, 7)}
	ev2.Evaluation.ObservedAt = later
	ev2.Evaluation.DueUnits[7] = later.Plus(-10 * time.Second)
	ev2.Evaluation.OldestDueSince = ptr(later.Plus(-10 * time.Second))
	m.CarryDueSince(&ev2, first, later)
	if got := *ev2.Evaluation.OldestDueSince; got != now.Plus(-200*time.Second) {
		t.Fatalf("carried %d", got)
	}
}

func TestCarryingNeedsContinuityAndTheSameUnit(t *testing.T) {
	ev := healthyEvidence()
	ev.Evaluation = unitStage(200*time.Second, 7)
	prev := m.Assess(now, ev, thresholds())

	// At exactly 150 s the earlier age is still carried; beyond it, it cannot be vouched for.
	at := now.Plus(150 * time.Second)
	edge := unitStage(10*time.Second, 7)
	edge.DueUnits[7] = at.Plus(-10 * time.Second)
	edge.OldestDueSince = ptr(at.Plus(-10 * time.Second))
	atEdge := m.Evidence{Evaluation: edge}
	m.CarryDueSince(&atEdge, prev, at)
	if *atEdge.Evaluation.OldestDueSince != now.Plus(-200*time.Second) {
		t.Fatal("not carried at the continuity limit")
	}
	later := now.Plus(150*time.Second + time.Millisecond)
	e := unitStage(10*time.Second, 7)
	e.DueUnits[7] = later.Plus(-10 * time.Second)
	e.OldestDueSince = ptr(later.Plus(-10 * time.Second))
	gap := m.Evidence{Evaluation: e}
	m.CarryDueSince(&gap, prev, later)
	if *gap.Evaluation.OldestDueSince != later.Plus(-10*time.Second) {
		t.Fatal("carried across a gap")
	}
	// A previous sample from the future is ignored.
	future := m.Evidence{Evaluation: unitStage(10*time.Second, 7)}
	m.CarryDueSince(&future, prev, now.Plus(-time.Second))
	if *future.Evaluation.OldestDueSince != *ago(10 * time.Second) {
		t.Fatal("carried from the future")
	}
	// A new unit does not inherit the age of one that finished.
	other := m.Evidence{Evaluation: unitStage(10*time.Second, 99)}
	m.CarryDueSince(&other, prev, now)
	if *other.Evaluation.OldestDueSince != *ago(10 * time.Second) {
		t.Fatal("a new unit inherited an age")
	}
	// A stage that names no units keeps its own age; a missing stage changes nothing.
	plain := m.Evidence{Evaluation: lagging(1, 1, m.AlertPending, 5*time.Second), Collection: nil}
	m.CarryDueSince(&plain, prev, now)
	if *plain.Evaluation.OldestDueSince != *ago(5 * time.Second) {
		t.Fatal("changed a stage without units")
	}
}

func TestOldestRemainingUnitSetsTheStageAge(t *testing.T) {
	ev := healthyEvidence()
	ev.Evaluation = unitStage(200*time.Second, 1, 2)
	ev.Evaluation.DueUnits[2] = *ago(100 * time.Second)
	prev := m.Assess(now, ev, thresholds())
	later := now.Plus(60 * time.Second)
	e := lagging(1, 1, m.AlertPending, 5*time.Second)
	e.DueUnits[2] = later.Plus(-5 * time.Second)
	e.OldestDueSince = ptr(later.Plus(-5 * time.Second))
	next := m.Evidence{Evaluation: e}
	m.CarryDueSince(&next, prev, later)
	if *next.Evaluation.OldestDueSince != *ago(100 * time.Second) {
		t.Fatalf("%d", *next.Evaluation.OldestDueSince)
	}
}

// --- wire form: the stored assessment is the Rust serde form ---

const u64Max = ^uint64(0)

func TestAssessmentJSONMatchesTheRustWireForm(t *testing.T) {
	ev := healthyEvidence()
	e := lagging(2, 3, m.AlertPending, 200*time.Second)
	e.Outstanding[m.AlertDemandMissing] = 1
	e.Expected++
	e.DueUnits[u64Max-7] = *ago(200 * time.Second)
	e.DueUnits[5] = *ago(300 * time.Second)
	e.OldestDueSince = ago(300 * time.Second)
	e.LastSuccess = ago(time.Hour)
	ev.Evaluation = e
	d := currentStage(1)
	d.Crossings = ptr(uint64(4))
	d.Outcomes[m.Unconfirmed] = 1
	d.Outcomes[m.Sent] = 3
	ev.Delivery = d
	ev.Platform.LastESISuccess = ago(time.Minute)
	b, err := json.Marshal(m.Assess(now, ev, thresholds()))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"checked_at":1800057660000,"status":"failing","reasons":["alert_pending","alert_demand_missing","delivery_unconfirmed"],"stages":[` +
		`{"stage":"collection","status":"healthy","reasons":[],"expected":1,"current":1,"outstanding":{},"oldest_due_age_secs":null,"last_success":null,"outcomes":{},"observed_at":1800057660000},` +
		`{"stage":"evaluation","status":"failing","reasons":["alert_pending","alert_demand_missing"],"expected":6,"current":2,"outstanding":{"alert_pending":3,"alert_demand_missing":1},"oldest_due_age_secs":300,"last_success":1800054060000,"outcomes":{},"observed_at":1800057660000,"due_units":{"5":1800057360000,"18446744073709551608":1800057460000}},` +
		`{"stage":"delivery","status":"degraded","reasons":["delivery_unconfirmed"],"expected":1,"current":1,"outstanding":{},"oldest_due_age_secs":null,"last_success":null,"outcomes":{"sent":3,"unconfirmed":1},"observed_at":1800057660000,"crossings":4}],` +
		`"platform":{"status":"healthy","reasons":[],"dependencies":[{"dependency":"sqlite","available":true,"required":true},{"dependency":"redis","available":true,"required":true},{"dependency":"gateway","available":true,"required":false}],"oldest_due_age_secs":null,"last_esi_success":1800057600000,"observed_at":1800057660000}}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
	var back m.Assessment
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	again, _ := json.Marshal(back)
	if string(again) != want {
		t.Fatalf("round trip changed it:\n%s", again)
	}
	if back.Stages[1].DueUnits[u64Max-7] != *ago(200 * time.Second) {
		t.Fatal("a large unit id lost precision")
	}
}

func TestLabelsMatchTheWireNames(t *testing.T) {
	for s, want := range map[m.Stage]string{m.Collection: "collection", m.Evaluation: "evaluation", m.Delivery: "delivery"} {
		if string(s) != want {
			t.Errorf("%s", s)
		}
	}
	if string(m.Database) != "sqlite" || string(m.Redis) != "redis" || string(m.Gateway) != "gateway" {
		t.Fatal("dependency wire names")
	}
	if m.PlatformComponent != "platform" {
		t.Fatal("platform component")
	}
}
