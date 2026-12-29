package application

import (
	"context"
	"errors"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
)

const (
	attentionLink   = "/app/industry"
	attentionDetail = "The job has finished. Collect the output in game, then record the delivery. Until then it is not stock."
)

// Overviewer is what the Today source needs: the plans of one workspace.
type Overviewer interface {
	Overview(ctx context.Context, ws id.Workspace) (industry.Overview, error)
}

// Attention is industry's source for the Today page (L02, ADR 0039): jobs whose end time passed and
// whose output was not delivered. That output is not stock until the pilot records it.
type Attention struct{ console Overviewer }

// NewAttention returns the source.
func NewAttention(console Overviewer) *Attention { return &Attention{console: console} }

// Module names the source in Today's report.
func (*Attention) Module() string { return "industry" }

// Items reads the actor's plans. Anything that goes wrong is attention.ErrUnavailable with no
// cause text.
func (a *Attention) Items(ctx context.Context, act actor.Actor) ([]attention.Item, error) {
	o, err := a.console.Overview(ctx, act.Workspace())
	switch {
	case err == nil:
		return AttentionItems(o.Plans), nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	}
	return nil, attention.ErrUnavailable
}

// AttentionItems are the Today items of a list of plans: one per finished, undelivered job.
func AttentionItems(plans []industry.PlanView) []attention.Item {
	var items []attention.Item
	for _, p := range plans {
		if p.Status != industry.Finished {
			continue
		}
		detail := attentionDetail
		// The evidence prints the end time the way the Rust reference did (`Some(900)` or `None`):
		// a snooze stored with it keeps matching across the cutover.
		end := "None"
		if p.EndsAt != nil {
			end = "Some(" + strconv.FormatInt(int64(*p.EndsAt), 10) + ")"
		}
		items = append(items, attention.Item{
			Key: "industry:finished:" + p.ID, Source: "industry", Band: attention.NeedsNow, Rank: 0,
			Due: p.EndsAt, Title: p.Name, Detail: &detail, Link: attentionLink, Evidence: "finished;end=" + end,
		})
	}
	return items
}
