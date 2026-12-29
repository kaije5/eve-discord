// Package web is the browser face of the accounts module (ADR 0028): the sign-in start, the OAuth
// callback, /api/v1/me, the dashboard and sign-out. Every reply is no-store; the session cookie is
// the only credential; state-changing requests also need the configured origin and the session's
// anti-forgery token. It implements webauth.Authenticator for the other modules' browser routes.
package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const csrfHeader = "X-CSRF-Token"

// Accounts is the part of the use cases this adapter calls.
type Accounts interface {
	BeginWebLogin(ctx context.Context, client netip.Addr, returnTo string) (application.WebLoginStart, error)
	CompleteCallback(ctx context.Context, state, code, binding string) (application.CallbackOutcome, error)
	CancelLogin(ctx context.Context, state string)
	SessionWorkspace(ctx context.Context, token string) (id.Workspace, error)
	WorkspaceView(ctx context.Context, a actor.Actor, requested id.Workspace) (application.WorkspaceView, error)
	Dashboard(ctx context.Context, a actor.Actor, requested id.Workspace) (application.DashboardView, error)
	EndSession(ctx context.Context, token string) error
	CSRFToken(sessionToken string) string
	CSRFMatches(sessionToken, presented string) bool
	LoginTTL() time.Duration
	SessionTTL() time.Duration
}

// GrantCallback is the grants module's half of the shared OAuth callback (ADR 0029). It owns the
// states its consents started, and finishes them for the browser session that started them.
type GrantCallback interface {
	OwnsState(state string) bool
	// Finish completes a consent. session is the browser's session cookie, if it sent one; code is
	// empty when the user cancelled or EVE refused. It returns text safe to show.
	Finish(ctx context.Context, session, state, code string) (message string, err error)
}

// Settings is how the routes behave for one deployment.
type Settings struct {
	// PublicOrigin is scheme://host[:port] of the public address: the only Origin a sign-out accepts.
	PublicOrigin string
	// Secure makes cookies Secure and __Host- prefixed (https). Plain http is for local development.
	Secure bool
	// CallbackPath is the path of the registered redirect URI.
	CallbackPath string
	// TrustedProxies are the proxies whose X-Forwarded-For is believed when counting sign-in starts.
	TrustedProxies []netip.Prefix
	// Modules are the flags /api/v1/me reports.
	Modules Modules
}

// Modules says which optional modules are on.
type Modules struct {
	Grants, Inventory, Contracts, Logistics, Finance, Today, Industry, Colonies, Planning bool
}

// Handler serves the routes.
type Handler struct {
	svc     Accounts
	set     Settings
	grants  GrantCallback
	session string
	loginCk string
}

// New builds the handler; grants may be nil.
func New(svc Accounts, set Settings, grants GrantCallback) *Handler {
	prefix := ""
	if set.Secure {
		prefix = "__Host-"
	}
	return &Handler{svc: svc, set: set, grants: grants, session: prefix + "eve_session", loginCk: prefix + "eve_login"}
}

// Mounts are the routes to hand to httpserver.Build.
func (h *Handler) Mounts() []httpserver.Mount {
	return []httpserver.Mount{
		{Pattern: "/api/v1/session/login", Handler: methods(http.MethodGet, h.login)},
		{Pattern: "/api/v1/session/logout", Handler: methods(http.MethodPost, h.logout)},
		{Pattern: "/api/v1/me", Handler: methods(http.MethodGet, h.me)},
		{Pattern: "/api/v1/dashboard", Handler: methods(http.MethodGet, h.dashboard)},
		{Pattern: "GET " + h.set.CallbackPath, Handler: http.HandlerFunc(h.callback)},
	}
}

func methods(method string, f http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			w.Header().Set("Allow", method)
			apiError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		f(w, r)
	})
}

func private(w http.ResponseWriter) {
	hd := w.Header()
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Referrer-Policy", "no-referrer")
}

func apiError(w http.ResponseWriter, status int, code string) {
	private(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + code + `"}`))
}

func writeJSON(w http.ResponseWriter, v any) {
	private(w)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handler) cookie(name, value string, maxAge time.Duration) string {
	secure := ""
	if h.set.Secure {
		secure = "; Secure"
	}
	return fmt.Sprintf("%s=%s; Path=/; Max-Age=%d; HttpOnly; SameSite=Lax%s", name, value, int64(maxAge/time.Second), secure)
}

func (h *Handler) clear(w http.ResponseWriter, name string) {
	w.Header().Add("Set-Cookie", h.cookie(name, "", 0))
}

// cookieValue is the value of the named cookie from any Cookie header, if present and not empty.
func cookieValue(r *http.Request, name string) string {
	for _, line := range r.Header.Values("Cookie") {
		for _, part := range strings.Split(line, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && k == name && v != "" {
				return v
			}
		}
	}
	return ""
}

func (h *Handler) clientOf(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return domain.ClientAddress(ap.Addr(), strings.Join(r.Header.Values("X-Forwarded-For"), ","), h.set.TrustedProxies)
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	start, err := h.svc.BeginWebLogin(r.Context(), h.clientOf(r), r.URL.Query().Get("return"))
	if err != nil {
		slog.Warn("browser sign-in could not start", "kind", errKind(err))
		h.failPage(w, err, true)
		return
	}
	private(w)
	w.Header().Add("Set-Cookie", h.cookie(h.loginCk, start.Binding.Reveal(), h.svc.LoginTTL()))
	http.Redirect(w, r, start.URL, http.StatusSeeOther)
}

func errKind(err error) string {
	var de *domain.Error
	if errors.As(err, &de) {
		return de.Category().String()
	}
	return "unclassified"
}

// failure maps an accounts error to the JSON a session failure answers: a storage failure keeps the
// cookie and says unavailable; everything else means the session is not usable.
func (h *Handler) sessionFailure(w http.ResponseWriter, err error, hadCookie bool) {
	var de *domain.Error
	if errors.As(err, &de) && de.IsStore() {
		slog.Warn("browser request failed on storage")
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !errors.As(err, &de) {
		slog.Warn("browser request failed on an unclassified error")
		apiError(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if hadCookie {
		h.clear(w, h.session)
	}
	apiError(w, http.StatusUnauthorized, "unauthenticated")
}

// Read implements webauth.Authenticator.
func (h *Handler) Read(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	token := cookieValue(r, h.session)
	if token == "" {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return actor.Actor{}, false
	}
	ws, err := h.svc.SessionWorkspace(r.Context(), token)
	if err != nil {
		h.sessionFailure(w, err, true)
		return actor.Actor{}, false
	}
	return authority.Mint(ws), true
}

func (h *Handler) originOK(r *http.Request) bool { return r.Header.Get("Origin") == h.set.PublicOrigin }

// Mutate implements webauth.Authenticator.
func (h *Handler) Mutate(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	// The browser sends Origin on every cross-site POST or DELETE; one without it, or from anywhere
	// else, is refused before the session is looked at.
	if !h.originOK(r) {
		apiError(w, http.StatusForbidden, "forbidden")
		return actor.Actor{}, false
	}
	token := cookieValue(r, h.session)
	if token == "" {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return actor.Actor{}, false
	}
	if !h.svc.CSRFMatches(token, r.Header.Get(csrfHeader)) {
		apiError(w, http.StatusForbidden, "forbidden")
		return actor.Actor{}, false
	}
	ws, err := h.svc.SessionWorkspace(r.Context(), token)
	if err != nil {
		h.sessionFailure(w, err, true)
		return actor.Actor{}, false
	}
	return authority.Mint(ws), true
}

func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	a, ok := h.Read(w, r)
	if !ok {
		return
	}
	view, err := h.svc.WorkspaceView(r.Context(), a, a.Workspace())
	if err != nil {
		h.sessionFailure(w, err, true)
		return
	}
	type character struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Primary bool   `json:"primary"`
	}
	chars := make([]character, 0, len(view.Characters))
	for _, c := range view.Characters {
		chars = append(chars, character{ID: strconv.FormatUint(c.Character.Get(), 10), Name: c.Name, Primary: c.Primary})
	}
	m := h.set.Modules
	writeJSON(w, map[string]any{
		"workspace":         map[string]string{"id": view.ID.String(), "created_at_unix_ms": strconv.FormatInt(int64(view.CreatedAt), 10)},
		"characters":        chars,
		"discord_connected": view.Discord != nil,
		"csrf_token":        h.svc.CSRFToken(cookieValue(r, h.session)),
		"modules": map[string]bool{"grants": m.Grants, "inventory": m.Inventory, "contracts": m.Contracts, "logistics": m.Logistics,
			"finance": m.Finance, "today": m.Today, "industry": m.Industry, "colonies": m.Colonies, "planning": m.Planning},
	})
}

func (h *Handler) dashboard(w http.ResponseWriter, r *http.Request) {
	a, ok := h.Read(w, r)
	if !ok {
		return
	}
	view, err := h.svc.Dashboard(r.Context(), a, a.Workspace())
	if err != nil {
		h.sessionFailure(w, err, true)
		return
	}
	if view.Discord == nil {
		writeJSON(w, map[string]any{"discord": nil})
		return
	}
	d := view.Discord
	delivery, reason := "unknown", (*string)(nil)
	switch {
	case d.Delivery.IsOK():
		delivery = "ok"
	case d.Delivery.IsBlocked():
		delivery = "needs_attention"
		code, _ := d.Delivery.Code()
		s := string(code)
		reason = &s
	}
	var consent *string
	if d.ConsentAt != nil {
		s := strconv.FormatInt(int64(*d.ConsentAt), 10)
		consent = &s
	}
	writeJSON(w, map[string]any{"discord": map[string]any{"consent_at_unix_ms": consent, "delivery": delivery, "delivery_reason": reason, "active_alerts": d.ActiveAlerts}})
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if !h.originOK(r) {
		apiError(w, http.StatusForbidden, "forbidden")
		return
	}
	token := cookieValue(r, h.session)
	if token == "" {
		apiError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	if !h.svc.CSRFMatches(token, r.Header.Get(csrfHeader)) {
		apiError(w, http.StatusForbidden, "forbidden")
		return
	}
	if err := h.svc.EndSession(r.Context(), token); err != nil {
		h.sessionFailure(w, err, false)
		return
	}
	private(w)
	h.clear(w, h.session)
	w.WriteHeader(http.StatusNoContent)
}

// callback finishes whichever login or consent the redirect belongs to.
func (h *Handler) callback(w http.ResponseWriter, r *http.Request) {
	binding := cookieValue(r, h.loginCk)
	if binding != "" {
		// The login cookie is good for one attempt, whatever the outcome. The clearing is added
		// last, after whatever cookie the outcome sets, as the Rust application does.
		w = &lateCookie{ResponseWriter: w, cookie: h.cookie(h.loginCk, "", 0)}
	}
	h.finishCallback(w, r, binding, cookieValue(r, h.session))
}

// lateCookie appends one Set-Cookie header at the moment the response head is written.
type lateCookie struct {
	http.ResponseWriter
	cookie string
	sent   bool
}

func (l *lateCookie) WriteHeader(status int) {
	if !l.sent {
		l.sent = true
		l.Header().Add("Set-Cookie", l.cookie)
	}
	l.ResponseWriter.WriteHeader(status)
}

func (l *lateCookie) Write(b []byte) (int, error) {
	if !l.sent {
		l.WriteHeader(http.StatusOK)
	}
	return l.ResponseWriter.Write(b)
}

func (h *Handler) finishCallback(w http.ResponseWriter, r *http.Request, binding, session string) {
	browser := binding != ""
	q := r.URL.Query()
	state, code, refused := q.Get("state"), q.Get("code"), q.Has("error")
	ctx := r.Context()
	if state == "" {
		h.failPage(w, domain.ErrInvalidOrExpiredLogin, browser)
		return
	}
	if h.grants != nil && h.grants.OwnsState(state) {
		if refused {
			code = ""
		}
		h.finishGrant(w, r, session, state, code)
		return
	}
	// The user cancelled at EVE, or EVE refused: burn the state so the link cannot be reused.
	if refused || code == "" {
		h.svc.CancelLogin(ctx, state)
		msg := "The login did not complete. Run /eve-login in Discord to start again."
		switch {
		case browser && refused:
			msg = "The sign-in was cancelled. Go back to the app to try again."
		case browser:
			msg = "The sign-in did not complete. Go back to the app to start again."
		case refused:
			msg = "The login was cancelled. Run /eve-login in Discord to try again."
		}
		page(w, http.StatusBadRequest, "Login failed", msg)
		return
	}
	out, err := h.svc.CompleteCallback(ctx, state, code, binding)
	if err != nil {
		slog.Warn("login callback failed", "kind", errKind(err))
		h.failPage(w, err, browser)
		return
	}
	switch {
	case out.Linked != nil:
		slog.Info("eve character linked", "newly_linked", out.Linked.NewlyLinked)
		page(w, http.StatusOK, "EVE character linked", fmt.Sprintf("<strong>%s</strong> is now linked to Discord account %d. You can close this page and return to Discord. Run /eve-profile to see your account.",
			html.EscapeString(out.Linked.Name), out.Linked.User.Get()), true)
	case out.SignedIn != nil:
		slog.Info("browser signed in", "outcome", string(out.SignedIn.Outcome))
		private(w)
		w.Header().Add("Set-Cookie", h.cookie(h.session, out.SignedIn.Token.Reveal(), h.svc.SessionTTL()))
		http.Redirect(w, r, out.SignedIn.ReturnTo, http.StatusSeeOther)
	default:
		h.failPage(w, domain.ErrInvalidOrExpiredLogin, browser)
	}
}

func (h *Handler) finishGrant(w http.ResponseWriter, r *http.Request, session, state, code string) {
	msg, err := h.grants.Finish(r.Context(), session, state, code)
	switch {
	case err == nil:
		private(w)
		http.Redirect(w, r, domain.DefaultReturn, http.StatusSeeOther)
	case errors.Is(err, ErrGrantRejected):
		page(w, http.StatusBadRequest, "Connection failed", msg)
	default:
		slog.Warn("grant callback failed")
		page(w, http.StatusServiceUnavailable, "Connection failed", "Connecting the character is not available right now. Go back to the app and try again in a few minutes.")
	}
}

// ErrGrantRejected is what a GrantCallback returns for a consent that cannot be finished and whose
// message is safe to show; any other error answers "unavailable".
var ErrGrantRejected = errors.New("grant consent rejected")

// page writes a small HTML page. text is escaped unless it is already safe HTML (trusted true).
func page(w http.ResponseWriter, status int, heading, body string, trusted ...bool) {
	if len(trusted) == 0 || !trusted[0] {
		body = html.EscapeString(body)
	}
	hd := w.Header()
	hd.Set("Content-Type", "text/html; charset=utf-8")
	hd.Set("Cache-Control", "no-store")
	hd.Set("Referrer-Policy", "no-referrer")
	hd.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	hd.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>EVE Companion</title><style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;line-height:1.5}</style></head><body><h1>%s</h1><p>%s</p></body></html>`,
		html.EscapeString(heading), body)
}

func (h *Handler) failPage(w http.ResponseWriter, err error, browser bool) {
	var de *domain.Error
	status, msg := http.StatusInternalServerError, "Something went wrong. Try again in a few minutes."
	if errors.As(err, &de) {
		status, msg = de.HTTPStatus(), de.UserMessage()
		if browser && errors.Is(err, domain.ErrInvalidOrExpiredLogin) {
			msg = "This sign-in link has expired or was already used. Go back to the app and sign in again."
		}
	}
	page(w, status, "Login failed", msg)
}
