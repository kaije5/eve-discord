package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const ws = "dddddddddddddddddddddddddddddddd"

// holds is the consumer's own double of the capability it uses.
type holds struct {
	reserved  []inventory.ReserveRequest
	released  []id.Reservation
	releaseOK []bool // whether the context of each release was still live
	answer    func(inventory.ReserveRequest) (inventory.Reservation, error)
	n         int
	failRel   func(id.Reservation) error // optional: makes a release fail
}

func (h *holds) Reserve(_ context.Context, _ actor.Actor, r inventory.ReserveRequest) (inventory.Reservation, error) {
	h.reserved = append(h.reserved, r)
	return h.answer(r)
}

func (h *holds) Release(ctx context.Context, _ actor.Actor, rid id.Reservation) error {
	h.released = append(h.released, rid)
	h.releaseOK = append(h.releaseOK, ctx.Err() == nil)
	if h.failRel != nil {
		return h.failRel(rid)
	}
	return nil
}

func rid(n int) id.Reservation {
	r, _ := id.ParseReservation(strings.Repeat(string(rune('a'+n)), 32))
	return r
}

func group() inventory.GroupKey {
	return inventory.GroupKey{Source: inventory.ManualSource(), LocationID: 9, TypeID: 34}
}

func TestKeyAndOwnerFollowTheRustReference(t *testing.T) {
	h := &holds{answer: func(r inventory.ReserveRequest) (inventory.Reservation, error) {
		return inventory.Reservation{ID: rid(0), Group: r.Group, Quantity: r.Quantity, State: inventory.Active}, nil
	}}
	held, err := application.NewAllocator(h).Allocate(context.Background(), actors.For(t, ws), "t1", []application.Line{{ID: "l1", Revision: 2, Source: group(), Quantity: 5}})
	if err != nil || len(held) != 1 || held[0].Revision != 2 {
		t.Fatalf("%v %v", held, err)
	}
	if got := h.reserved[0]; got.IdempotencyKey != "logistics:t1:l1:2" || got.OwnerRef != "trip:t1:line:l1" || got.Quantity != 5 {
		t.Fatalf("request = %+v", got)
	}
}

func TestAllOrNothingGivesBackEarlierHoldsWithALiveContext(t *testing.T) {
	calls := 0
	h := &holds{answer: func(r inventory.ReserveRequest) (inventory.Reservation, error) {
		calls++
		if calls == 2 {
			return inventory.Reservation{}, &inventory.InsufficientError{Available: 3}
		}
		return inventory.Reservation{ID: rid(calls), State: inventory.Active}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := []application.Line{{ID: "l1", Source: group(), Quantity: 1}, {ID: "l2", Source: group(), Quantity: 9}}
	_, err := application.NewAllocator(h).Allocate(ctx, actors.For(t, ws), "t1", lines)
	var ins *inventory.InsufficientError
	if !errors.As(err, &ins) || ins.Available != 3 {
		t.Fatalf("the refusal must come through unchanged: %v", err)
	}
	if len(h.released) != 1 || h.released[0] != rid(1) {
		t.Fatalf("released %v", h.released)
	}
}

func TestAFailedGiveBackIsReportedAndKeptForRetry(t *testing.T) {
	calls := 0
	h := &holds{answer: func(r inventory.ReserveRequest) (inventory.Reservation, error) {
		calls++
		if calls == 3 {
			return inventory.Reservation{}, &inventory.InsufficientError{Available: 1}
		}
		return inventory.Reservation{ID: rid(calls), State: inventory.Active}, nil
	}}
	broken := errors.New("storage down")
	h.failRel = func(r id.Reservation) error {
		if r == rid(1) {
			return broken
		}
		return nil
	}
	lines := []application.Line{{ID: "l1", Source: group(), Quantity: 1}, {ID: "l2", Source: group(), Quantity: 1}, {ID: "l3", Source: group(), Quantity: 9}}
	al := application.NewAllocator(h)
	_, err := al.Allocate(context.Background(), actors.For(t, ws), "t1", lines)
	var cl *application.CleanupError
	if !errors.As(err, &cl) {
		t.Fatalf("the unfinished cleanup must be returned: %v", err)
	}
	if len(cl.Unreleased) != 1 || cl.Unreleased[0] != rid(1) {
		t.Fatalf("unreleased %v", cl.Unreleased)
	}
	var ins *inventory.InsufficientError
	if !errors.As(err, &ins) {
		t.Fatalf("the allocation failure must stay visible: %v", err)
	}
	if strings.Contains(err.Error(), "storage down") {
		t.Fatalf("the message must not repeat the storage cause: %v", err)
	}
	// The healthy hold was released once; the broken one was retried before giving up.
	var tries int
	for _, r := range h.released {
		if r == rid(1) {
			tries++
		}
	}
	if tries != 3 {
		t.Fatalf("release attempts for the broken hold: %d", tries)
	}
	// Later the storage recovers and the kept list is retried.
	h.failRel = nil
	left := al.ReleaseAll(context.Background(), actors.For(t, ws), cl.Unreleased)
	if len(left) != 0 {
		t.Fatalf("still unreleased: %v", left)
	}
}

func TestGiveBackSurvivesACancelledCaller(t *testing.T) {
	calls := 0
	ctx, cancel := context.WithCancel(context.Background())
	h := &holds{answer: func(r inventory.ReserveRequest) (inventory.Reservation, error) {
		calls++
		if calls == 2 {
			cancel() // the caller goes away while the second line is being held
			return inventory.Reservation{}, context.Canceled
		}
		return inventory.Reservation{ID: rid(1), State: inventory.Active}, nil
	}}
	lines := []application.Line{{ID: "l1", Source: group(), Quantity: 1}, {ID: "l2", Source: group(), Quantity: 1}}
	if _, err := application.NewAllocator(h).Allocate(ctx, actors.For(t, ws), "t1", lines); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(h.releaseOK) != 1 || !h.releaseOK[0] {
		t.Fatalf("give-back must use a context that is not cancelled: %v", h.releaseOK)
	}
}

func TestReleasedReservationMovesTheLineToTheNextRevisionAtMostThreeTimes(t *testing.T) {
	h := &holds{answer: func(r inventory.ReserveRequest) (inventory.Reservation, error) {
		state := inventory.Released
		if strings.HasSuffix(r.IdempotencyKey, ":2") {
			state = inventory.Active
		}
		return inventory.Reservation{ID: rid(1), State: state}, nil
	}}
	held, err := application.NewAllocator(h).Allocate(context.Background(), actors.For(t, ws), "t1", []application.Line{{ID: "l1", Source: group(), Quantity: 1}})
	if err != nil || held[0].Revision != 2 || len(h.reserved) != 3 {
		t.Fatalf("held=%v err=%v tries=%d", held, err, len(h.reserved))
	}
	never := &holds{answer: func(inventory.ReserveRequest) (inventory.Reservation, error) {
		return inventory.Reservation{ID: rid(1), State: inventory.Released}, nil
	}}
	_, err = application.NewAllocator(never).Allocate(context.Background(), actors.For(t, ws), "t1", []application.Line{{ID: "l1", Source: group(), Quantity: 1}})
	if !errors.Is(err, application.ErrGaveUp) || len(never.reserved) != 4 {
		t.Fatalf("err=%v tries=%d", err, len(never.reserved))
	}
}

type reader struct{ avail map[uint64]uint64 }

func (r reader) Available(_ context.Context, _ actor.Actor, g inventory.GroupKey) (inventory.Availability, error) {
	return inventory.Availability{Available: r.avail[g.LocationID]}, nil
}

func TestSuggestUsesOnlyTheReadCapability(t *testing.T) {
	a, b := group(), group()
	b.LocationID = 10
	fits, err := application.Suggest(context.Background(), reader{map[uint64]uint64{9: 2, 10: 7}}, actors.For(t, ws), 5, []inventory.GroupKey{a, b})
	if err != nil || fits[0].Fits || !fits[1].Fits || fits[1].Available != 7 {
		t.Fatalf("%v %v", fits, err)
	}
}

// Reserve is what the trip service uses: the holds made before a failure come back with the
// error and nothing is released, because the service queues each release durably first.
func TestReserveReturnsTheHoldsMadeBeforeAFailureAndReleasesNothing(t *testing.T) {
	calls := 0
	h := &holds{answer: func(r inventory.ReserveRequest) (inventory.Reservation, error) {
		calls++
		if calls == 3 {
			return inventory.Reservation{}, &inventory.InsufficientError{Available: 1}
		}
		return inventory.Reservation{ID: rid(calls), State: inventory.Active}, nil
	}}
	lines := []application.Line{{ID: "l1", Revision: 4, Source: group(), Quantity: 1}, {ID: "l2", Source: group(), Quantity: 1}, {ID: "l3", Source: group(), Quantity: 9}}
	made, err := application.NewAllocator(h).Reserve(context.Background(), actors.For(t, ws), "t1", lines)
	var ins *inventory.InsufficientError
	if !errors.As(err, &ins) || ins.Available != 1 {
		t.Fatalf("the refusal must come through unchanged: %v", err)
	}
	if len(made) != 2 || made[0].Line.ID != "l1" || made[0].Revision != 4 || made[1].Reservation != rid(2) {
		t.Fatalf("made = %+v", made)
	}
	if len(h.released) != 0 {
		t.Fatalf("Reserve must not release anything: %v", h.released)
	}
}
