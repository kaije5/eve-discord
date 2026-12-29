// Package discord is the Discord interface of the accounts module: the five account commands and
// their confirmation buttons. It implements the router of the interactions endpoint. Every reply is
// private to the caller. A button only names an action and its owner; the handler compares that
// owner with the user who actually pressed it, and a confirmation is a single-use, short-lived
// prompt held in the one-time store, so a replayed, forged or expired button changes nothing.
package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

const (
	prefix   = "acct"
	maxLen   = 100
	maxNonce = 32
)

// Accounts is what the commands need from the accounts use cases.
type Accounts interface {
	AdmitCommand(user id.DiscordUser) error
	BeginLogin(ctx context.Context, user id.DiscordUser) (string, error)
	Logout(ctx context.Context, user id.DiscordUser) (uint32, error)
	DeleteAccount(ctx context.Context, user id.DiscordUser) (uint64, error)
	Profile(ctx context.Context, user id.DiscordUser) (application.Profile, error)
	LinkedCharacter(ctx context.Context, user id.DiscordUser) (*domain.LinkedCharacter, error)
	SendTestNotification(ctx context.Context, user id.DiscordUser, consent bool) (application.TestOutcome, error)
	Scopes() []string
	LoginTTL() time.Duration
}

// Prompts is the one-time store that holds a confirmation until it is used or expires.
type Prompts interface {
	Put(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	Take(ctx context.Context, key string) (string, bool, error)
}

type family string

const (
	famLogout family = "logout"
	famTest   family = "test"
	famDelete family = "delete"
)

type action struct {
	family family
	yes    bool
}

var actions = map[string]action{
	"logout_yes": {famLogout, true}, "logout_no": {famLogout, false},
	"test_yes": {famTest, true}, "test_no": {famTest, false},
	"delete_yes": {famDelete, true}, "delete_no": {famDelete, false},
}

func token(f family, yes bool) string {
	if yes {
		return string(f) + "_yes"
	}
	return string(f) + "_no"
}

// Extension is another module's commands and buttons, served through this router because the
// interactions endpoint has one router. The router admits each extension command through the
// shared command budget before the extension sees it, and lists it in /eve-help; the extension owns
// everything else about its commands and its buttons.
type Extension interface {
	// Commands are the slash commands the extension handles.
	Commands() []platform.Command
	// Command answers one of its commands.
	Command(ctx context.Context, in platform.Interaction) platform.Reply
	// OwnsButton says whether a component id belongs to the extension.
	OwnsButton(customID string) bool
	// Button answers a press of one of its buttons.
	Button(ctx context.Context, in platform.Interaction) platform.Reply
}

// Autocompleter is an extension that suggests values while the user types an option of one of its
// commands.
type Autocompleter interface {
	Autocomplete(ctx context.Context, in platform.Interaction) []platform.Choice
}

// Autocomplete implements platform.Autocompleter: the extension that owns the command suggests; an
// account command, an unknown one or an extension without suggestions offers nothing. A suggestion
// is not a command, so it does not count against the command budget.
func (r *Router) Autocomplete(ctx context.Context, in platform.Interaction) []platform.Choice {
	if a, ok := r.owner(in.Command).(Autocompleter); ok {
		return a.Autocomplete(ctx, in)
	}
	return nil
}

// Router implements platform.Router for the account commands.
type Router struct {
	acc    Accounts
	prompt Prompts
	nonce  func() (string, error)
	ttl    time.Duration
	// dashboard is the link /eve-dashboard shows; empty while the web interface is off, which makes
	// the command unknown.
	dashboard string
	ext       []Extension
}

var (
	_ platform.Router        = (*Router)(nil)
	_ platform.Autocompleter = (*Router)(nil)
)

// New builds the router. nonce returns a fresh alphanumeric value; ttl is how long a confirmation
// stays usable.
func New(acc Accounts, prompts Prompts, nonce func() (string, error), ttl time.Duration) *Router {
	return &Router{acc: acc, prompt: prompts, nonce: nonce, ttl: ttl}
}

// WithDashboard turns on /eve-dashboard, which shows link. The link is a plain address: it carries
// no token, so sharing it shares nothing.
func (r *Router) WithDashboard(link string) *Router {
	r.dashboard = link
	return r
}

// WithExtension adds another module's commands and buttons.
func (r *Router) WithExtension(e Extension) *Router {
	r.ext = append(r.ext, e)
	return r
}

// Registered are the commands to publish to Discord: the account commands, then those of the
// extensions. Ask at registration time, after every extension is bound.
func (r *Router) Registered() []platform.Command { return r.commands() }

// commands are the account commands, then those of the extensions.
func (r *Router) commands() []platform.Command {
	out := Commands(r.dashboard != "")
	for _, e := range r.ext {
		out = append(out, e.Commands()...)
	}
	return out
}

// owner is the extension that handles the command, if any.
func (r *Router) owner(command string) Extension {
	for _, e := range r.ext {
		for _, c := range e.Commands() {
			if c.Name == command {
				return e
			}
		}
	}
	return nil
}

// Commands are the slash commands to register; /eve-dashboard only when the web interface is on.
func Commands(dashboard bool) []platform.Command {
	cmds := []platform.Command{
		{Name: "eve-login", Description: "Link your EVE character to your Discord account"},
		{Name: "eve-logout", Description: "Unlink your EVE character"},
		{Name: "eve-delete-account", Description: "Delete your character link, settings and alerts"},
		{Name: "eve-profile", Description: "Show your linked EVE character and notification status"},
		{Name: "eve-test-notification", Description: "Turn on private notifications and send yourself a test message"},
		{Name: "eve-help", Description: "Show the commands and how to get started"},
	}
	if dashboard {
		cmds = append(cmds, platform.Command{Name: "eve-dashboard", Description: "Get the link to your web dashboard"})
	}
	return cmds
}

func simple(title, line string) platform.Reply {
	return platform.Reply{Title: title, Lines: []string{line}}
}

// failure is what a user sees when a use case fails: a typed account error says what to do, anything
// else is the generic apology, never the cause.
func failure(err error) platform.Reply {
	var de *domain.Error
	if errors.As(err, &de) {
		return simple("That did not work", de.UserMessage())
	}
	slog.Warn("an account command failed")
	return simple("That did not work", "Something went wrong on our side. Please try again in a moment.")
}

// Handle implements platform.Router.
func (r *Router) Handle(ctx context.Context, in platform.Interaction) platform.Reply {
	if in.Kind == platform.KindComponent {
		return r.press(ctx, in)
	}
	return r.command(ctx, in)
}

func (r *Router) command(ctx context.Context, in platform.Interaction) platform.Reply {
	known := false
	for _, c := range r.commands() {
		known = known || c.Name == in.Command
	}
	if !known {
		return simple("Unknown command", "This command is not available. Run /eve-profile to see your account.")
	}
	if err := r.acc.AdmitCommand(in.User); err != nil {
		slog.Warn("command refused by the rate limit")
		return failure(err)
	}
	if e := r.owner(in.Command); e != nil {
		return e.Command(ctx, in)
	}
	switch in.Command {
	case "eve-login":
		url, err := r.acc.BeginLogin(ctx, in.User)
		if err != nil {
			return failure(err)
		}
		return loginReply(url, r.acc.LoginTTL(), r.acc.Scopes())
	case "eve-profile":
		p, err := r.acc.Profile(ctx, in.User)
		if err != nil {
			return failure(err)
		}
		return profileReply(p)
	case "eve-help":
		return helpReply(r.commands())
	case "eve-dashboard":
		c, err := r.acc.LinkedCharacter(ctx, in.User)
		if err != nil {
			return failure(err)
		}
		return dashboardReply(r.dashboard, c)
	case "eve-logout":
		return r.ask(ctx, in.User, famLogout, logoutPrompt())
	case "eve-delete-account":
		return r.ask(ctx, in.User, famDelete, deletePrompt())
	default: // eve-test-notification
		return r.ask(ctx, in.User, famTest, testPrompt())
	}
}

type prompt struct {
	title, yesLabel string
	lines           []string
	danger          bool
}

// ask stores a single-use confirmation for the caller and shows its buttons.
func (r *Router) ask(ctx context.Context, user id.DiscordUser, f family, p prompt) platform.Reply {
	nonce, err := r.nonce()
	if err != nil {
		return failure(err)
	}
	owner := strconv.FormatUint(user.Get(), 10)
	stored, err := r.prompt.Put(ctx, "acct:prompt:"+nonce, string(f)+":"+owner, r.ttl)
	if err != nil || !stored {
		return failure(errors.New("prompt not stored"))
	}
	customID := func(yes bool) string { return strings.Join([]string{prefix, token(f, yes), owner, nonce}, ":") }
	return platform.Reply{Title: p.title, Lines: p.lines, Buttons: []platform.Button{
		{CustomID: customID(true), Label: p.yesLabel, Danger: p.danger}, {CustomID: customID(false), Label: "Cancel"}}}
}

// parse reads prefix:action:owner:nonce.
func parse(customID string) (act action, owner uint64, nonce string, ok bool) {
	if len(customID) > maxLen {
		return
	}
	parts := strings.Split(customID, ":")
	if len(parts) != 4 || parts[0] != prefix || parts[3] == "" || len(parts[3]) > maxNonce {
		return
	}
	for _, c := range parts[3] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return
		}
	}
	a, known := actions[parts[1]]
	n, err := strconv.ParseUint(parts[2], 10, 64)
	if !known || err != nil {
		return
	}
	return a, n, parts[3], true
}

func (r *Router) press(ctx context.Context, in platform.Interaction) platform.Reply {
	for _, e := range r.ext {
		if e.OwnsButton(in.CustomID) {
			return e.Button(ctx, in)
		}
	}
	act, owner, nonce, ok := parse(in.CustomID)
	if !ok {
		return simple("This button does not work", "It is not valid any more. Run the command again.")
	}
	if owner != in.User.Get() {
		slog.Warn("button pressed by a user who does not own it")
		return simple("Not your button", "This button belongs to someone else. Run the command yourself.")
	}
	// Taking the prompt spends it: a second press finds nothing, whatever it names.
	held, found, err := r.prompt.Take(ctx, "acct:prompt:"+nonce)
	if err != nil {
		return failure(errors.New("prompt store"))
	}
	if !found || held != string(act.family)+":"+strconv.FormatUint(owner, 10) {
		return expired(act.family)
	}
	if !act.yes {
		return platform.Reply{Update: true, Title: "Cancelled", Lines: []string{"Nothing was changed."}}
	}
	switch act.family {
	case famLogout:
		n, err := r.acc.Logout(ctx, in.User)
		if err != nil {
			return updated(failure(err), "Could not unlink")
		}
		return updated(logoutResult(n), "")
	case famDelete:
		if _, err := r.acc.DeleteAccount(ctx, in.User); err != nil {
			slog.Warn("account deletion failed")
			return platform.Reply{Update: true, Title: "Could not delete everything",
				Lines: []string{"Something went wrong part way. Run /eve-delete-account again to finish; nothing is deleted twice."}}
		}
		return platform.Reply{Update: true, Title: "Your data was deleted",
			Lines: []string{"Your character link, settings and alerts are gone. Run /eve-login if you want to start again."}}
	default:
		out, err := r.acc.SendTestNotification(ctx, in.User, true)
		if err != nil {
			return updated(failure(err), "Could not send the test message")
		}
		return testResult(out)
	}
}

// updated turns a reply into an edit of the confirmation message; title replaces the default one.
func updated(r platform.Reply, title string) platform.Reply {
	r.Update = true
	r.Buttons = nil
	if title != "" {
		r.Title = title
	}
	return r
}

func expired(f family) platform.Reply {
	again := map[family]string{famLogout: "/eve-logout", famDelete: "/eve-delete-account", famTest: "/eve-test-notification"}[f]
	return platform.Reply{Update: true, Title: "Expired", Lines: []string{"Nothing was changed. Run " + again + " again if you still want to continue."}}
}

func logoutPrompt() prompt {
	return prompt{title: "Unlink your EVE character?", yesLabel: "Unlink", danger: true, lines: []string{
		"This removes the link between your Discord account and your EVE character.",
		"Your market alerts and notification settings are kept."}}
}

func deletePrompt() prompt {
	return prompt{title: "Delete all your EVE Companion data?", yesLabel: "Delete everything", danger: true, lines: []string{
		"This deletes your linked EVE character, your notification settings, all your market alerts and their notification history.",
		"This cannot be undone. Market prices are shared by everyone and are not personal data, so they stay.",
		"Operator backups keep a copy until they expire."}}
}

func testPrompt() prompt {
	return prompt{title: "Turn on private notifications?", yesLabel: "Send test message", lines: []string{
		"EVE Companion will send you one private message now to check that delivery works.",
		"By continuing you agree to receive your alert notifications as private messages. You can stop them by blocking the app."}}
}

func helpReply(cmds []platform.Command) platform.Reply {
	lines := []string{"Getting started: run /eve-login to link your character, then /eve-test-notification to turn on private notifications."}
	for _, c := range cmds {
		lines = append(lines, "/"+c.Name+": "+c.Description)
	}
	return platform.Reply{Title: "EVE Companion help", Lines: lines}
}

func dashboardReply(link string, c *domain.LinkedCharacter) platform.Reply {
	lines := []string{"Open your workspace in the browser:\n" + link}
	if c != nil {
		lines = append(lines, fmt.Sprintf("Sign in there with %s or another character linked to the same workspace. This link does not sign anyone in, so sharing it shares nothing.", c.Name))
	} else {
		lines = append(lines,
			"No EVE character is linked to this Discord account yet. Run /eve-login to link one, then sign in on that page with the same character.",
			"Already signed in on the page? Run /eve-login with the same character to connect Discord to that workspace. This link does not sign anyone in, so sharing it shares nothing.")
	}
	return platform.Reply{Title: "Your dashboard", Lines: lines}
}

func logoutResult(n uint32) platform.Reply {
	if n == 0 {
		return simple("Nothing to unlink", "You have no linked EVE character. Run /eve-login to link one.")
	}
	return simple("EVE character unlinked", fmt.Sprintf("Unlinked %d character(s). Your alerts were not touched. Run /eve-login to link a character again.", n))
}

func testResult(o application.TestOutcome) platform.Reply {
	const title = "Could not send the test message"
	rep := func(title, line string) platform.Reply {
		r := simple(title, line)
		r.Update = true
		return r
	}
	switch o.Kind {
	case application.KindDelivered:
		return rep("Test message sent", "Your test message was sent and is on its way to your direct messages. Notifications are on.")
	case application.KindNeedsAttention:
		switch o.Code {
		case domain.CodeAppUninstalled:
			return rep(title, "The app is not installed on your account any more. Install it again from the app's profile, then run /eve-test-notification.")
		case domain.CodeBlocked:
			return rep(title, "Discord refused the message. Unblock the app, and allow direct messages from apps in your privacy settings, then run /eve-test-notification again.")
		}
		return rep(title, "Discord refused the message. Check that you can receive direct messages from apps, then run /eve-test-notification again.")
	default:
		return rep(title, "Discord had a temporary problem. Please try again in a minute.")
	}
}

func loginReply(url string, ttl time.Duration, scopes []string) platform.Reply {
	minutes := int(ttl / time.Minute)
	if minutes < 1 {
		minutes = 1
	}
	access := "You only share your character name and ID. No other access is requested."
	if len(scopes) > 0 {
		access = fmt.Sprintf("Besides your character name and ID, this login asks EVE for: %s. The app discards the access it receives and does not store it.", strings.Join(scopes, ", "))
	}
	return platform.Reply{Title: "Link your EVE character", Lines: []string{
		"Open this link and log in with the character you want to link:\n" + url,
		fmt.Sprintf("Only you can see this link, and it works for %d minutes. If it expires, run /eve-login again.", minutes),
		access}}
}

func date(at clock.Millis) string { return fmt.Sprintf("<t:%d:D>", int64(at)/1000) }

func profileReply(p application.Profile) platform.Reply {
	lines := []string{fmt.Sprintf("Discord account: <@%d>", p.User.Get())}
	if c := p.Character; c != nil {
		lines = append(lines, "Linked character: "+c.Name, fmt.Sprintf("Character ID: %d", c.Character.Get()), "Login: connected on "+date(c.LinkedAt))
	} else {
		lines = append(lines, "Login: no EVE character linked. Run /eve-login to link one.")
	}
	switch code, attention := p.Delivery.Code(); {
	case attention:
		reason := "A message could not be delivered."
		switch code {
		case domain.CodeAppUninstalled:
			reason = "The app was uninstalled."
		case domain.CodeBlocked:
			reason = "Messages are blocked or direct messages are closed."
		}
		lines = append(lines, "Notifications: need attention. "+reason+" Run /eve-test-notification after fixing it.")
	case p.Delivery.IsOK():
		lines = append(lines, "Notifications: working. Alerts arrive as private messages.")
	default:
		lines = append(lines, "Notifications: not tested yet. Run /eve-test-notification to turn them on.")
	}
	lines = append(lines, fmt.Sprintf("Active alerts: %d", p.ActiveAlerts))
	if p.MemberSince != nil {
		lines = append(lines, "Account created: "+date(*p.MemberSince))
	}
	return platform.Reply{Title: "Your EVE Companion profile", Lines: lines}
}
