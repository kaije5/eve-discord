package pgstore_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
)

// The same partial delivery sent from four places counts once, and different next steps read from
// the same view cannot add up to more than was collected. The first is the replay rule; the second
// is the version check plus the constraint the table itself carries.
func TestPartialDeliveriesRaceWithoutLosingOrDoubleCountingGoods(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 50))
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	line := v.Lines[0].ID
	must(r.svc.Collect(bg, r.a, line, 0, 50, application.Web))

	race := func(calls ...func() error) []error {
		start := make(chan struct{})
		out := make([]error, len(calls))
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; out[i] = call() }()
		}
		close(start)
		wg.Wait()
		return out
	}

	same := func() error { _, err := r.svc.Deliver(bg, r.a, line, 0, 20, application.Web); return err }
	for i, err := range race(same, same, same, same) {
		if err != nil {
			t.Fatalf("delivery %d of the same step: %v", i, err)
		}
	}
	if n := r.count(`SELECT delivered FROM logistics_lines WHERE line_id = $1`, line); n != 20 {
		t.Fatalf("delivered %d, want 20", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_events WHERE kind = 'delivered'`); n != 1 {
		t.Fatalf("delivered events = %d, want 1", n)
	}

	// Two ways on from 20 delivered, and a loss of 25 on top of them: at most 50 were collected.
	results := race(
		func() error { _, err := r.svc.Deliver(bg, r.a, line, 20, 30, application.Web); return err },
		func() error { _, err := r.svc.Deliver(bg, r.a, line, 20, 50, application.Web); return err },
		func() error { _, err := r.svc.Resolve(bg, r.a, line, 0, 25, true, application.Web); return err },
	)
	for _, err := range results {
		if err != nil && !errors.Is(err, application.ErrConflict) && !errors.As(err, new(application.Invalid)) {
			t.Fatalf("a losing step must say the trip changed or the value is invalid, got %v", err)
		}
	}
	if n := r.count(`SELECT (delivered + returned + lost - collected)::int FROM logistics_lines WHERE line_id = $1`, line); n > 0 {
		t.Fatalf("custody exceeds what was collected by %d", n)
	}
}

// Two recoveries started together (two processes at a restart) release a queued reservation once.
func TestPendingReleasesRunOnceWhenTwoRecoveriesRace(t *testing.T) {
	r := setup(t)
	r.inv.set(group(tritanium, char), 100)
	v := r.trip()
	v = r.addLine(v, outbound(tritanium, char, 60))
	v = must(r.svc.Allocate(bg, r.a, v.ID, v.Version))
	rid := must(pendingReservation(r, v))
	r.exec(`INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ($1, $2)`, wsA, rid)

	start := make(chan struct{})
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() { <-start; errs <- r.svc.RecoverPendingReleases(bg) }()
	}
	close(start)
	for i := 0; i < 4; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM logistics_pending_releases`); n != 0 {
		t.Fatalf("pending releases left: %d", n)
	}
	if r.inv.state(rid) != inventory.Released || r.inv.count(inventory.Released) != 1 {
		t.Fatalf("state %v, released %d", r.inv.state(rid), r.inv.count(inventory.Released))
	}
}
