package application

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

const (
	// attentionHorizon: a deadline is shown from this long before it falls.
	attentionHorizon = 24 * time.Hour
	attentionLink    = "/app/logistics/obligations"
)

// Overviewer is what the Today source needs: the obligations of one workspace.
type Overviewer interface {
	Overview(ctx context.Context, a actor.Actor) (Overview, error)
}

// Attention is contracts' source for the Today page (ADR 0039): accepted obligations whose
// deadline is within a day or past, and contracts whose records need a look.
type Attention struct {
	console Overviewer
	clk     clock.Clock
}

// NewAttention returns the source.
func NewAttention(console Overviewer, clk clock.Clock) *Attention {
	return &Attention{console: console, clk: clk}
}

// Module names the source in Today's report.
func (*Attention) Module() string { return "contracts" }

// Items reads the actor's obligations. A switched-off module is attention.ErrDisabled; anything
// else that goes wrong is attention.ErrUnavailable with no cause text.
func (a *Attention) Items(ctx context.Context, act actor.Actor) ([]attention.Item, error) {
	o, err := a.console.Overview(ctx, act)
	switch {
	case err == nil:
		return AttentionItems(o, a.clk.Now()), nil
	case errors.Is(err, ErrDisabled):
		return nil, attention.ErrDisabled
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	}
	return nil, attention.ErrUnavailable
}

// AttentionItems are the items of an overview at now.
func AttentionItems(o Overview, now clock.Millis) []attention.Item {
	var items []attention.Item
	for _, ob := range o.Obligations {
		live := ob.Phase == "open" || ob.Phase == "expired" || ob.Phase == "in_progress" || ob.Phase == "overdue"
		late := ob.Phase == "overdue" || ob.Phase == "expired"
		observed := ob.UpdatedAt
		if live && ob.DeadlineAt != nil && (late || *ob.DeadlineAt <= now.Plus(attentionHorizon)) {
			deadline := *ob.DeadlineAt
			detail := "The deadline is close."
			if late {
				detail = "The deadline has passed."
			}
			items = append(items, attention.Item{Key: "contracts:deadline:" + ob.ID, Source: "contracts", Band: attention.NeedsNow,
				Rank: 0, Due: &deadline, Title: ob.Title, Detail: &detail, Link: attentionLink, ObservedAt: &observed,
				Evidence: "deadline=" + strconv.FormatInt(int64(deadline), 10) + ";" + ob.Phase})
		}
		var reasons []string
		if ob.Vanished && ob.Phase != "closed" {
			reasons = append(reasons, "EVE no longer lists this contract.")
		}
		if ob.EvidenceConflict {
			reasons = append(reasons, "The acceptance records disagree.")
		}
		if ob.Reconciliation == "needs_review" {
			reasons = append(reasons, "The goods have not been reconciled; review it.")
		}
		if len(reasons) > 0 {
			detail := strings.Join(reasons, " ")
			items = append(items, attention.Item{Key: "contracts:review:" + ob.ID, Source: "contracts", Band: attention.WorthALook,
				Rank: 5, Title: ob.Title, Detail: &detail, Link: attentionLink, ObservedAt: &observed,
				Evidence: strings.Join(reasons, "|")})
		}
	}
	return items
}
