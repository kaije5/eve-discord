package monitoring_test

import (
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	m "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
)

// pendingAt is an evaluation stage sampled at t with one unit due for age.
func pendingAt(t clock.Millis, unit uint64, age time.Duration) m.Evidence {
	e := lagging(1, 1, m.AlertPending, 0)
	due := t.Plus(-age)
	e.ObservedAt = t
	e.DueUnits[unit] = due
	e.OldestDueSince = &due
	ev := healthyEvidence()
	ev.Evaluation = e
	return ev
}

func oldestOf(ev m.Evidence) *clock.Millis { return ev.Evaluation.OldestDueSince }

func TestAClearedBacklogStartsOver(t *testing.T) {
	prev := m.Assess(now, pendingAt(now, 7, 200*time.Second), thresholds())
	later := now.Plus(60 * time.Second)
	cleared := healthyEvidence()
	m.CarryDueSince(&cleared, prev, later)
	if oldestOf(cleared) != nil {
		t.Fatal("a cleared stage gained an age")
	}
	// The next backlog is measured from its own start, not from the old one.
	healthy := m.Assess(later, cleared, thresholds())
	again := later.Plus(60 * time.Second)
	next := pendingAt(again, 7, 3*time.Second)
	m.CarryDueSince(&next, healthy, again)
	if got := *oldestOf(next); got != again.Plus(-3*time.Second) {
		t.Fatalf("the new backlog inherited the old age: %d", got)
	}
}

func TestCarryingSurvivesSeveralSamplesInARow(t *testing.T) {
	prev := m.Assess(now, pendingAt(now, 7, 200*time.Second), thresholds())
	for _, secs := range []int{60, 120, 180} {
		at := now.Plus(time.Duration(secs) * time.Second)
		ev := pendingAt(at, 7, 5*time.Second)
		m.CarryDueSince(&ev, prev, at)
		if got := *oldestOf(ev); got != now.Plus(-200*time.Second) {
			t.Fatalf("t=%d: carried %d", secs, got)
		}
		prev = m.Assess(at, ev, thresholds())
	}
}

func TestSteadyTurnoverNeverBuildsAnAge(t *testing.T) {
	// Every minute one unit finishes and the next falls due: nothing waits more than 5 s.
	prev := m.Assess(now, pendingAt(now, 0, 5*time.Second), thresholds())
	for i := uint64(1); i <= 20; i++ {
		at := now.Plus(time.Duration(i) * 60 * time.Second)
		ev := pendingAt(at, i, 5*time.Second)
		m.CarryDueSince(&ev, prev, at)
		if got := *oldestOf(ev); got != at.Plus(-5*time.Second) {
			t.Fatalf("unit %d: stage age grew: due %d", i, got)
		}
		prev = m.Assess(at, ev, thresholds())
		if age := stageOf(prev, m.Evaluation).OldestDueAgeSecs; age == nil || *age != 5 {
			t.Fatalf("unit %d: reported age %v, want 5", i, age)
		}
	}
}

func TestTheProviderAgeWinsWhenItIsOlder(t *testing.T) {
	prev := m.Assess(now, pendingAt(now, 7, 30*time.Second), thresholds())
	at := now.Plus(60 * time.Second)
	ev := pendingAt(at, 7, 500*time.Second)
	m.CarryDueSince(&ev, prev, at)
	if got := *oldestOf(ev); got != at.Plus(-500*time.Second) {
		t.Fatalf("the younger earlier age replaced the provider's older one: %d", got)
	}
}

func TestOnlyTheStageThatWasOverdueIsCarriedAndItsPartitionStaysValid(t *testing.T) {
	prev := m.Assess(now, pendingAt(now, 7, 200*time.Second), thresholds())
	at := now.Plus(60 * time.Second)
	ev := healthyEvidence()
	ev.Evaluation = pendingAt(at, 7, 10*time.Second).Evaluation
	ev.Delivery = lagging(1, 1, m.DeliveryUnconfirmed, 0)
	ev.Delivery.ObservedAt = at
	due := at.Plus(-5 * time.Second)
	ev.Delivery.DueUnits[9] = due
	ev.Delivery.OldestDueSince = &due
	m.CarryDueSince(&ev, prev, at)
	if got := *ev.Delivery.OldestDueSince; got != due {
		t.Fatalf("delivery was not overdue before but carried %d", got)
	}
	a := m.Assess(at, ev, thresholds())
	eval := stageOf(a, m.Evaluation)
	if eval.Status == m.Unknown {
		t.Fatal("carrying broke the partition")
	}
	if eval.OldestDueAgeSecs == nil || *eval.OldestDueAgeSecs != 260 {
		t.Fatalf("carried age %v, want 260", eval.OldestDueAgeSecs)
	}
}

func TestAPreviousStageWithoutUnitsChangesNothing(t *testing.T) {
	prev := m.Assess(now, pendingAt(now, 7, 200*time.Second), thresholds())
	for i := range prev.Stages {
		prev.Stages[i].DueUnits = nil
	}
	at := now.Plus(60 * time.Second)
	ev := pendingAt(at, 7, 10*time.Second)
	m.CarryDueSince(&ev, prev, at)
	if got := *oldestOf(ev); got != at.Plus(-10*time.Second) {
		t.Fatalf("carried from a stage without units: %d", got)
	}
	ev.Evaluation = nil
	m.CarryDueSince(&ev, prev, at)
	if ev.Evaluation != nil {
		t.Fatal("a missing stage appeared")
	}
}
