package app_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/memory"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const ws = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

func rig(t *testing.T, enabled bool) (*app.Stock, *memory.Store, inventory.GroupKey) {
	store := memory.New()
	store.AddWorkspace(actors.Workspace(t, ws))
	g := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(1)), LocationID: 60003760, TypeID: 34}
	if err := store.Observe(actors.Workspace(t, ws), g, 10, 1000); err != nil {
		t.Fatal(err)
	}
	return app.NewStock(store, clock.NewManual(1000), id.NewSequence("app"), enabled), store, g
}

// The read-only consumer type has no way to reserve, release or consume (design goal 1).
func TestAvailabilityConsumerHasNoWriteMethods(t *testing.T) {
	typ := reflect.TypeFor[logapp.Availability]()
	if typ.NumMethod() != 1 || typ.Method(0).Name != "Available" {
		t.Fatalf("methods: %d", typ.NumMethod())
	}
	holds := reflect.TypeFor[logapp.Holds]()
	for i := 0; i < holds.NumMethod(); i++ {
		if n := holds.Method(i).Name; n == "Consume" || n == "Available" {
			t.Fatalf("the allocator must not receive %s", n)
		}
	}
}

func TestAllocationAllOrNothingOverRealInventory(t *testing.T) {
	s, _, g := rig(t, true)
	a := actors.For(t, ws)
	ok := logapp.Line{ID: "l1", Source: g, Quantity: 6}
	tooBig := logapp.Line{ID: "l2", Source: g, Quantity: 6}
	_, err := s.Allocator.Allocate(context.Background(), a, "t1", []logapp.Line{ok, tooBig})
	var ins *inventory.InsufficientError
	if !errors.As(err, &ins) || ins.Available != 4 {
		t.Fatalf("want insufficient with 4 available, got %v", err)
	}
	av, _ := s.Reader.Available(context.Background(), a, g)
	if av.Reserved != 0 || av.Available != 10 {
		t.Fatalf("the first hold must have been given back: %+v", av)
	}
	held, err := s.Allocator.Allocate(context.Background(), a, "t1", []logapp.Line{ok})
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Allocator.Allocate(context.Background(), a, "t1", []logapp.Line{ok})
	if err != nil || again[0].Reservation != held[0].Reservation {
		t.Fatalf("repeating allocation must change nothing: %v %v", again, err)
	}
	av, _ = s.Reader.Available(context.Background(), a, g)
	if av.Reserved != 6 {
		t.Fatalf("one hold expected: %+v", av)
	}
}

func TestConcurrentAllocatorsNeverOversell(t *testing.T) {
	for run := 0; run < 100; run++ {
		s, _, g := rig(t, true)
		a := actors.For(t, ws)
		var wg sync.WaitGroup
		start := make(chan struct{})
		results := make([]error, 4)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, results[i] = s.Allocator.Allocate(context.Background(), a, "t"+string(rune('a'+i)), []logapp.Line{{ID: "l", Source: g, Quantity: 4}})
			}()
		}
		close(start)
		wg.Wait()
		won := 0
		for _, err := range results {
			if err == nil {
				won++
			}
		}
		if won != 2 {
			t.Fatalf("10 units, 4 each: exactly 2 may win, %d did (%v)", won, results)
		}
	}
}

func TestDisabledReservationsStillAnswerAvailability(t *testing.T) {
	s, _, g := rig(t, false)
	a := actors.For(t, ws)
	if _, err := s.Allocator.Allocate(context.Background(), a, "t", []logapp.Line{{ID: "l", Source: g, Quantity: 1}}); !errors.Is(err, inventory.ErrDisabled) {
		t.Fatalf("got %v", err)
	}
	if av, err := s.Reader.Available(context.Background(), a, g); err != nil || av.Available != 10 {
		t.Fatalf("%+v %v", av, err)
	}
}
