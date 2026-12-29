// Package application holds the accounts use cases: Discord and browser sign-in, sessions,
// logout, account deletion, the delivery test and the workspace views. It knows no Discord, Redis,
// HTTP or SQL types: everything arrives through the ports of ports.go.
package application

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

// TestCooldown is the least time between two test messages to one user.
const TestCooldown = time.Minute

const (
	// maxStateLen is the longest OAuth state accepted from a callback; ours are 43 characters.
	maxStateLen = 128
	// maxTokenLen is the longest session token or login binding accepted.
	maxTokenLen = 128
	// webLoginStartsPerMinute bounds anonymous sign-in starts across all visitors: each writes a
	// state entry, and a flood must delay sign-ins, not fill the state store.
	webLoginStartsPerMinute = 60
	window                  = time.Minute
)

// Config is the behaviour of the use cases.
type Config struct {
	// StateTTL is how long a login link stays valid.
	StateTTL time.Duration
	// SessionTTL is the absolute lifetime of a browser session; use does not extend it (ADR 0028).
	SessionTTL time.Duration
	// CommandsPerMinute is the per-user command limit.
	CommandsPerMinute int
	// SignInPerMinute is the per-address limit on browser sign-in starts. Zero turns the
	// per-address limit off; the global bucket still applies.
	SignInPerMinute int
	// Scopes are the ESI scopes the login asks for, shown to the user.
	Scopes []string
}

// Deps are the ports the service needs. Counter may be nil, which turns the per-address limit off.
type Deps struct {
	Store    Store
	OneTime  OneTime
	Sessions Sessions
	Counter  Counter
	Identity Identity
	Secrets  Secrets
	Sink     Sink
	Alerts   AlertCounter
	Clock    clock.Clock

	// WorkspaceErasers and UserErasers delete what other modules hold; Listeners hear that a
	// character left a workspace. All of them are idempotent.
	WorkspaceErasers []WorkspaceEraser
	UserErasers      []UserEraser
	Listeners        []RemovalListener
}

// Service is the accounts use cases.
type Service struct {
	d       Deps
	cfg     Config
	cmds    *limiter
	webBuck *limiter
}

// New builds the service.
func New(d Deps, cfg Config) *Service {
	return &Service{d: d, cfg: cfg, cmds: newLimiter(cfg.CommandsPerMinute), webBuck: newLimiter(webLoginStartsPerMinute)}
}

// LinkOutcome is a finished Discord login.
type LinkOutcome struct {
	User        id.DiscordUser
	Character   id.Character
	Name        string
	NewlyLinked bool
}

// Profile is what /eve-status shows.
type Profile struct {
	User         id.DiscordUser
	Character    *domain.LinkedCharacter
	Delivery     domain.DeliveryState
	ConsentAt    *clock.Millis
	ActiveAlerts uint32
	MemberSince  *clock.Millis
}

// WorkspaceView is the owner's view of a workspace. It is only ever built for the actor's own.
type WorkspaceView struct {
	ID         id.Workspace
	CreatedAt  clock.Millis
	Characters []domain.LinkedCharacter
	// Discord is the attached Discord user, if any.
	Discord *id.DiscordUser
}

// DashboardView is what the dashboard shows beyond the workspace itself.
type DashboardView struct {
	// Discord is nil when no Discord user is attached.
	Discord *DiscordStatus
}

// DiscordStatus is the Discord side of a workspace.
type DiscordStatus struct {
	ConsentAt *clock.Millis
	Delivery  domain.DeliveryState
	// ActiveAlerts is nil when the alert module could not be asked: unknown, never zero.
	ActiveAlerts *uint32
}

// TestKind is how a delivery test ended.
type TestKind uint8

const (
	KindDelivered TestKind = iota + 1
	// KindNeedsAttention is a permanent failure: do not contact the user until they run the test.
	KindNeedsAttention
	// KindTransient is a temporary failure: nothing was learned about the user.
	KindTransient
)

// TestOutcome is the result of a delivery test. Code is set for KindNeedsAttention.
type TestOutcome struct {
	Kind TestKind
	Code domain.DeliveryCode
}

// Named outcomes. TestNeedsAttention has no code; real results carry one.
var (
	TestDelivered        = TestOutcome{Kind: KindDelivered}
	TestNeedsAttention   = TestOutcome{Kind: KindNeedsAttention}
	TestTransientFailure = TestOutcome{Kind: KindTransient}
)

// WebLoginStart is the start of a browser sign-in.
type WebLoginStart struct {
	// URL is the EVE authorization page.
	URL string
	// Binding goes in a short-lived cookie on the initiating browser; the callback must present it,
	// so a link started elsewhere cannot be completed here.
	Binding secret.Secret
}

// WebSession is a signed-in browser.
type WebSession struct {
	// Token is the cookie value. Only its digest is stored.
	Token     secret.Secret
	Workspace id.Workspace
	ExpiresAt clock.Millis
	// ReturnTo is a local path under /app, never anything else.
	ReturnTo string
	Outcome  domain.WebSignInOutcome
}

// CallbackOutcome is what the shared OAuth callback finished: exactly one field is set.
type CallbackOutcome struct {
	Linked   *LinkOutcome
	SignedIn *WebSession
}

type pendingLogin struct {
	User     uint64 `json:"user"`
	Verifier string `json:"verifier"`
}

type pendingWebLogin struct {
	Verifier string `json:"verifier"`
	// BindingDigest is the digest of the value the browser holds in a cookie.
	BindingDigest string `json:"binding_digest"`
	ReturnTo      string `json:"return_to"`
}

func loginKey(state string) string    { return "login:" + state }
func webLoginKey(state string) string { return "weblogin:" + state }

// Digest is the lowercase hex SHA-256 of a secret value. Stores and one-time state keep this,
// never the value.
func Digest(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// storeErr keeps the domain's own refusals and turns anything else into a storage failure whose
// cause stays in the logs, not in what the user is told.
func storeErr(err error) error {
	if err == nil {
		return nil
	}
	var de *domain.Error
	if errors.As(err, &de) {
		return err
	}
	return domain.StoreFailure(err)
}

// identityErr maps a failure of EVE SSO to the category the user message is chosen by.
func identityErr(err error) error {
	var de *domain.Error
	if errors.As(err, &de) {
		return err
	}
	return domain.Identity(fault.CategoryOf(err))
}

// Scopes is what the login asks EVE for.
func (s *Service) Scopes() []string { return append([]string(nil), s.cfg.Scopes...) }

// LoginTTL is how long a login link stays valid.
func (s *Service) LoginTTL() time.Duration { return s.cfg.StateTTL }

// SessionTTL is how long a browser session lasts, for the cookie's Max-Age.
func (s *Service) SessionTTL() time.Duration { return s.cfg.SessionTTL }

// AdmitCommand counts one command against the per-user limit. Discord handlers call it once,
// first, so prompts and button presses are covered; the use cases below do not count again.
func (s *Service) AdmitCommand(user id.DiscordUser) error {
	if s.cmds.allow(user.Get(), s.d.Clock.Now()) {
		return nil
	}
	return domain.ErrRateLimited
}

// BeginLogin starts a Discord login: the EVE URL for this user. The state and PKCE verifier are
// kept for StateTTL, bound to user, and can be read once.
func (s *Service) BeginLogin(ctx context.Context, user id.DiscordUser) (string, error) {
	state, err := s.d.Secrets.State()
	if err != nil {
		return "", storeErr(err)
	}
	verifier, challenge, err := s.d.Secrets.PKCE()
	if err != nil {
		return "", storeErr(err)
	}
	url, err := s.d.Identity.AuthorizeURL(ctx, state, challenge)
	if err != nil {
		return "", identityErr(err)
	}
	raw, err := json.Marshal(pendingLogin{User: user.Get(), Verifier: verifier.Reveal()})
	if err != nil {
		return "", storeErr(err)
	}
	stored, err := s.d.OneTime.Put(ctx, loginKey(state), string(raw), s.cfg.StateTTL)
	if err != nil {
		return "", storeErr(err)
	}
	if !stored {
		return "", storeErr(errors.New("login state collision"))
	}
	return url, nil
}

// CompleteLogin finishes a Discord login. The state is consumed first, so a replay, an unknown or
// an expired state never reaches EVE.
func (s *Service) CompleteLogin(ctx context.Context, state, code string) (LinkOutcome, error) {
	if state == "" || len(state) > maxStateLen {
		return LinkOutcome{}, domain.ErrInvalidOrExpiredLogin
	}
	raw, found, err := s.d.OneTime.Take(ctx, loginKey(state))
	if err != nil {
		return LinkOutcome{}, storeErr(err)
	}
	if !found {
		return LinkOutcome{}, domain.ErrInvalidOrExpiredLogin
	}
	return s.finishLogin(ctx, raw, code)
}

func (s *Service) finishLogin(ctx context.Context, raw, code string) (LinkOutcome, error) {
	var p pendingLogin
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		slog.Warn("stored login state could not be read")
		return LinkOutcome{}, domain.ErrInvalidOrExpiredLogin
	}
	claim, err := s.d.Identity.Exchange(ctx, code, secret.New(p.Verifier))
	if err != nil {
		return LinkOutcome{}, identityErr(err)
	}
	user := id.NewDiscordUser(p.User)
	res, err := s.d.Store.LinkCharacter(ctx, user, claim, s.d.Clock.Now())
	if err != nil {
		return LinkOutcome{}, storeErr(err)
	}
	// A sold character moved here: its old workspace must lose what hangs on it.
	s.retryPendingRemovals(ctx)
	return LinkOutcome{User: user, Character: claim.Character, Name: claim.Name, NewlyLinked: res == domain.Linked}, nil
}

// BeginWebLogin starts a browser sign-in (ADR 0028). Nothing about the user is known yet: the state
// is bound to the initiating browser, not to an account. client is only counted; the zero address
// means unknown, which only the global bucket holds back.
func (s *Service) BeginWebLogin(ctx context.Context, client netip.Addr, returnTo string) (WebLoginStart, error) {
	if s.d.Counter != nil && s.cfg.SignInPerMinute > 0 && client.IsValid() {
		win := int64(s.d.Clock.Now()) / window.Milliseconds()
		key := fmt.Sprintf("web-sign-in:%s:%d", domain.RateLimitKey(client), win)
		// The counter outlives its window by one more, so a late increment cannot revive it.
		n, err := s.d.Counter.Increment(ctx, key, 2*window)
		if err != nil {
			slog.Warn("sign-in rate counter unavailable")
			return WebLoginStart{}, storeErr(errors.New("rate limit unavailable"))
		}
		if n > uint64(s.cfg.SignInPerMinute) {
			return WebLoginStart{}, domain.ErrRateLimited
		}
	}
	if !s.webBuck.allow(0, s.d.Clock.Now()) {
		return WebLoginStart{}, domain.ErrRateLimited
	}
	state, err := s.d.Secrets.State()
	if err != nil {
		return WebLoginStart{}, storeErr(err)
	}
	verifier, challenge, err := s.d.Secrets.PKCE()
	if err != nil {
		return WebLoginStart{}, storeErr(err)
	}
	binding, err := s.d.Secrets.State()
	if err != nil {
		return WebLoginStart{}, storeErr(err)
	}
	url, err := s.d.Identity.AuthorizeURL(ctx, state, challenge)
	if err != nil {
		return WebLoginStart{}, identityErr(err)
	}
	raw, err := json.Marshal(pendingWebLogin{Verifier: verifier.Reveal(), BindingDigest: Digest(binding), ReturnTo: domain.SafeReturnTarget(returnTo)})
	if err != nil {
		return WebLoginStart{}, storeErr(err)
	}
	stored, err := s.d.OneTime.Put(ctx, webLoginKey(state), string(raw), s.cfg.StateTTL)
	if err != nil {
		return WebLoginStart{}, storeErr(err)
	}
	if !stored {
		return WebLoginStart{}, storeErr(errors.New("login state collision"))
	}
	return WebLoginStart{URL: url, Binding: secret.New(binding)}, nil
}

// CompleteWebLogin finishes a browser sign-in. The state is consumed first, then the browser
// binding is checked, so a replayed, foreign or expired attempt never reaches EVE.
func (s *Service) CompleteWebLogin(ctx context.Context, state, code, binding string) (WebSession, error) {
	if state == "" || len(state) > maxStateLen {
		return WebSession{}, domain.ErrInvalidOrExpiredLogin
	}
	raw, found, err := s.d.OneTime.Take(ctx, webLoginKey(state))
	if err != nil {
		return WebSession{}, storeErr(err)
	}
	if !found {
		return WebSession{}, domain.ErrInvalidOrExpiredLogin
	}
	return s.finishWebLogin(ctx, raw, code, binding)
}

// CompleteCallback finishes whichever login the callback belongs to: a browser sign-in when the
// state was started by BeginWebLogin, otherwise a Discord login. binding is the browser's login
// cookie, if it sent one; only a browser sign-in needs it.
func (s *Service) CompleteCallback(ctx context.Context, state, code, binding string) (CallbackOutcome, error) {
	if state == "" || len(state) > maxStateLen {
		return CallbackOutcome{}, domain.ErrInvalidOrExpiredLogin
	}
	raw, found, err := s.d.OneTime.Take(ctx, webLoginKey(state))
	if err != nil {
		return CallbackOutcome{}, storeErr(err)
	}
	if found {
		sess, err := s.finishWebLogin(ctx, raw, code, binding)
		if err != nil {
			return CallbackOutcome{}, err
		}
		return CallbackOutcome{SignedIn: &sess}, nil
	}
	link, err := s.CompleteLogin(ctx, state, code)
	if err != nil {
		return CallbackOutcome{}, err
	}
	return CallbackOutcome{Linked: &link}, nil
}

func (s *Service) finishWebLogin(ctx context.Context, raw, code, binding string) (WebSession, error) {
	var p pendingWebLogin
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		slog.Warn("stored web login state could not be read")
		return WebSession{}, domain.ErrInvalidOrExpiredLogin
	}
	if binding == "" || len(binding) > maxTokenLen || subtle.ConstantTimeCompare([]byte(Digest(binding)), []byte(p.BindingDigest)) != 1 {
		return WebSession{}, domain.ErrInvalidOrExpiredLogin
	}
	claim, err := s.d.Identity.Exchange(ctx, code, secret.New(p.Verifier))
	if err != nil {
		return WebSession{}, identityErr(err)
	}
	in, err := s.d.Store.WebSignIn(ctx, claim, s.d.Clock.Now())
	if err != nil {
		return WebSession{}, storeErr(err)
	}
	// A character that changed accounts left its old workspace in the sign-in transaction, which
	// also recorded the removal; this runs it, and any that an earlier attempt missed.
	s.retryPendingRemovals(ctx)
	token, expires, err := s.openSession(ctx, in.Workspace)
	if err != nil {
		return WebSession{}, err
	}
	return WebSession{Token: token, Workspace: in.Workspace, ExpiresAt: expires, ReturnTo: p.ReturnTo, Outcome: in.Outcome}, nil
}

func (s *Service) openSession(ctx context.Context, ws id.Workspace) (secret.Secret, clock.Millis, error) {
	token, err := s.d.Secrets.State()
	if err != nil {
		return secret.Secret{}, 0, storeErr(err)
	}
	expires := s.d.Clock.Now().Plus(s.cfg.SessionTTL)
	created, err := s.d.Sessions.Create(ctx, Digest(token), SessionRecord{Workspace: ws, ExpiresAt: expires}, s.cfg.SessionTTL)
	if err != nil {
		return secret.Secret{}, 0, storeErr(err)
	}
	if !created {
		return secret.Secret{}, 0, storeErr(errors.New("session collision"))
	}
	return secret.New(token), expires, nil
}

// SessionWorkspace is the workspace a browser session acts for. Anything but a live session of an
// existing workspace is ErrUnauthenticated; a failing session store is an error, never access.
func (s *Service) SessionWorkspace(ctx context.Context, token string) (id.Workspace, error) {
	if token == "" || len(token) > maxTokenLen {
		return id.Workspace{}, domain.ErrUnauthenticated
	}
	digest := Digest(token)
	rec, found, err := s.d.Sessions.Get(ctx, digest)
	if err != nil {
		return id.Workspace{}, storeErr(err)
	}
	if !found {
		return id.Workspace{}, domain.ErrUnauthenticated
	}
	live := rec.ExpiresAt > s.d.Clock.Now()
	if live {
		w, err := s.d.Store.Workspace(ctx, rec.Workspace)
		if err != nil {
			return id.Workspace{}, storeErr(err)
		}
		live = w != nil
	}
	if !live {
		if err := s.d.Sessions.Revoke(ctx, digest); err != nil {
			slog.Warn("could not drop a dead session")
		}
		return id.Workspace{}, domain.ErrUnauthenticated
	}
	return rec.Workspace, nil
}

// CSRFToken is the anti-forgery token of a session: derived from the cookie value, so it needs no
// storage and no other site can read it. The page gets it from /api/v1/me and sends it back in a
// header on every state-changing request.
func (s *Service) CSRFToken(sessionToken string) string { return Digest("csrf:" + sessionToken) }

// CSRFMatches compares in constant time and never matches an empty session.
func (s *Service) CSRFMatches(sessionToken, presented string) bool {
	if sessionToken == "" || len(presented) != 64 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(s.CSRFToken(sessionToken)), []byte(presented)) == 1
}

// EndSession signs the browser out. Idempotent. It does not touch linked characters (see Logout).
func (s *Service) EndSession(ctx context.Context, token string) error {
	if token == "" || len(token) > maxTokenLen {
		return nil
	}
	return storeErr(s.d.Sessions.Revoke(ctx, Digest(token)))
}

// CancelLogin burns a login state without using it (the user cancelled or the callback was
// incomplete).
func (s *Service) CancelLogin(ctx context.Context, state string) {
	if state == "" || len(state) > maxStateLen {
		return
	}
	for _, key := range []string{loginKey(state), webLoginKey(state)} {
		if _, _, err := s.d.OneTime.Take(ctx, key); err != nil {
			slog.Warn("could not discard login state")
		}
	}
}

// DeleteAccount deletes everything stored about user (ADR 0025): browser sessions, every module's
// data through its eraser, the account itself, then the erasers again to catch rows created in
// between. Every step is idempotent, so after an error the user can repeat the command; the
// account row goes last, so a failed first pass leaves it in place.
func (s *Service) DeleteAccount(ctx context.Context, user id.DiscordUser) (uint64, error) {
	ws, found, err := s.d.Store.DiscordWorkspace(ctx, user)
	if err != nil {
		return 0, storeErr(err)
	}
	if found {
		// Sign the browsers out first: on failure the account still exists and the command can be
		// repeated. SessionWorkspace also refuses sessions of a deleted workspace.
		if _, err := s.d.Sessions.RevokeWorkspace(ctx, ws); err != nil {
			return 0, storeErr(err)
		}
	}
	removed, err := s.eraseEverywhere(ctx, user, ws, found)
	if err != nil {
		return 0, err
	}
	rows, err := s.d.Store.DeleteUser(ctx, user)
	if err != nil {
		return 0, storeErr(err)
	}
	removed += rows
	again, err := s.eraseEverywhere(ctx, user, ws, found)
	if err != nil {
		return 0, err
	}
	removed += again
	slog.Info("account deleted", "rows", removed)
	return removed, nil
}

func (s *Service) eraseEverywhere(ctx context.Context, user id.DiscordUser, ws id.Workspace, hasWorkspace bool) (uint64, error) {
	var removed uint64
	if hasWorkspace {
		for _, e := range s.d.WorkspaceErasers {
			n, err := e.EraseWorkspace(ctx, ws)
			if err != nil {
				slog.Warn("workspace data erase failed", "module", e.Module(), "category", fault.CategoryOf(err).String())
				return 0, storeErr(errors.New("workspace data erase failed"))
			}
			removed += n
		}
	}
	for _, e := range s.d.UserErasers {
		n, err := e.EraseUser(ctx, user)
		if err != nil {
			slog.Warn("user data erase failed", "module", e.Module(), "category", fault.CategoryOf(err).String())
			return 0, storeErr(errors.New("user data erase failed"))
		}
		removed += n
	}
	return removed, nil
}

// DiscordWorkspace is the workspace a Discord interaction acts for, created on first use
// (ADR 0028). The Discord user id comes from the interaction, never from user input.
func (s *Service) DiscordWorkspace(ctx context.Context, user id.DiscordUser) (id.Workspace, error) {
	ws, err := s.d.Store.EnsureDiscordWorkspace(ctx, user, s.d.Clock.Now())
	return ws, storeErr(err)
}

// FindDiscordWorkspace is the workspace of a Discord user who already has one. Unlike
// DiscordWorkspace it creates nothing, so a command that only reads (or a button pressed by a
// stranger) does not give anyone a workspace.
func (s *Service) FindDiscordWorkspace(ctx context.Context, user id.DiscordUser) (id.Workspace, bool, error) {
	ws, found, err := s.d.Store.DiscordWorkspace(ctx, user)
	return ws, found, storeErr(err)
}

// WorkspaceView is the requested workspace as seen by the actor. A workspace other than the
// actor's own is refused with the same ErrNotFound as one that does not exist, so its existence is
// not revealed.
func (s *Service) WorkspaceView(ctx context.Context, a actor.Actor, requested id.Workspace) (WorkspaceView, error) {
	if a.IsZero() || a.Workspace() != requested {
		return WorkspaceView{}, domain.ErrNotFound
	}
	rec, err := s.d.Store.Workspace(ctx, requested)
	if err != nil {
		return WorkspaceView{}, storeErr(err)
	}
	if rec == nil {
		return WorkspaceView{}, domain.ErrNotFound
	}
	chars, err := s.d.Store.WorkspaceCharacters(ctx, requested)
	if err != nil {
		return WorkspaceView{}, storeErr(err)
	}
	return WorkspaceView{ID: rec.ID, CreatedAt: rec.CreatedAt, Characters: chars, Discord: rec.Discord}, nil
}

// Dashboard is the dashboard data of the actor's own workspace; any other is ErrNotFound, exactly
// like a missing one.
func (s *Service) Dashboard(ctx context.Context, a actor.Actor, requested id.Workspace) (DashboardView, error) {
	view, err := s.WorkspaceView(ctx, a, requested)
	if err != nil {
		return DashboardView{}, err
	}
	if view.Discord == nil {
		return DashboardView{}, nil
	}
	rec, err := s.d.Store.User(ctx, *view.Discord)
	if err != nil {
		return DashboardView{}, storeErr(err)
	}
	var alerts *uint32
	if n, err := s.d.Alerts.ActiveAlerts(ctx, requested); err != nil {
		slog.Warn("alert count unavailable for dashboard", "category", fault.CategoryOf(err).String())
	} else {
		alerts = &n
	}
	st := &DiscordStatus{ActiveAlerts: alerts}
	if rec != nil {
		st.ConsentAt, st.Delivery = rec.ConsentAt, rec.Delivery
	}
	return DashboardView{Discord: st}, nil
}

// Logout unlinks every character. Consent and delivery state stay.
func (s *Service) Logout(ctx context.Context, user id.DiscordUser) (uint32, error) {
	// The unlink records each removal in its own transaction, then the listeners run. Unlinking
	// first matters: a consent that finishes while this runs checks membership again after storing
	// its grant, so it either sees the character gone and undoes itself, or stores before the
	// listener runs and is removed by it. If a listener fails the characters stay unlinked and the
	// removal stays pending; running logout again (or any later sign-in) retries it.
	n, err := s.d.Store.UnlinkAll(ctx, user)
	if err != nil {
		return 0, storeErr(err)
	}
	if err := s.RunPendingRemovals(ctx); err != nil {
		return 0, err
	}
	return n, nil
}

// RunPendingRemovals tells the removal listeners about every character that left a workspace and
// was not yet handled. Each row is cleared after every listener ran; a failure leaves it for the
// next call and is returned after the rest ran.
func (s *Service) RunPendingRemovals(ctx context.Context) error {
	if len(s.d.Listeners) == 0 {
		return nil
	}
	pending, err := s.d.Store.PendingRemovals(ctx)
	if err != nil {
		return storeErr(err)
	}
	failed := false
	for _, r := range pending {
		ok := true
		for _, l := range s.d.Listeners {
			if err := l.CharacterRemoved(ctx, r.Workspace, r.Character); err != nil {
				slog.Warn("character removal hook failed", "category", fault.CategoryOf(err).String())
				ok = false
				break
			}
		}
		if !ok {
			failed = true
			continue
		}
		if err := s.d.Store.ClearRemoval(ctx, r); err != nil {
			return storeErr(err)
		}
	}
	if failed {
		return storeErr(errors.New("character removal hook failed"))
	}
	return nil
}

// retryPendingRemovals is for callers that already succeeded at their own job: a failure is
// logged and the rows stay for the next attempt.
func (s *Service) retryPendingRemovals(ctx context.Context) {
	if err := s.RunPendingRemovals(ctx); err != nil {
		slog.Warn("character removal cleanup is still pending")
	}
}

// LinkedCharacter is the Discord user's primary linked character, nil when none.
func (s *Service) LinkedCharacter(ctx context.Context, user id.DiscordUser) (*domain.LinkedCharacter, error) {
	chars, err := s.d.Store.Characters(ctx, user)
	if err != nil {
		return nil, storeErr(err)
	}
	return primaryOf(chars), nil
}

func primaryOf(chars []domain.LinkedCharacter) *domain.LinkedCharacter {
	for i := range chars {
		if chars[i].Primary {
			return &chars[i]
		}
	}
	if len(chars) > 0 {
		return &chars[0]
	}
	return nil
}

// Profile is the Discord user's account summary.
func (s *Service) Profile(ctx context.Context, user id.DiscordUser) (Profile, error) {
	chars, err := s.d.Store.Characters(ctx, user)
	if err != nil {
		return Profile{}, storeErr(err)
	}
	rec, err := s.d.Store.User(ctx, user)
	if err != nil {
		return Profile{}, storeErr(err)
	}
	// Alerts can exist before the user has signed in anywhere, so the workspace they are counted
	// under is made now if it does not exist yet.
	ws, err := s.DiscordWorkspace(ctx, user)
	if err != nil {
		return Profile{}, err
	}
	var alerts uint32
	if n, err := s.d.Alerts.ActiveAlerts(ctx, ws); err != nil {
		slog.Warn("alert count unavailable for profile", "category", fault.CategoryOf(err).String())
	} else {
		alerts = n
	}
	p := Profile{User: user, Character: primaryOf(chars), ActiveAlerts: alerts}
	if rec != nil {
		created := rec.CreatedAt
		p.Delivery, p.ConsentAt, p.MemberSince = rec.Delivery, rec.ConsentAt, &created
	}
	return p, nil
}

// SendTestNotification sends one test message after the user confirmed consent, and records what
// happened. Permanent failures set "needs attention" and are never retried here.
func (s *Service) SendTestNotification(ctx context.Context, user id.DiscordUser, consent bool) (TestOutcome, error) {
	if !consent {
		return TestOutcome{}, domain.ErrConsentRequired
	}
	now := s.d.Clock.Now()
	// Check and stamp the cooldown in one transaction before sending, so concurrent confirmations
	// cannot both pass, and a crash or a failure still counts.
	claimed, retry, err := s.d.Store.ClaimTestSlot(ctx, user, now, TestCooldown)
	if err != nil {
		return TestOutcome{}, storeErr(err)
	}
	if !claimed {
		return TestOutcome{}, domain.TestTooSoon(retry)
	}
	if err := s.d.Store.RecordConsent(ctx, user, now); err != nil {
		return TestOutcome{}, storeErr(err)
	}
	err = s.d.Sink.SendDirect(ctx, user, notify.DirectMessage{
		Title: "EVE Companion test message",
		Body:  "Private notifications from EVE Companion are working. You will get alert messages here.",
	})
	if err == nil {
		if err := s.d.Store.RecordDelivery(ctx, user, domain.DeliveryOK(), now); err != nil {
			return TestOutcome{}, storeErr(err)
		}
		return TestDelivered, nil
	}
	var f *notify.Failure
	if errors.As(err, &f) && f.IsPermanent() {
		code := domain.CodeOther
		switch f.Kind {
		case notify.KindAppUninstalled:
			code = domain.CodeAppUninstalled
		case notify.KindBlocked:
			code = domain.CodeBlocked
		}
		if err := s.d.Store.RecordDelivery(ctx, user, domain.NeedsAttention(code), now); err != nil {
			return TestOutcome{}, storeErr(err)
		}
		return TestOutcome{Kind: KindNeedsAttention, Code: code}, nil
	}
	// Anything else, including an answer that was lost, taught nothing about the user's state.
	return TestTransientFailure, nil
}

// NotificationPermission is whether user may be sent notifications now: consent given and no
// permanent delivery failure recorded.
func (s *Service) NotificationPermission(ctx context.Context, user id.DiscordUser) (NotificationPermission, error) {
	rec, err := s.d.Store.User(ctx, user)
	if err != nil {
		return 0, storeErr(err)
	}
	switch {
	case rec == nil || rec.ConsentAt == nil:
		return NoConsent, nil
	case rec.Delivery.IsBlocked():
		return Blocked, nil
	}
	return Allowed, nil
}

// BlockDelivery records a permanent delivery failure found by another module. A check older than
// the stored one changes nothing, so a replayed block cannot override a newer test.
func (s *Service) BlockDelivery(ctx context.Context, user id.DiscordUser, code domain.DeliveryCode, at clock.Millis) error {
	return storeErr(s.d.Store.RecordDelivery(ctx, user, domain.NeedsAttention(code), at))
}

// limiter is a fixed one-minute window per key, driven by the caller's clock.
type limiter struct {
	limit int
	mu    sync.Mutex
	m     map[uint64]entry
}

type entry struct {
	window int64
	n      int
}

const pruneAt = 10_000

func newLimiter(limit int) *limiter { return &limiter{limit: limit, m: map[uint64]entry{}} }

func (l *limiter) allow(key uint64, now clock.Millis) bool {
	win := int64(now) / window.Milliseconds()
	if now < 0 {
		win = -1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.m) >= pruneAt {
		for k, e := range l.m {
			if e.window != win {
				delete(l.m, k)
			}
		}
	}
	e := l.m[key]
	if e.window != win {
		e = entry{window: win}
	}
	if e.n >= l.limit {
		l.m[key] = e
		return false
	}
	e.n++
	l.m[key] = e
	return true
}
