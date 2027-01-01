// Package application holds the grants use cases (ADR 0029): scoped consent, access tokens through
// refresh, disconnect, erasure and the sync entry. Only this module holds a refresh credential;
// every use case takes the actor whose workspace it acts for and refuses a resource of another
// workspace exactly like a missing one.
package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

const (
	maxFeatures  = 16
	refreshLease = 30 * time.Second
	// accessMargin is how long before expiry a cached access token stops being used.
	accessMargin = 60 * time.Second
)

// Deps are the ports the service needs.
type Deps struct {
	Store      Store
	Vault      Vault
	Characters Characters
	SSO        SSO
	Secrets    Secrets
	OneTime    OneTime
	Leases     Leaser
	Clock      clock.Clock
	Features   *domain.Features
	Purgers    []Purger
	Sources    []Source
	StateTTL   time.Duration
}

// Service is the grants use cases.
type Service struct {
	d Deps

	mu    sync.Mutex
	cache map[cacheKey]cached
}

type cacheKey struct {
	grant id.Grant
	gen   int64
}

type cached struct {
	token   secret.Secret
	expires clock.Millis
}

// New builds the service.
func New(d Deps) *Service { return &Service{d: d, cache: map[cacheKey]cached{}} }

// View is a grant as the browser sees it: no credential, no owner hash.
type View struct {
	ID        id.Grant
	Character id.Character
	Features  []string
	Scopes    []string
	Status    domain.Status
	CreatedAt clock.Millis
	UpdatedAt clock.Millis
	// Sources is one entry per registered source of the grant's features, in registration order.
	Sources []SyncRow
}

func viewOf(g domain.Grant) View {
	return View{ID: g.ID, Character: g.Character, Features: g.Features, Scopes: g.Scopes, Status: g.Status, CreatedAt: g.CreatedAt, UpdatedAt: g.UpdatedAt}
}

// sourcesOf lists the registered sources that belong to the grant's features. A source that has
// not run yet shows as ok with no times, as in the reference.
func (s *Service) sourcesOf(g domain.Grant, rows []SyncRow) []SyncRow {
	out := []SyncRow{}
	for _, src := range s.d.Sources {
		if !hasFeature(g.Features, src.Feature()) {
			continue
		}
		row := SyncRow{Source: src.Name(), State: "ok"}
		for _, r := range rows {
			if r.Source == src.Name() {
				row = r
			}
		}
		out = append(out, row)
	}
	return out
}

type pendingConsent struct {
	Workspace string   `json:"workspace"`
	Character uint64   `json:"character"`
	Owner     string   `json:"owner_hash"`
	Features  []string `json:"features"`
	Scopes    []string `json:"scopes"`
	Verifier  string   `json:"verifier"`
}

func consentKey(state string) string { return "grants:consent:" + state }

func unavailable(what string, err error) error {
	slog.Warn("grants failure", "step", what)
	return fmt.Errorf("%w: %s", domain.ErrUnavailable, what)
}

// OwnsState reports whether an OAuth state started a consent.
func (s *Service) OwnsState(state string) bool { return domain.OwnsState(state) }

// Offers lists the features this build offers, with the scopes each asks for.
func (s *Service) Offers() []domain.Feature { return s.d.Features.Offers() }

// List is the actor's grants.
func (s *Service) List(ctx context.Context, a actor.Actor) ([]View, error) {
	gs, err := s.d.Store.Grants(ctx, a.Workspace())
	if err != nil {
		return nil, unavailable("list", err)
	}
	rows, err := s.d.Store.SyncRows(ctx, a.Workspace())
	if err != nil {
		return nil, unavailable("list", err)
	}
	out := make([]View, 0, len(gs))
	for _, g := range gs {
		v := viewOf(g)
		v.Sources = s.sourcesOf(g, rows[g.ID.String()])
		out = append(out, v)
	}
	return out, nil
}

// StartConsent is the EVE URL that asks for exactly the scopes of the features, for one of the
// actor's own characters. The state is bound to the actor's workspace.
func (s *Service) StartConsent(ctx context.Context, a actor.Actor, ch id.Character, features []string) (string, error) {
	features = append([]string(nil), features...)
	sort.Strings(features)
	features = dedup(features)
	if len(features) > maxFeatures {
		return "", domain.Rejected(domain.MsgUnknownFeature)
	}
	scopes, ok := s.d.Features.ScopesFor(features)
	if !ok {
		return "", domain.Rejected(domain.MsgUnknownFeature)
	}
	owner, linked, err := s.d.Characters.Owner(ctx, a.Workspace(), ch)
	if err != nil {
		return "", unavailable("character lookup", err)
	}
	if !linked {
		return "", domain.ErrNotFound
	}
	if owner == "" {
		return "", domain.Rejected(domain.MsgOwnerUnconfirmed)
	}
	state, err := s.d.Secrets.State()
	if err != nil {
		return "", unavailable("state", err)
	}
	state = domain.StatePrefix + state
	verifier, challenge, err := s.d.Secrets.PKCE()
	if err != nil {
		return "", unavailable("pkce", err)
	}
	url, err := s.d.SSO.AuthorizeURL(ctx, state, challenge, scopes)
	if err != nil {
		return "", unavailable("authorize url", err)
	}
	raw, err := json.Marshal(pendingConsent{Workspace: a.Workspace().String(), Character: ch.Get(), Owner: owner, Features: features, Scopes: scopes, Verifier: verifier.Reveal()})
	if err != nil {
		return "", unavailable("encode", err)
	}
	stored, err := s.d.OneTime.Put(ctx, consentKey(state), string(raw), s.d.StateTTL)
	if err != nil || !stored {
		return "", unavailable("store state", err)
	}
	return url, nil
}

func dedup(sorted []string) []string {
	out := sorted[:0]
	for i, v := range sorted {
		if i == 0 || v != sorted[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// FinishConsent completes a consent from the shared OAuth callback. session is the workspace of the
// browser session that came back, or zero when it had none. Nothing is stored unless EVE returns
// the same character, the same account (owner) and every requested scope to the browser that
// started the consent, and the character is still linked when the credential is written. code is
// empty when the user cancelled.
func (s *Service) FinishConsent(ctx context.Context, session id.Workspace, state, code string) error {
	raw, found, err := s.d.OneTime.Take(ctx, consentKey(state))
	if err != nil {
		return unavailable("take state", err)
	}
	if !found {
		return domain.Rejected(domain.MsgExpired)
	}
	var p pendingConsent
	if json.Unmarshal([]byte(raw), &p) != nil {
		return domain.Rejected(domain.MsgExpired)
	}
	ws, err := id.ParseWorkspace(p.Workspace)
	if err != nil {
		return domain.Rejected(domain.MsgExpired)
	}
	if session.IsZero() || session != ws {
		return domain.Rejected(domain.MsgSession)
	}
	if code == "" {
		return domain.Rejected(domain.MsgCancelled)
	}
	tok, err := s.d.SSO.Exchange(ctx, code, secret.New(p.Verifier))
	if err != nil {
		if fault.CategoryOf(err) == fault.Authentication {
			// EVE refused the code or the token it returned: the user starts again, nothing is retried.
			slog.Warn("EVE refused an authorization code")
			return domain.Rejected(domain.MsgDeclined)
		}
		return unavailable("exchange", err)
	}
	ch := id.NewCharacter(p.Character)
	if tok.Character != ch || tok.OwnerHash == "" || tok.OwnerHash != p.Owner {
		s.revokeQuietly(ctx, tok.Refresh)
		return domain.Rejected(domain.MsgMismatch)
	}
	if !domain.CoversScopes(tok.Scopes, p.Scopes) {
		s.revokeQuietly(ctx, tok.Refresh)
		return domain.Rejected(domain.MsgScopes)
	}
	gid, err := s.d.Secrets.Grant()
	if err != nil {
		s.revokeQuietly(ctx, tok.Refresh)
		return unavailable("grant id", err)
	}
	sealed, err := s.d.Vault.Seal(tok.Refresh, Binding{Grant: gid, Workspace: ws, Character: ch})
	if err != nil {
		s.revokeQuietly(ctx, tok.Refresh)
		return unavailable("seal", err)
	}
	granted, previous, err := s.d.Store.Connect(ctx, NewGrant{ID: gid, Workspace: ws, Character: ch, OwnerHash: tok.OwnerHash,
		Scopes: p.Scopes, Features: p.Features, Sealed: sealed, Now: s.d.Clock.Now()})
	if err != nil {
		s.revokeQuietly(ctx, tok.Refresh)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Rejected(domain.MsgCharacterGone)
		}
		return unavailable("connect", err)
	}
	if previous != nil {
		// A re-consent replaced an older credential: it must not stay valid at EVE.
		s.afterDelete(ctx, []Credential{*previous})
	}
	// The access token of the consent is not kept: like the reference, the first use refreshes, which
	// also rotates the stored credential once, so what is stored and what EVE has agree from then on.
	_ = granted
	return nil
}

func (s *Service) revokeQuietly(ctx context.Context, refresh secret.Secret) {
	if refresh.Reveal() == "" {
		return
	}
	if err := s.d.SSO.Revoke(ctx, refresh); err != nil {
		slog.Warn("could not revoke a refresh token upstream")
	}
}

func (s *Service) remember(g id.Grant, gen int64, t Tokens) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache[cacheKey{g, gen}] = cached{token: t.Access, expires: t.ExpiresAt}
}

// Disconnect removes the actor's grant for a character, revokes its credential upstream and runs the
// feature purges. A character without a grant is ErrNotFound.
func (s *Service) Disconnect(ctx context.Context, a actor.Actor, ch id.Character) error {
	cred, err := s.d.Store.Disconnect(ctx, a.Workspace(), ch)
	if err != nil {
		return unavailable("disconnect", err)
	}
	if cred == nil {
		return domain.ErrNotFound
	}
	s.afterDelete(ctx, []Credential{*cred})
	return nil
}

// DisconnectGrant removes the actor's grant by id, which is how the browser names it. An id of
// another workspace, an unknown id and a grant that is already gone are the same ErrNotFound.
func (s *Service) DisconnectGrant(ctx context.Context, a actor.Actor, gid id.Grant) error {
	gs, err := s.d.Store.Grants(ctx, a.Workspace())
	if err != nil {
		return unavailable("grants", err)
	}
	for _, g := range gs {
		if g.ID == gid {
			return s.Disconnect(ctx, a, g.Character)
		}
	}
	return domain.ErrNotFound
}

// afterDelete revokes the deleted credentials upstream, forgets cached access tokens and settles the
// purges. All of it is best effort: the rows are gone, and the purge rows stay until settled.
func (s *Service) afterDelete(ctx context.Context, creds []Credential) {
	for _, c := range creds {
		s.forget(c.Grant.ID)
		if tok, err := s.d.Vault.Open(c.Sealed, Binding{Grant: c.Grant.ID, Workspace: c.Grant.Workspace, Character: c.Grant.Character}); err == nil {
			s.revokeQuietly(ctx, tok)
		}
	}
	if err := s.RunPurges(ctx); err != nil {
		slog.Warn("feature purge is still pending")
	}
}

func (s *Service) forget(g id.Grant) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.cache {
		if k.grant == g {
			delete(s.cache, k)
		}
	}
}

// RunPurges removes feature data of characters that left, then settles each row. It works with
// imports disabled. A failing purger leaves its row for the next run. Only features no grant covers
// are purged: data a reconnect owns is never removed (see MaintenanceStore.PurgeOwed).
func (s *Service) RunPurges(ctx context.Context) error {
	return runPurges(ctx, s.d.Store, s.d.Purgers)
}

// CharacterRemoved implements accounts' removal listener: a character that left a workspace loses
// its grant, and everything imported with it.
func (s *Service) CharacterRemoved(ctx context.Context, ws id.Workspace, ch id.Character) error {
	cred, err := s.d.Store.Disconnect(ctx, ws, ch)
	if err != nil {
		return unavailable("disconnect", err)
	}
	if cred != nil {
		s.afterDelete(ctx, []Credential{*cred})
		return nil
	}
	// No grant, but a purge may still be owed from an earlier attempt.
	return s.RunPurges(ctx)
}

// Module and EraseWorkspace implement accounts' workspace eraser.
func (s *Service) Module() string { return "grants" }

// EraseWorkspace deletes every grant of a workspace and the data imported with them, whether or not
// imports are switched on. Returns the rows removed.
func (s *Service) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	creds, err := s.d.Store.DisconnectWorkspace(ctx, ws)
	if err != nil {
		return 0, unavailable("erase", err)
	}
	s.afterDelete(ctx, creds)
	if err := s.RunPurges(ctx); err != nil {
		return 0, err
	}
	return uint64(len(creds)), nil
}

// AccessToken is a valid access token for the actor's grant on a character, refreshing under a
// per-grant lease when the cached one is near expiry. The generation it returns is the one the token
// belongs to: a caller that stores results must commit them only while the grant is still there.
func (s *Service) AccessToken(ctx context.Context, a actor.Actor, ch id.Character) (secret.Secret, int64, error) {
	grants, err := s.d.Store.Grants(ctx, a.Workspace())
	if err != nil {
		return secret.Secret{}, 0, unavailable("grants", err)
	}
	for _, g := range grants {
		if g.Character == ch {
			return s.tokenFor(ctx, g.ID, a.Workspace())
		}
	}
	return secret.Secret{}, 0, domain.ErrNotFound
}

// tokenFor reads the grant row, so a stale caller sees the current generation and status, then
// serves the cached token or refreshes.
func (s *Service) tokenFor(ctx context.Context, gid id.Grant, ws id.Workspace) (secret.Secret, int64, error) {
	cred, err := s.d.Store.Credential(ctx, gid)
	if err != nil {
		return secret.Secret{}, 0, unavailable("credential", err)
	}
	if cred == nil || cred.Grant.Workspace != ws {
		return secret.Secret{}, 0, domain.ErrNotFound
	}
	if cred.Grant.Status != domain.Active {
		return secret.Secret{}, 0, domain.ErrNeedsReauth
	}
	if t, ok := s.cachedToken(cred.Grant); ok {
		return t, cred.Grant.Generation, nil
	}
	lease, got, err := s.d.Leases.Acquire(ctx, "grants-refresh:"+gid.String(), refreshLease)
	if err != nil {
		return secret.Secret{}, 0, unavailable("lease", err)
	}
	if !got {
		return secret.Secret{}, 0, domain.ErrBusy
	}
	defer func() { _ = lease.Release(context.WithoutCancel(ctx)) }()
	// Another worker may have refreshed while this one waited for the lease; read again.
	if cred, err = s.d.Store.Credential(ctx, gid); err != nil {
		return secret.Secret{}, 0, unavailable("credential", err)
	}
	if cred == nil {
		return secret.Secret{}, 0, domain.ErrNotFound
	}
	if cred.Grant.Status != domain.Active {
		return secret.Secret{}, 0, domain.ErrNeedsReauth
	}
	if t, ok := s.cachedToken(cred.Grant); ok {
		return t, cred.Grant.Generation, nil
	}
	return s.refresh(ctx, *cred)
}

func (s *Service) cachedToken(g domain.Grant) (secret.Secret, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cache[cacheKey{g.ID, g.Generation}]
	if !ok || c.expires.Plus(-accessMargin) <= s.d.Clock.Now() {
		return secret.Secret{}, false
	}
	return c.token, true
}

func (s *Service) refresh(ctx context.Context, c Credential) (secret.Secret, int64, error) {
	g := c.Grant
	bind := Binding{Grant: g.ID, Workspace: g.Workspace, Character: g.Character}
	refresh, err := s.d.Vault.Open(c.Sealed, bind)
	switch {
	case errors.Is(err, ErrLegacyKey):
		// Sealed by the Rust backend: never opened here. The user consents again.
		s.markReauth(ctx, g)
		return secret.Secret{}, 0, errRejected
	case err != nil:
		// A key that is missing or a value that does not authenticate is a configuration or data
		// fault. The row is left alone: guessing "needs reauth" would hide a wrong key.
		slog.Error("a stored credential could not be opened")
		return secret.Secret{}, 0, unavailable("open credential", err)
	}
	tok, err := s.d.SSO.Refresh(ctx, refresh)
	if errors.Is(err, ErrGrantRejected) {
		s.markReauth(ctx, g)
		return secret.Secret{}, 0, errRejected
	}
	if err != nil {
		return secret.Secret{}, 0, unavailable("refresh", err)
	}
	if tok.Character != g.Character || tok.OwnerHash != g.OwnerHash {
		// The credential now belongs to another character or account (ADR 0029): the grant goes, what
		// its sources stored is purged, and neither the old nor the token EVE just issued stays valid.
		s.revokeQuietly(ctx, tok.Refresh)
		s.removeTransferred(ctx, g)
		return secret.Secret{}, 0, errRejected
	}
	sealed, err := s.d.Vault.Seal(tok.Refresh, bind)
	if err != nil {
		return secret.Secret{}, 0, unavailable("seal", err)
	}
	saved, err := s.d.Store.SaveRefresh(ctx, g.ID, g.Generation, sealed, s.d.Clock.Now())
	if err != nil {
		return secret.Secret{}, 0, unavailable("save refresh", err)
	}
	if !saved {
		// Disconnected or re-consented while EVE was answering: the new token belongs to a grant
		// that no longer exists in this form, and must not be used or kept.
		s.revokeQuietly(ctx, tok.Refresh)
		return secret.Secret{}, 0, domain.ErrStale
	}
	s.remember(g.ID, g.Generation, tok)
	return tok.Access, g.Generation, nil
}

// rejected is ErrNeedsReauth for a grant this call just found unusable, as opposed to one that
// already needed consent: only the first is recorded as the state of the source that was running.
type rejected struct{}

func (rejected) Error() string        { return domain.ErrNeedsReauth.Error() }
func (rejected) Is(target error) bool { return target == domain.ErrNeedsReauth }

var errRejected error = rejected{}

func (s *Service) markReauth(ctx context.Context, g domain.Grant) {
	if _, err := s.d.Store.MarkNeedsReauth(ctx, g.ID, g.Generation, s.d.Clock.Now()); err != nil {
		slog.Warn("could not mark a grant as needing consent again")
	}
	s.forget(g.ID)
}

// removeTransferred deletes a grant whose character changed hands. A grant a reconnect replaced while
// EVE was answering is left alone.
func (s *Service) removeTransferred(ctx context.Context, g domain.Grant) {
	cred, err := s.d.Store.RemoveAt(ctx, g)
	if err != nil {
		slog.Warn("could not remove a grant whose character changed hands")
		return
	}
	if cred != nil {
		s.afterDelete(ctx, []Credential{*cred})
	}
}

// Lookup is the grant row behind a job payload's id. The job adapter mints the actor from the
// workspace it returns, so the payload never names a workspace.
func (s *Service) Lookup(ctx context.Context, gid id.Grant) (domain.Grant, error) {
	cred, err := s.d.Store.Credential(ctx, gid)
	if err != nil {
		return domain.Grant{}, unavailable("lookup", err)
	}
	if cred == nil {
		return domain.Grant{}, domain.ErrNotFound
	}
	return cred.Grant, nil
}

// SyncGrant runs one source for the actor's grant. The job adapter minted the actor from the row
// Lookup returned; a grant of another workspace is ErrNotFound here as well, so a forged or stale
// payload cannot reach another workspace's credential. A grant that changed since the job was
// scheduled (expectedGen) is ErrStale: the caller drops the job.
func (s *Service) SyncGrant(ctx context.Context, a actor.Actor, gid id.Grant, source string, expectedGen int64) error {
	var src Source
	for _, c := range s.d.Sources {
		if c.Name() == source {
			src = c
		}
	}
	cred, err := s.d.Store.Credential(ctx, gid)
	if err != nil {
		return unavailable("credential", err)
	}
	if cred == nil || cred.Grant.Workspace != a.Workspace() {
		return domain.ErrNotFound
	}
	g := cred.Grant
	if g.Generation != expectedGen {
		return domain.ErrStale
	}
	if g.Status != domain.Active {
		return domain.ErrNeedsReauth
	}
	if src == nil {
		return fmt.Errorf("%w: no source named %q", domain.ErrNotFound, source)
	}
	enabled := false
	for _, f := range g.Features {
		enabled = enabled || f == src.Feature()
	}
	if !enabled {
		return domain.ErrNotFound
	}
	now := s.d.Clock.Now()
	// A replay of a finished job, or a delivery inside a cool-down, ends without calling ESI.
	row, err := s.d.Store.SyncRow(ctx, gid, source)
	if err != nil {
		return unavailable("sync state", err)
	}
	if row != nil && row.NextEligibleAt != nil && *row.NextEligibleAt > now {
		return nil
	}
	token, gen, err := s.tokenFor(ctx, gid, a.Workspace())
	if err != nil {
		if errors.Is(err, errRejected) {
			// EVE no longer accepts the credential: the source that was running shows it.
			s.recordQuietly(ctx, gid, expectedGen, source, SyncOutcome{Now: now, State: domain.SyncReauthRequired})
		}
		return err
	}
	if gen != expectedGen {
		return domain.ErrStale
	}
	report, err := src.Sync(ctx, a, g.Character, token)
	if err != nil {
		return s.syncFailed(ctx, g, source, err, now)
	}
	if err := s.settleAfterSync(ctx, a, g, src.Feature()); err != nil {
		return err
	}
	done := s.d.Clock.Now()
	// A source that reports no cache expiry is still not run again before half its interval, so a
	// redelivered job is told apart from the next scheduled run.
	wait := max(report.NextEligibleIn, src.Interval()/2)
	next := done.Plus(wait)
	recorded, err := s.d.Store.RecordSync(ctx, gid, expectedGen, source, SyncOutcome{Now: done, Complete: true, State: domain.SyncOK, NextEligibleAt: &next})
	if err != nil {
		return unavailable("record sync", err)
	}
	if recorded && report.NextEligibleIn > src.Interval() {
		if err := s.d.Store.DeferSync(ctx, gid, source, done.Plus(report.NextEligibleIn)); err != nil {
			return unavailable("defer sync", err)
		}
	}
	return nil
}

// recordQuietly writes a sync outcome that is only informative: a failure to write it must not
// change what the caller returns.
func (s *Service) recordQuietly(ctx context.Context, gid id.Grant, gen int64, source string, o SyncOutcome) {
	if _, err := s.d.Store.RecordSync(ctx, gid, gen, source, o); err != nil {
		slog.Warn("could not record a sync outcome")
	}
}

// syncFailed classifies the failure of a source by its fault category, records it for the source
// and returns what the job system should do with it. The grant is checked first: a run for a grant
// that was disconnected or replaced meanwhile has nothing to record, and its failure is moot.
func (s *Service) syncFailed(ctx context.Context, g domain.Grant, source string, cause error, now clock.Millis) error {
	if fault.IsCancellation(cause) || fault.IsAmbiguous(cause) {
		return cause
	}
	cur, err := s.d.Store.Credential(ctx, g.ID)
	if err != nil {
		return unavailable("credential", err)
	}
	if cur == nil || cur.Grant.Generation != g.Generation {
		return domain.ErrStale
	}
	out := SyncOutcome{Now: now}
	switch category := fault.CategoryOf(cause); category {
	case fault.RateLimited:
		wait := fault.RetryOf(cause).After
		until := now.Plus(wait)
		out.State, out.NextEligibleAt = domain.SyncRateLimited, &until
	case fault.Authentication:
		// ESI refused the token: only the player can fix it, so the job ends without an error.
		marked, err := s.d.Store.MarkNeedsReauth(ctx, g.ID, g.Generation, now)
		if err != nil {
			return unavailable("mark needs reauth", err)
		}
		s.forget(g.ID)
		if marked {
			out.State = domain.SyncReauthRequired
			s.recordQuietly(ctx, g.ID, g.Generation, source, out)
		}
		return nil
	case fault.TransientInfra, fault.StaleData:
		out.State = domain.SyncStale
	default:
		out.State = domain.SyncUpstreamError
	}
	s.recordQuietly(ctx, g.ID, g.Generation, source, out)
	return cause
}

// settleAfterSync closes the window in which a disconnect runs while a source is still writing: the
// disconnect purged before the sync committed, so the committed data would stay for a character
// that no longer has a grant. When the character has no grant with the feature any more, what the
// sync wrote is purged again. A new consent for the same character keeps the data: its own sync
// replaces it, and purging here could remove what that sync just wrote.
func (s *Service) settleAfterSync(ctx context.Context, a actor.Actor, g domain.Grant, feature string) error {
	current, err := s.d.Store.Grants(ctx, a.Workspace())
	if err != nil {
		return unavailable("grants", err)
	}
	for _, c := range current {
		if c.Character != g.Character || !hasFeature(c.Features, feature) {
			continue
		}
		if c.ID == g.ID {
			return nil
		}
		return domain.ErrStale
	}
	for _, pu := range s.d.Purgers {
		if err := pu.Purge(ctx, a.Workspace(), g.Character, []string{feature}); err != nil {
			slog.Warn("feature purge after a sync failed", "purger", pu.Name())
			// The disconnect that settled its own purge is long gone: without a row the data this
			// sync wrote would stay for good. The sweep retries it.
			if oerr := s.d.Store.OwePurge(ctx, a.Workspace(), g.Character, []string{feature}); oerr != nil {
				slog.Warn("a purge owed after a sync could not be recorded")
			}
			return unavailable("purge after sync", err)
		}
	}
	return domain.ErrStale
}

func hasFeature(list []string, f string) bool {
	for _, x := range list {
		if x == f {
			return true
		}
	}
	return false
}
