package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const grantID = "0123456789abcdef0123456789abcdef"

func view(t *testing.T, status domain.Status) application.View {
	t.Helper()
	g, err := id.ParseGrant(grantID)
	if err != nil {
		t.Fatal(err)
	}
	return application.View{ID: g, Character: id.NewCharacter(1), Status: status, Scopes: []string{"esi-secret.scope"}}
}

func TestAGrantNeedingReauthorizationNeedsYouNow(t *testing.T) {
	items := application.AttentionItems([]application.View{view(t, domain.NeedsReauth)})
	if len(items) != 1 {
		t.Fatalf("items: %+v", items)
	}
	i := items[0]
	if i.Band != attention.NeedsNow || i.Key != "grants:reauth:"+grantID || i.Link != "/app/settings" || i.Source != "grants" || i.Evidence != "reauth" {
		t.Fatalf("item: %+v", i)
	}
	if strings.Contains(i.Title+*i.Detail, "esi-") {
		t.Fatalf("a scope reached the text: %+v", i)
	}
}

func TestAHealthyGrantHasNoItemAndRecoveryRemovesIt(t *testing.T) {
	if n := len(application.AttentionItems([]application.View{view(t, domain.Active)})); n != 0 {
		t.Fatalf("%d items for an active grant", n)
	}
	down := application.AttentionItems([]application.View{view(t, domain.NeedsReauth)})
	up := application.AttentionItems([]application.View{view(t, domain.Active)})
	if len(down) != 1 || len(up) != 0 {
		t.Fatalf("down=%d up=%d", len(down), len(up))
	}
}

type lister struct {
	views []application.View
	err   error
	seen  actor.Actor
}

func (l *lister) List(_ context.Context, a actor.Actor) ([]application.View, error) {
	l.seen = a
	return l.views, l.err
}

func TestTheSourceReadsTheActorsGrantsAndHidesTheCause(t *testing.T) {
	a := actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	l := &lister{views: []application.View{view(t, domain.NeedsReauth)}}
	src := application.NewAttention(l)
	if src.Module() != "grants" {
		t.Fatalf("module %q", src.Module())
	}
	items, err := src.Items(context.Background(), a)
	if err != nil || len(items) != 1 || l.seen.Workspace() != a.Workspace() {
		t.Fatalf("%v %v", items, err)
	}
	l.err = errors.New("pq: password authentication failed")
	if _, err := src.Items(context.Background(), a); !errors.Is(err, attention.ErrUnavailable) || strings.Contains(err.Error(), "password") {
		t.Fatalf("err %v", err)
	}
	l.err = context.Canceled
	if _, err := src.Items(context.Background(), a); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller must stay cancelled: %v", err)
	}
}

// Mirrors the Rust attention tests (modules/grants/src/attention.rs): a source that is stale, rate
// limited or failing is worth a look; a source that is fine or that waits for reconnecting is not.
func TestASourceThatIsNotOkIsWorthALookAndKeepsItsLastCompleteTime(t *testing.T) {
	last := clock.Millis(1234)
	v := view(t, domain.Active)
	v.Sources = []application.SyncRow{
		{Source: "a", State: "ok"},
		{Source: "b", State: "stale", LastCompleteAt: &last},
		{Source: "c", State: "rate_limited"},
		{Source: "d", State: "upstream_error"},
		{Source: "e", State: "reauth_required"},
	}
	items := application.AttentionItems([]application.View{v})
	if len(items) != 3 {
		t.Fatalf("%+v", items)
	}
	want := []struct{ key, title, evidence string }{
		{"grants:sync:" + grantID + ":b", "The b data is out of date", "stale"},
		{"grants:sync:" + grantID + ":c", "The c data is waiting on EVE's rate limit", "rate_limited"},
		{"grants:sync:" + grantID + ":d", "The d data hit an error from EVE", "upstream_error"},
	}
	for i, w := range want {
		g := items[i]
		if g.Key != w.key || g.Title != w.title || g.Evidence != w.evidence || g.Band != attention.WorthALook || g.Rank != 5 || g.Link != "/app/settings" || g.Source != "grants" || g.Detail == nil {
			t.Fatalf("%d: %+v", i, g)
		}
	}
	if items[0].ObservedAt == nil || *items[0].ObservedAt != last || items[1].ObservedAt != nil {
		t.Fatalf("observed: %+v", items)
	}
}

func TestAGrantThatNeedsReauthShowsOnlyThatItemNotItsSources(t *testing.T) {
	v := view(t, domain.NeedsReauth)
	v.Sources = []application.SyncRow{{Source: "a", State: "stale"}}
	if items := application.AttentionItems([]application.View{v}); len(items) != 1 || items[0].Evidence != "reauth" {
		t.Fatalf("%+v", items)
	}
}
