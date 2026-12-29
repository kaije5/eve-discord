package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

const attentionLink = "/app/settings"

// Lister is what the Today source needs: the grants of one workspace.
type Lister interface {
	List(ctx context.Context, a actor.Actor) ([]View, error)
}

// Attention is grants' source for the Today page (ADR 0039): permissions that need the pilot to
// reconnect. Nothing here shows a token or a scope. L02 also listed sources whose sync was stale,
// rate limited or failing; this module records no per-source sync state yet, so those items have
// nothing to read and are not produced (see the project status).
type Attention struct{ console Lister }

// NewAttention returns the source.
func NewAttention(console Lister) *Attention { return &Attention{console: console} }

// Module names the source in Today's report.
func (*Attention) Module() string { return "grants" }

// Items reads the actor's grants. Anything that goes wrong is attention.ErrUnavailable with no
// cause text; a cancelled caller stays cancelled.
func (a *Attention) Items(ctx context.Context, act actor.Actor) ([]attention.Item, error) {
	views, err := a.console.List(ctx, act)
	switch {
	case err == nil:
		return AttentionItems(views), nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	}
	return nil, attention.ErrUnavailable
}

// AttentionItems are the items of a grant list: one per grant that needs reauthorisation.
func AttentionItems(grants []View) []attention.Item {
	var items []attention.Item
	for _, g := range grants {
		if g.Status != domain.NeedsReauth {
			continue
		}
		detail := "EVE stopped accepting it, so its data is not updating. Reconnect it in Settings."
		items = append(items, attention.Item{Key: "grants:reauth:" + g.ID.String(), Source: "grants", Band: attention.NeedsNow, Rank: 0,
			Title: "A character's EVE permission needs reconnecting", Detail: &detail, Link: attentionLink, Evidence: "reauth"})
	}
	return items
}
