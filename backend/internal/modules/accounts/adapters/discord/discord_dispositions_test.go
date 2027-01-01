package discord_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

// These tests close G08 coverage rows for the Rust render tests (modules/accounts/src/discord/render.rs).

func TestEveryReplyFitsADiscordEmbed(t *testing.T) {
	g := newRig()
	g.acc.linked = &domain.LinkedCharacter{Character: id.NewCharacter(77), Name: "Test Pilot"}
	replies := []platform.Reply{g.command(alice, "eve-help"), g.command(alice, "eve-profile"), g.command(alice, "eve-logout"),
		g.command(alice, "eve-test-notification"), g.command(alice, "eve-delete-account")}
	done := g.press(alice, replies[4].Buttons[0].CustomID)
	replies = append(replies, done)
	for i, r := range replies {
		if n := utf8.RuneCountInString(r.Title); n == 0 || n > 256 {
			t.Errorf("reply %d: title of %d characters", i, n)
		}
		if n := utf8.RuneCountInString(strings.Join(r.Lines, "\n")); n > 4000 {
			t.Errorf("reply %d: %d characters of text", i, n)
		}
	}
}

func TestTheLogoutResultHandlesZeroAndMany(t *testing.T) {
	for n, want := range map[uint32]string{0: "no linked", 2: "2"} {
		g := newRig()
		g.acc.logoutN = n
		prompt := g.command(alice, "eve-logout")
		done := g.press(alice, prompt.Buttons[0].CustomID)
		if !strings.Contains(strings.ToLower(text(done)), want) {
			t.Errorf("%d unlinked: %q lacks %q", n, text(done), want)
		}
	}
}

func TestTheProfileOfAnUnlinkedUserSaysHowToLink(t *testing.T) {
	g := newRig()
	shown := text(g.command(alice, "eve-profile"))
	for _, want := range []string{"/eve-login", "/eve-test-notification"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the unlinked profile lacks %q: %q", want, shown)
		}
	}
}

func TestTheDeletionConfirmationSaysWhatGoesAndWhatStaysAndTheResultHidesInternals(t *testing.T) {
	g := newRig()
	prompt := g.command(alice, "eve-delete-account")
	if len(prompt.Buttons) != 2 || !prompt.Buttons[0].Danger {
		t.Fatalf("buttons %+v", prompt.Buttons)
	}
	shown := strings.ToLower(text(prompt))
	for _, word := range []string{"character", "alerts", "notification", "cannot be undone", "backups"} {
		if !strings.Contains(shown, word) {
			t.Errorf("the confirmation lacks %q: %q", word, shown)
		}
	}
	done := strings.ToLower(text(g.press(alice, prompt.Buttons[0].CustomID)))
	if !strings.Contains(done, "deleted") || strings.Contains(done, "row") {
		t.Errorf("deletion result: %q", done)
	}
}

func TestTheLogoutAndTestConfirmationsKeepAlertsAndExplainWhatHappens(t *testing.T) {
	g := newRig()
	logout := g.command(alice, "eve-logout")
	if len(logout.Buttons) != 2 || !logout.Buttons[0].Danger || !strings.Contains(strings.ToLower(text(logout)), "alerts") {
		t.Errorf("logout confirmation: %+v", logout)
	}
	test := g.command(alice, "eve-test-notification")
	shown := strings.ToLower(text(test))
	if len(test.Buttons) != 2 || !strings.Contains(shown, "private message") || !strings.Contains(shown, "notifications") {
		t.Errorf("test confirmation: %+v", test)
	}
	if g.acc.count("logout") != 0 || g.acc.count("test:consent") != 0 {
		t.Fatalf("a confirmation ran the action: %v", g.acc.calls)
	}
}

func TestTheDashboardReplyForALinkedCallerDoesNotSayAnyCharacterWillDo(t *testing.T) {
	g := withDashboard()
	g.acc.linked = &domain.LinkedCharacter{Character: id.NewCharacter(77), Name: "Test Pilot"}
	shown := strings.ToLower(text(g.command(alice, "eve-dashboard")))
	if strings.Contains(shown, "another character of yours") || !strings.Contains(shown, "linked to the same workspace") {
		t.Fatalf("dashboard reply: %q", shown)
	}
}
