package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func summary(id string, phase domain.Phase, custody uint64) application.TripSummary {
	return application.TripSummary{ID: id, Name: "Jita run", Phase: phase, CustodyOpen: custody > 0, UpdatedAt: 1_700_000_000_000, InCustody: custody}
}

func TestGoodsInCustodyNeedYouNow(t *testing.T) {
	items := application.AttentionItems([]application.TripSummary{summary("t1", domain.InTransit, 40)})
	if len(items) != 1 {
		t.Fatalf("%d items, want 1", len(items))
	}
	it := items[0]
	if it.Band != attention.NeedsNow || it.Key != "logistics:custody:t1" || it.Link != "/app/logistics/trips" || it.Title != "Jita run" || it.Source != "logistics" {
		t.Fatalf("item: %+v", it)
	}
	if it.Evidence != "InTransit;custody=40" {
		t.Fatalf("evidence %q: a snooze made against the Rust form would no longer match", it.Evidence)
	}
	if it.ObservedAt == nil || *it.ObservedAt != 1_700_000_000_000 || it.Detail == nil {
		t.Fatalf("observed %v detail %v", it.ObservedAt, it.Detail)
	}
}

func TestEvidenceChangesWhenTheCustodyChanges(t *testing.T) {
	a := application.AttentionItems([]application.TripSummary{summary("t1", domain.InTransit, 40)})
	b := application.AttentionItems([]application.TripSummary{summary("t1", domain.PartiallyDelivered, 10)})
	if a[0].Evidence == b[0].Evidence {
		t.Fatalf("a snooze would survive a change: %q", a[0].Evidence)
	}
}

func TestNothingInCustodyMeansNoItem(t *testing.T) {
	items := application.AttentionItems([]application.TripSummary{summary("t1", domain.Reconciled, 0), summary("t2", domain.Allocated, 0)})
	if len(items) != 0 {
		t.Fatalf("%d items, want none", len(items))
	}
}

func TestACancelledTripStillHoldingGoodsIsListed(t *testing.T) {
	items := application.AttentionItems([]application.TripSummary{summary("t1", domain.Cancelled, 3)})
	if len(items) != 1 || items[0].Evidence != "Cancelled;custody=3" {
		t.Fatalf("items: %+v", items)
	}
}

type lister struct {
	trips []application.TripSummary
	err   error
}

func (l lister) List(context.Context, actor.Actor) ([]application.TripSummary, error) {
	return l.trips, l.err
}

func TestTheSourceNamesItselfAndHidesTheCauseOfAFailure(t *testing.T) {
	act := actors.For(t, ws)
	good := application.NewAttention(lister{trips: []application.TripSummary{summary("t1", domain.InTransit, 5)}})
	if good.Module() != "logistics" {
		t.Fatalf("module %q", good.Module())
	}
	if items, err := good.Items(context.Background(), act); err != nil || len(items) != 1 {
		t.Fatalf("items %v err %v", items, err)
	}
	broken := application.NewAttention(lister{err: errors.New("pq: password authentication failed for user")})
	if _, err := broken.Items(context.Background(), act); !errors.Is(err, attention.ErrUnavailable) {
		t.Fatalf("err = %v, want attention.ErrUnavailable with no cause", err)
	}
	cancelled := application.NewAttention(lister{err: context.Canceled})
	if _, err := cancelled.Items(context.Background(), act); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller must stay cancelled: %v", err)
	}
}
