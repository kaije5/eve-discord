package pgstore_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

// These tests close G08 coverage rows for Rust service tests that service_test.go does not pin.

func TestCancellingBurnsADiscordStateAndAWebState(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	login, err := r.svc.BeginLogin(ctx, id.NewDiscordUser(1))
	if err != nil {
		t.Fatal(err)
	}
	state := stateOf(t, login)
	r.svc.CancelLogin(ctx, state)
	if _, err := r.svc.CompleteLogin(ctx, state, "code"); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
		t.Fatalf("a cancelled Discord state completed: %v", err)
	}
	web, err := r.svc.BeginWebLogin(ctx, netip.MustParseAddr("192.0.2.1"), "")
	if err != nil {
		t.Fatal(err)
	}
	wstate := stateOf(t, web.URL)
	r.svc.CancelLogin(ctx, wstate)
	if _, err := r.svc.CompleteWebLogin(ctx, wstate, "c", web.Binding.Reveal()); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
		t.Fatalf("a cancelled web state completed: %v", err)
	}
	if r.identity.Calls() != 0 {
		t.Fatal("EVE was called for a cancelled state")
	}
}

func TestACorruptStoredStateIsRefusedWithoutCallingIdentity(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if _, err := r.oneTime.Put(ctx, "login:bad", "{not json", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.CompleteLogin(ctx, "bad", "code"); !errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
		t.Fatalf("err = %v", err)
	}
	if r.identity.Calls() != 0 {
		t.Fatal("EVE was called for a corrupt state")
	}
}

func TestTheLoginLifetimeIsTheConfiguredOne(t *testing.T) {
	if got := newRig(t, nil).svc.LoginTTL(); got != 10*time.Minute {
		t.Fatalf("login ttl = %v", got)
	}
}

func TestTheAlertCountIsAskedForByWorkspaceForTheDashboardAndTheProfile(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	user := id.NewDiscordUser(1)
	ws, err := r.svc.DiscordWorkspace(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Dashboard(ctx, as(ws), ws); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Profile(ctx, user); err != nil {
		t.Fatal(err)
	}
	if len(r.alerts.Asked) != 2 || r.alerts.Asked[0] != ws || r.alerts.Asked[1] != ws {
		t.Fatalf("asked for %v, want the workspace twice", r.alerts.Asked)
	}
}

func TestUserMessagesHaveNoLongDigitRunsAndNoInternalText(t *testing.T) {
	all := []*domain.Error{
		domain.ErrRateLimited, domain.ErrInvalidOrExpiredLogin, domain.ErrCharacterOwnedByAnotherUser, domain.ErrConsentRequired,
		domain.TestTooSoon(40 * time.Second), domain.Identity(fault.Authentication), domain.Identity(fault.TransientInfra),
		domain.StoreFailure(errors.New("deadlock detected at 1234567")),
	}
	for _, e := range all {
		m := e.UserMessage()
		if m == "" {
			t.Errorf("%v has no message", e)
		}
		for _, internal := range []string{"Store", "storage", "deadlock", "Identity(", "identity provider"} {
			if strings.Contains(m, internal) {
				t.Errorf("%q leaks %q", m, internal)
			}
		}
		run := 0
		for _, ch := range m {
			if ch >= '0' && ch <= '9' {
				run++
			} else {
				run = 0
			}
			if run >= 6 {
				t.Errorf("long digit run in %q", m)
				break
			}
		}
	}
}

func TestRemovalsStayPendingWhileNoListenerCanAct(t *testing.T) {
	r := newRig(t, func(d *application.Deps, _ *application.Config) { d.Listeners = nil })
	ctx := context.Background()
	mustLinked(t, r, 1, 100, "ha")
	if n, err := r.svc.Logout(ctx, user(1)); err != nil || n != 1 {
		t.Fatalf("logout = %d %v", n, err)
	}
	if err := r.svc.RunPendingRemovals(ctx); err != nil {
		t.Fatal(err)
	}
	if rem, _ := r.store.PendingRemovals(ctx); len(rem) != 1 {
		t.Fatalf("with no listener the removal must wait, got %v", rem)
	}
	if len(r.hooks.Removed) != 0 {
		t.Fatalf("a listener that does not exist was told: %v", r.hooks.Removed)
	}
}

func TestACharacterSoldAndLinkedThroughDiscordNotifiesTheOldWorkspace(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	old := mustLinked(t, r, 1, 100, "ha")
	// Another player proves control with a different owner: the character moves.
	r.identity.Set(claim(100, "Test Pilot", "hb"))
	login, err := r.svc.BeginLogin(ctx, user(2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.CompleteLogin(ctx, stateOf(t, login), "code"); err != nil {
		t.Fatal(err)
	}
	now, _, _ := r.store.DiscordWorkspace(ctx, user(2))
	if now == old {
		t.Fatal("the character did not move to the buyer's workspace")
	}
	if len(r.hooks.Removed) != 1 || r.hooks.Removed[0].Workspace != old || r.hooks.Removed[0].Character != id.NewCharacter(100) {
		t.Fatalf("listener told %+v, want the old workspace and the character", r.hooks.Removed)
	}
	if rem, _ := r.store.PendingRemovals(ctx); len(rem) != 0 {
		t.Fatalf("the removal was not cleared: %v", rem)
	}
}

func TestTheWorkspaceRecordNamesItsDiscordUserOnlyForThatWorkspace(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	mine := mustLinked(t, r, 1, 100, "ha")
	rec, err := r.store.Workspace(ctx, mine)
	if err != nil || rec == nil || rec.Discord == nil || *rec.Discord != user(1) {
		t.Fatalf("own workspace: %+v %v", rec, err)
	}
	stranger, _ := id.ParseWorkspace("cccccccccccccccccccccccccccccccc")
	if rec, err := r.store.Workspace(ctx, stranger); err != nil || rec != nil {
		t.Fatalf("a stranger's workspace answered %+v %v", rec, err)
	}
}
