package application

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

const attentionLink = "/app/planning"

// Lister is what the Today source needs: the goals of one workspace, refreshed. Reading goals
// refreshes them first (ADR 0037), so the exceptions are current; this is the read-triggered
// planning refresh Today uses.
type Lister interface {
	Overview(ctx context.Context, a actor.Actor) (Overview, error)
}

// Attention is planning's source for the Today page (ADR 0039): the exceptions of active goals.
type Attention struct{ console Lister }

// NewAttention returns the source.
func NewAttention(console Lister) *Attention { return &Attention{console: console} }

// Module names the source in Today's report.
func (*Attention) Module() string { return "planning" }

// Items reads (and so refreshes) the actor's goals. Anything that goes wrong is
// attention.ErrUnavailable with no cause text; a cancelled caller stays cancelled.
func (a *Attention) Items(ctx context.Context, act actor.Actor) ([]attention.Item, error) {
	ov, err := a.console.Overview(ctx, act)
	switch {
	case err == nil:
		return AttentionItems(ov.Goals), nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	}
	return nil, attention.ErrUnavailable
}

// AttentionItems are the items of a goal list: one per exception of an active goal.
func AttentionItems(goals []GoalView) []attention.Item {
	var items []attention.Item
	for _, g := range goals {
		if g.State != GoalActive {
			continue
		}
		for _, e := range g.Exceptions {
			var revision uint32
			var line *LinePosition
			for i := range g.Lines {
				if g.Lines[i].LineNo == e.LineNo {
					revision, line = g.Lines[i].Revision, &g.Lines[i]
					break
				}
			}
			kind, detail := "missed", "A pickup you committed to was missed. Replan the line to wait again or to buy."
			if e.Kind == CommittedOutdated {
				kind, detail = "outdated", "A suggestion you committed to no longer matches the goal. Check it before relying on it."
				if d, ok := boughtNowBuilt(g, line); ok {
					detail = d
				}
			}
			d := detail
			items = append(items, attention.Item{Key: fmt.Sprintf("planning:%s:%d:%s", g.ID, e.LineNo, kind), Source: "planning",
				Band: attention.Blocked, Rank: 0, Title: g.Name, Detail: &d, Link: attentionLink,
				Evidence: fmt.Sprintf("%s;rev=%d", kind, revision)})
		}
	}
	return items
}

// boughtNowBuilt words the commitment a build tree leaves behind when a part flips from buy to
// build: the pilot committed to buying, and the line now has a goal that builds the part.
func boughtNowBuilt(g GoalView, line *LinePosition) (string, bool) {
	if line == nil || line.Policy != domain.Build {
		return "", false
	}
	for _, s := range g.Suggestions {
		if s.LineNo == line.LineNo && s.Kind == Shopping && s.Status == Committed && s.LineRevision != line.Revision {
			return fmt.Sprintf("You committed to buy %d of item %d. The plan now builds it; goods that arrive still count.", s.Quantity, s.TypeID), true
		}
	}
	return "", false
}
