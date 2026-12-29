package discord_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/discord"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

type fakeAccounts struct {
	mu          sync.Mutex
	admitErr    error
	loginErr    error
	logoutN     uint32
	logoutErr   error
	deleteErr   error
	testOutcome application.TestOutcome
	testErr     error
	profile     application.Profile
	linked      *domain.LinkedCharacter

	calls []string
}

func (f *fakeAccounts) note(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeAccounts) count(s string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == s {
			n++
		}
	}
	return n
}

func (f *fakeAccounts) AdmitCommand(id.DiscordUser) error { f.note("admit"); return f.admitErr }
func (f *fakeAccounts) BeginLogin(context.Context, id.DiscordUser) (string, error) {
	f.note("login")
	return "https://login.example.test/authorize?state=abc", f.loginErr
}
func (f *fakeAccounts) Logout(context.Context, id.DiscordUser) (uint32, error) {
	f.note("logout")
	return f.logoutN, f.logoutErr
}
func (f *fakeAccounts) DeleteAccount(context.Context, id.DiscordUser) (uint64, error) {
	f.note("delete")
	return 3, f.deleteErr
}
func (f *fakeAccounts) Profile(context.Context, id.DiscordUser) (application.Profile, error) {
	f.note("profile")
	return f.profile, nil
}
func (f *fakeAccounts) SendTestNotification(_ context.Context, _ id.DiscordUser, consent bool) (application.TestOutcome, error) {
	if consent {
		f.note("test:consent")
	} else {
		f.note("test:no-consent")
	}
	return f.testOutcome, f.testErr
}
func (f *fakeAccounts) LinkedCharacter(context.Context, id.DiscordUser) (*domain.LinkedCharacter, error) {
	f.note("linked")
	return f.linked, nil
}
func (f *fakeAccounts) Scopes() []string        { return []string{"esi-a.v1"} }
func (f *fakeAccounts) LoginTTL() time.Duration { return 10 * time.Minute }

// prompts is a one-time store whose entries can be made to expire.
type prompts struct {
	mu sync.Mutex
	m  map[string]string
}

func (p *prompts) Put(_ context.Context, k, v string, _ time.Duration) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.m[k]; ok {
		return false, nil
	}
	p.m[k] = v
	return true, nil
}

func (p *prompts) Take(_ context.Context, k string) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v, ok := p.m[k]
	delete(p.m, k)
	return v, ok, nil
}

func (p *prompts) expireAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.m = map[string]string{}
}

type seq struct{ n int }

func (s *seq) next() (string, error) { s.n++; return "n" + string(rune('a'+s.n)) + "xyz", nil }

type rig struct {
	acc *fakeAccounts
	p   *prompts
	r   *discord.Router
}

func newRig() *rig {
	acc := &fakeAccounts{logoutN: 1, testOutcome: application.TestDelivered}
	p := &prompts{m: map[string]string{}}
	s := &seq{}
	return &rig{acc: acc, p: p, r: discord.New(acc, p, s.next, 60*time.Second)}
}

var (
	alice = id.NewDiscordUser(1001)
	bob   = id.NewDiscordUser(2002)
)

func (g *rig) command(user id.DiscordUser, name string) platform.Reply {
	return g.r.Handle(context.Background(), platform.Interaction{Kind: platform.KindCommand, User: user, Command: name})
}

func (g *rig) press(user id.DiscordUser, customID string) platform.Reply {
	return g.r.Handle(context.Background(), platform.Interaction{Kind: platform.KindComponent, User: user, CustomID: customID})
}

func text(r platform.Reply) string { return r.Title + " " + strings.Join(r.Lines, " ") }

func TestEveryCommandIsAdmittedBeforeItDoesAnything(t *testing.T) {
	for _, name := range []string{"eve-login", "eve-logout", "eve-delete-account", "eve-profile", "eve-test-notification"} {
		g := newRig()
		g.acc.admitErr = domain.ErrRateLimited
		reply := g.command(alice, name)
		if !strings.Contains(text(reply), "too quickly") || len(reply.Buttons) != 0 || reply.Update {
			t.Fatalf("%s: %q", name, text(reply))
		}
		if g.acc.count("admit") != 1 || len(g.acc.calls) != 1 {
			t.Fatalf("%s did work before admission: %v", name, g.acc.calls)
		}
		if len(g.p.m) != 0 {
			t.Fatalf("%s created a prompt for a refused user", name)
		}
	}
}

func TestLoginShowsTheLinkItsLifetimeAndTheScopes(t *testing.T) {
	g := newRig()
	reply := g.command(alice, "eve-login")
	s := text(reply)
	for _, want := range []string{"https://login.example.test/authorize?state=abc", "10 minutes", "esi-a.v1"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in %q", want, s)
		}
	}
	g.acc.loginErr = domain.ErrRateLimited
	if s := text(g.command(alice, "eve-login")); !strings.Contains(s, "too quickly") {
		t.Fatalf("%q", s)
	}
}

func TestAnUnknownCommandDoesNothing(t *testing.T) {
	g := newRig()
	if reply := g.command(alice, "eve-nonsense"); reply.Title == "" {
		t.Fatal("no answer")
	}
	if g.acc.count("login")+g.acc.count("logout")+g.acc.count("delete")+g.acc.count("profile") != 0 {
		t.Fatalf("%v", g.acc.calls)
	}
}

func TestLogoutNeedsTheOwnersConfirmationAndRunsOnce(t *testing.T) {
	g := newRig()
	prompt := g.command(alice, "eve-logout")
	if len(prompt.Buttons) != 2 || !prompt.Buttons[0].Danger || prompt.Buttons[1].Danger {
		t.Fatalf("%+v", prompt.Buttons)
	}
	if g.acc.count("logout") != 0 {
		t.Fatal("logout ran before confirmation")
	}
	yes := prompt.Buttons[0].CustomID
	if !strings.HasPrefix(yes, "acct:logout_yes:1001:") || len(yes) > 100 {
		t.Fatalf("custom id %q", yes)
	}
	done := g.press(alice, yes)
	if !done.Update || len(done.Buttons) != 0 || g.acc.count("logout") != 1 || !strings.Contains(text(done), "unlinked") {
		t.Fatalf("%+v calls %v", done, g.acc.calls)
	}
	// The same button again: nothing happens a second time.
	again := g.press(alice, yes)
	if g.acc.count("logout") != 1 || !again.Update || !strings.Contains(strings.ToLower(text(again)), "expired") {
		t.Fatalf("replay ran again: %v %q", g.acc.calls, text(again))
	}
}

func TestAButtonBelongsToTheUserItWasMadeFor(t *testing.T) {
	g := newRig()
	prompt := g.command(alice, "eve-delete-account")
	yes := prompt.Buttons[0].CustomID
	// Bob presses Alice's button, whatever the custom id says.
	refusal := g.press(bob, yes)
	if refusal.Update || !strings.Contains(text(refusal), "someone else") || g.acc.count("delete") != 0 {
		t.Fatalf("%+v %v", refusal, g.acc.calls)
	}
	// A custom id forged to name Bob does not work for Alice either, and does not spend her prompt.
	forged := strings.Replace(yes, ":1001:", ":2002:", 1)
	if r := g.press(alice, forged); g.acc.count("delete") != 0 || r.Update {
		t.Fatalf("forged id accepted: %v", g.acc.calls)
	}
	// Bob could not burn Alice's prompt: her own press still works.
	done := g.press(alice, yes)
	if g.acc.count("delete") != 1 || !strings.Contains(text(done), "deleted") {
		t.Fatalf("Alice's own press must still work: %v %q", g.acc.calls, text(done))
	}
}

func TestAPromptIsBoundToItsOwnAction(t *testing.T) {
	g := newRig()
	logout := g.command(alice, "eve-logout")
	// The nonce of a logout prompt, carried by a delete button, must not delete anything.
	parts := strings.Split(logout.Buttons[0].CustomID, ":")
	forged := "acct:delete_yes:1001:" + parts[3]
	g.press(alice, forged)
	if g.acc.count("delete") != 0 {
		t.Fatal("a logout prompt confirmed an account deletion")
	}
}

func TestAnExpiredPromptChangesNothing(t *testing.T) {
	g := newRig()
	prompt := g.command(alice, "eve-test-notification")
	g.p.expireAll()
	reply := g.press(alice, prompt.Buttons[0].CustomID)
	if !reply.Update || !strings.Contains(strings.ToLower(text(reply)), "expired") || g.acc.count("test:consent") != 0 {
		t.Fatalf("%q %v", text(reply), g.acc.calls)
	}
}

func TestCancelChangesNothingAndSpendsThePrompt(t *testing.T) {
	g := newRig()
	prompt := g.command(alice, "eve-logout")
	cancel := g.press(alice, prompt.Buttons[1].CustomID)
	if !cancel.Update || !strings.Contains(text(cancel), "Nothing was changed") || g.acc.count("logout") != 0 {
		t.Fatalf("%q %v", text(cancel), g.acc.calls)
	}
	g.press(alice, prompt.Buttons[0].CustomID)
	if g.acc.count("logout") != 0 {
		t.Fatal("a cancelled prompt could still be confirmed")
	}
}

func TestMalformedAndUnknownButtonsAreRefusedWithoutSideEffects(t *testing.T) {
	g := newRig()
	for _, bad := range []string{"", "acct", "acct:logout_yes", "acct:logout_yes:1001", "acct:logout_yes:abc:n", "acct:nope:1001:n",
		"other:logout_yes:1001:n", "acct:logout_yes:1001:" + strings.Repeat("n", 33), "acct:logout_yes:1001:n!", strings.Repeat("a", 101)} {
		r := g.press(alice, bad)
		if r.Title == "" || g.acc.count("logout") != 0 {
			t.Fatalf("%q: %+v %v", bad, r, g.acc.calls)
		}
	}
}

func TestTestNotificationRequiresConfirmationAndPassesConsent(t *testing.T) {
	g := newRig()
	prompt := g.command(alice, "eve-test-notification")
	if g.acc.count("test:consent") != 0 {
		t.Fatal("a test message was sent before confirmation")
	}
	done := g.press(alice, prompt.Buttons[0].CustomID)
	if g.acc.count("test:consent") != 1 || g.acc.count("test:no-consent") != 0 || !strings.Contains(text(done), "sent") {
		t.Fatalf("%v %q", g.acc.calls, text(done))
	}
}

func TestTestNotificationOutcomesAreExplainedToTheUser(t *testing.T) {
	for name, c := range map[string]struct {
		out  application.TestOutcome
		err  error
		want string
	}{
		"uninstalled": {application.TestOutcome{Kind: application.KindNeedsAttention, Code: domain.CodeAppUninstalled}, nil, "not installed"},
		"blocked":     {application.TestOutcome{Kind: application.KindNeedsAttention, Code: domain.CodeBlocked}, nil, "Unblock"},
		"other":       {application.TestOutcome{Kind: application.KindNeedsAttention, Code: domain.CodeOther}, nil, "refused"},
		"transient":   {application.TestTransientFailure, nil, "temporary"},
		"cooldown":    {application.TestOutcome{}, domain.TestTooSoon(30 * time.Second), "30 seconds"},
		"internal":    {application.TestOutcome{}, errors.New("db password=hunter2"), "Something went wrong"},
	} {
		g := newRig()
		g.acc.testOutcome, g.acc.testErr = c.out, c.err
		prompt := g.command(alice, "eve-test-notification")
		got := text(g.press(alice, prompt.Buttons[0].CustomID))
		if !strings.Contains(got, c.want) || strings.Contains(got, "hunter2") {
			t.Fatalf("%s: %q", name, got)
		}
	}
}

func TestAFailedDeletionTellsTheUserToRunItAgain(t *testing.T) {
	g := newRig()
	g.acc.deleteErr = errors.New("one eraser failed")
	prompt := g.command(alice, "eve-delete-account")
	got := text(g.press(alice, prompt.Buttons[0].CustomID))
	if !strings.Contains(got, "Run /eve-delete-account again") || strings.Contains(got, "eraser") {
		t.Fatalf("%q", got)
	}
}

func TestProfileNeverMentionsCredentials(t *testing.T) {
	g := newRig()
	now := clock.Millis(1_800_000_000_000)
	g.acc.profile = application.Profile{User: alice, Delivery: domain.NeedsAttention(domain.CodeBlocked), ActiveAlerts: 4, MemberSince: &now,
		Character: &domain.LinkedCharacter{Character: id.NewCharacter(77), Name: "Test Pilot", LinkedAt: now}}
	s := text(g.command(alice, "eve-profile"))
	for _, want := range []string{"Test Pilot", "77", "<@1001>", "blocked", "Active alerts: 4"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in %q", want, s)
		}
	}
	for _, banned := range []string{"token", "secret", "owner"} {
		if strings.Contains(strings.ToLower(s), banned) {
			t.Fatalf("profile mentions %q: %q", banned, s)
		}
	}
}

func TestCommandsAreTheSixAccountCommands(t *testing.T) {
	var names []string
	for _, c := range discord.Commands(false) {
		if c.Description == "" || len(c.Description) > 100 {
			t.Fatalf("%+v", c)
		}
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "eve-login,eve-logout,eve-delete-account,eve-profile,eve-test-notification,eve-help" {
		t.Fatalf("%v", names)
	}
}

const dashboard = "https://eve.example/app/"

func withDashboard() *rig {
	g := newRig()
	s := &seq{}
	g.r = discord.New(g.acc, g.p, s.next, 60*time.Second).WithDashboard(dashboard)
	return g
}

func TestTheDashboardCommandExistsOnlyWhenTheWebInterfaceIsOn(t *testing.T) {
	g := newRig()
	if got := text(g.command(alice, "eve-dashboard")); !strings.Contains(got, "not available") {
		t.Fatalf("without a dashboard the command must be unknown: %q", got)
	}
	has := func(on bool) bool {
		for _, c := range discord.Commands(on) {
			if c.Name == "eve-dashboard" {
				return true
			}
		}
		return false
	}
	if has(false) || !has(true) {
		t.Fatalf("registered with the web off: %v, with it on: %v", has(false), has(true))
	}
}

func TestTheDashboardLinkIsAdmittedFirstAndAuthenticatesNobody(t *testing.T) {
	g := withDashboard()
	g.acc.linked = &domain.LinkedCharacter{Character: id.NewCharacter(77), Name: "Test Pilot"}
	rep := g.command(alice, "eve-dashboard")
	got := text(rep)
	if g.acc.count("admit") != 1 || len(rep.Buttons) != 0 {
		t.Fatalf("admitted %d times, %d buttons", g.acc.count("admit"), len(rep.Buttons))
	}
	if !strings.Contains(got, dashboard) || strings.Count(got, "https://") != 1 || !strings.Contains(got, "Test Pilot") ||
		!strings.Contains(strings.ToLower(got), "does not sign") || strings.Contains(got, "/eve-login") {
		t.Fatalf("linked caller: %q", got)
	}
}

func TestTheDashboardLinkTellsAnUnlinkedCallerHowToLink(t *testing.T) {
	g := withDashboard()
	got := text(g.command(bob, "eve-dashboard"))
	if !strings.Contains(got, dashboard) || !strings.Contains(got, "/eve-login") || !strings.Contains(strings.ToLower(got), "no eve character") {
		t.Fatalf("unlinked caller: %q", got)
	}
}

func TestTheDashboardCommandIsRateLimitedLikeTheOthers(t *testing.T) {
	g := withDashboard()
	g.acc.admitErr = domain.ErrRateLimited
	if got := text(g.command(alice, "eve-dashboard")); g.acc.count("linked") != 0 || strings.Contains(got, dashboard) {
		t.Fatalf("a refused caller got work done: %q", got)
	}
}

func TestHelpListsEveryRegisteredCommandAndHowToStart(t *testing.T) {
	for _, dash := range []bool{false, true} {
		g := newRig()
		if dash {
			g = withDashboard()
		}
		rep := g.command(alice, "eve-help")
		got := text(rep)
		if g.acc.count("admit") != 1 || len(rep.Buttons) != 0 || !strings.Contains(got, "/eve-login") || !strings.Contains(got, "/eve-test-notification") {
			t.Fatalf("help: admitted %d times: %q", g.acc.count("admit"), got)
		}
		for _, c := range discord.Commands(dash) {
			if !strings.Contains(got, "/"+c.Name) || !strings.Contains(got, c.Description) {
				t.Errorf("dashboard=%v: help does not list %s", dash, c.Name)
			}
		}
	}
}

// extension is another module's command and button, served through the account router.
type extension struct{ calls []string }

func (e *extension) Commands() []platform.Command {
	return []platform.Command{{Name: "eve-extra", Description: "An extra command"}}
}

func (e *extension) Command(_ context.Context, in platform.Interaction) platform.Reply {
	e.calls = append(e.calls, "command "+in.Command)
	return platform.Reply{Title: "Extra"}
}

func (e *extension) OwnsButton(customID string) bool { return strings.HasPrefix(customID, "extra:") }

func (e *extension) Button(_ context.Context, in platform.Interaction) platform.Reply {
	e.calls = append(e.calls, "button "+in.CustomID)
	return platform.Reply{Title: "Pressed"}
}

func TestAnExtensionCommandIsAdmittedListedAndAnsweredByTheExtension(t *testing.T) {
	g := newRig()
	ext := &extension{}
	g.r.WithExtension(ext)
	if got := text(g.command(alice, "eve-extra")); got != "Extra " || g.acc.count("admit") != 1 {
		t.Fatalf("%q, admitted %d times", got, g.acc.count("admit"))
	}
	g.acc.admitErr = domain.ErrRateLimited
	if got := text(g.command(alice, "eve-extra")); !strings.Contains(got, "too quickly") || len(ext.calls) != 1 {
		t.Fatalf("a refused caller reached the extension: %q %v", got, ext.calls)
	}
	g.acc.admitErr = nil
	if got := text(g.command(alice, "eve-help")); !strings.Contains(got, "/eve-extra: An extra command") {
		t.Fatalf("help does not list the extension command: %q", got)
	}
}

func TestAnExtensionButtonGoesToItsOwnerAndAccountButtonsStayAccounts(t *testing.T) {
	g := newRig()
	ext := &extension{}
	g.r.WithExtension(ext)
	if got := text(g.press(alice, "extra:1")); got != "Pressed " {
		t.Fatalf("%q", got)
	}
	if got := text(g.press(alice, "acct:logout_yes:1001:nope")); strings.Contains(got, "Pressed") || len(ext.calls) != 1 {
		t.Fatalf("an account button reached the extension: %q %v", got, ext.calls)
	}
}

func TestWithoutAnExtensionItsCommandIsUnknown(t *testing.T) {
	g := newRig()
	if got := text(g.command(alice, "eve-extra")); !strings.Contains(got, "not available") || g.acc.count("admit") != 0 {
		t.Fatalf("%q", got)
	}
}
