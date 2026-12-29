package application

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

const attentionLink = "/app/logistics/trips"

// Lister is what the Today source needs: the summaries of one workspace's trips.
type Lister interface {
	List(ctx context.Context, a actor.Actor) ([]TripSummary, error)
}

// Attention is logistics' source for the Today page (ADR 0039): trips whose collected goods are
// still with the pilot.
type Attention struct{ console Lister }

// NewAttention returns the source.
func NewAttention(console Lister) *Attention { return &Attention{console: console} }

// Module names the source in Today's report.
func (*Attention) Module() string { return "logistics" }

// Items reads the actor's trips. Anything that goes wrong is attention.ErrUnavailable with no cause
// text; a cancelled caller stays cancelled.
func (a *Attention) Items(ctx context.Context, act actor.Actor) ([]attention.Item, error) {
	trips, err := a.console.List(ctx, act)
	switch {
	case err == nil:
		return AttentionItems(trips), nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	}
	return nil, attention.ErrUnavailable
}

// debugName is the name the Rust reference printed for a phase. It is part of the evidence a
// snooze was made against, so it stays as it was: a snooze made before the switch still holds.
func debugName(p domain.Phase) string {
	switch p {
	case domain.Draft:
		return "Draft"
	case domain.Allocated:
		return "Allocated"
	case domain.PartiallyPickedUp:
		return "PartiallyPickedUp"
	case domain.InTransit:
		return "InTransit"
	case domain.PartiallyDelivered:
		return "PartiallyDelivered"
	case domain.Reconciled:
		return "Reconciled"
	}
	return "Cancelled"
}

// AttentionItems are the items of a trip list: one per trip with goods in custody.
func AttentionItems(trips []TripSummary) []attention.Item {
	var items []attention.Item
	for _, t := range trips {
		if !t.CustodyOpen || t.InCustody == 0 {
			continue
		}
		detail := fmt.Sprintf("%d units are in your custody. Deliver them, return them to stock or mark them lost.", t.InCustody)
		observed := t.UpdatedAt
		items = append(items, attention.Item{Key: "logistics:custody:" + t.ID, Source: "logistics", Band: attention.NeedsNow,
			Rank: 1, Title: t.Name, Detail: &detail, Link: attentionLink, ObservedAt: &observed,
			Evidence: fmt.Sprintf("%s;custody=%d", debugName(t.Phase), t.InCustody)})
	}
	return items
}
