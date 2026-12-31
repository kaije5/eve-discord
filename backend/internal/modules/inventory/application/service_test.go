package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

// fakeStore is a minimal Store whose failure modes the tests choose. Stock is a single group.
type fakeStore struct {
	records   map[string]application.Record
	writes    int
	afterFn   error // returned after a successful, committed fn (a lost response)
	failWrite error // returned instead of running fn
	failRead  error // returned instead of running a read
	group     inventory.GroupKey
	eligible  uint64
}

type fakeTx struct{ s *fakeStore }

func (t fakeTx) Groups(id.Type) ([]domain.GroupState, uint64, error) {
	held := uint64(0)
	for _, r := range t.s.records {
		held += r.Reservation.Quantity
	}
	return []domain.GroupState{{Key: t.s.group, Eligible: t.s.eligible, ActiveReserved: held}}, 0, nil
}
func (t fakeTx) ByKey(k string) (application.Record, bool) { r, ok := t.s.records[k]; return r, ok }
func (t fakeTx) ByID(rid id.Reservation) (application.Record, bool) {
	for _, r := range t.s.records {
		if r.Reservation.ID == rid {
			return r, true
		}
	}
	return application.Record{}, false
}
func (t fakeTx) Insert(r application.Record)                            { t.s.records[r.Key] = r }
func (t fakeTx) SetState(id.Reservation, inventory.State, clock.Millis) {}

func (s *fakeStore) Read(_ context.Context, _ id.Workspace, fn func(application.View) error) error {
	if s.failRead != nil {
		return s.failRead
	}
	return fn(fakeTx{s})
}

func (s *fakeStore) Write(_ context.Context, _ id.Workspace, fn func(application.Tx) error) error {
	s.writes++
	if s.failWrite != nil {
		return s.failWrite
	}
	if err := fn(fakeTx{s}); err != nil {
		return err
	}
	return s.afterFn
}

func setup() (*application.Service, *fakeStore) {
	st := &fakeStore{records: map[string]application.Record{}, eligible: 10,
		group: inventory.GroupKey{Source: inventory.ManualSource(), LocationID: 1, TypeID: 34}}
	return application.New(st, clock.NewManual(1), id.NewSequence("t"), application.Options{ReservationsEnabled: true}), st
}

func request(st *fakeStore) inventory.ReserveRequest {
	return inventory.ReserveRequest{IdempotencyKey: "k1", OwnerRef: "o", Group: st.group, Quantity: 4}
}

const ws = "cccccccccccccccccccccccccccccccc"

func TestCancelledBeforeStartDoesNothing(t *testing.T) {
	svc, st := setup()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := svc.Reserve(ctx, actors.For(t, ws), request(st))
	if !fault.IsCancellation(err) || fault.IsAmbiguous(err) {
		t.Fatalf("pre-start cancellation is a plain cancellation: %v", err)
	}
	if st.writes != 0 {
		t.Fatal("the store must not be touched")
	}
}

func TestLostResponseIsAmbiguousAndReplayFindsTheCommit(t *testing.T) {
	svc, st := setup()
	st.afterFn = context.DeadlineExceeded // the transaction committed, the caller never heard
	_, err := svc.Reserve(context.Background(), actors.For(t, ws), request(st))
	if !fault.IsAmbiguous(err) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want an ambiguous outcome, got %v", err)
	}
	if len(st.records) != 1 {
		t.Fatal("the hold was committed")
	}
	st.afterFn = nil
	got, err := svc.Reserve(context.Background(), actors.For(t, ws), request(st))
	if err != nil || got.ID != st.records["k1"].Reservation.ID {
		t.Fatalf("replay must return the original reservation: %v %v", got, err)
	}
	if len(st.records) != 1 {
		t.Fatal("replay must not hold a second time")
	}
}

func TestStorageFailureHidesInternals(t *testing.T) {
	svc, st := setup()
	st.failWrite = errors.New("dial tcp 10.1.2.3:5432: password authentication failed for user eve")
	_, err := svc.Reserve(context.Background(), actors.For(t, ws), request(st))
	if !errors.Is(err, inventory.ErrUnavailable) {
		t.Fatalf("want unavailable, got %v", err)
	}
	if strings.Contains(err.Error(), "10.1.2.3") || strings.Contains(err.Error(), "password") {
		t.Fatalf("the message shown to users leaks internals: %q", err.Error())
	}
	var cause interface{ Unwrap() error }
	if !errors.As(err, &cause) || !strings.Contains(errors.Unwrap(err).Error(), "10.1.2.3") {
		t.Fatal("the cause must stay reachable for logs")
	}
}

func TestFreeByTypeFailuresAreTypedAndHideInternals(t *testing.T) {
	svc, st := setup()
	a := actors.For(t, ws)
	st.failRead = errors.New("dial tcp 10.1.2.3:5432: password authentication failed for user eve")
	got, err := svc.FreeByType(context.Background(), a, []id.Type{34})
	if !errors.Is(err, inventory.ErrUnavailable) || got != nil {
		t.Fatalf("a storage failure must be unavailable and carry no guess, got %v, %v", got, err)
	}
	if strings.Contains(err.Error(), "10.1.2.3") || strings.Contains(err.Error(), "password") {
		t.Fatalf("the message leaks internals: %q", err.Error())
	}
	st.failRead = application.ErrWorkspaceGone
	if got, err := svc.FreeByType(context.Background(), a, []id.Type{34}); err != nil || len(got) != 0 {
		t.Fatalf("a deleted workspace has no stock, got %v, %v", got, err)
	}
	st.failRead = nil
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.FreeByType(ctx, a, []id.Type{34}); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context must fail first, got %v", err)
	}
}

func TestFreeByTypeNetsOutHeldUnits(t *testing.T) {
	svc, st := setup()
	a := actors.For(t, ws)
	if _, err := svc.Reserve(context.Background(), a, request(st)); err != nil {
		t.Fatal(err)
	}
	got, err := svc.FreeByType(context.Background(), a, []id.Type{34})
	if err != nil {
		t.Fatal(err)
	}
	if want := []application.FreeGroup{{Key: st.group, Free: 6}}; len(got[34]) != 1 || got[34][0] != want[0] {
		t.Fatalf("got %+v want %+v", got, want)
	}
}
