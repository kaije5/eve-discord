package pgstore_test

// The grants use cases run here against the real PostgreSQL store, the real vault and a controlled
// fake of EVE single sign-on. They live in an adapters package because the architecture rules let only
// adapters import both the application and a store.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/eve"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/vault"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const (
	t0       = clock.Millis(1_800_000_000_000)
	redirect = "https://app.example.test/auth/callback"
	scopeA   = "esi-a.read_a.v1"
	scopeB   = "esi-b.read_b.v1"
)

func as(ws id.Workspace) authority.Actor { return authority.Mint(ws) }

func newWorkspace(t *testing.T) id.Workspace {
	t.Helper()
	ws, err := id.ParseWorkspace(id.Random{}.Hex())
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func char(n uint64) id.Character { return id.NewCharacter(n) }

// oneTime is a map with set-if-absent and take.
type oneTime struct {
	mu sync.Mutex
	m  map[string]string
}

func (o *oneTime) Put(_ context.Context, k, v string, _ time.Duration) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.m[k]; ok {
		return false, nil
	}
	o.m[k] = v
	return true, nil
}

func (o *oneTime) Take(_ context.Context, k string) (string, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	v, ok := o.m[k]
	delete(o.m, k)
	return v, ok, nil
}

// leaser grants a name to one holder at a time.
type leaser struct {
	mu    sync.Mutex
	held  map[string]bool
	taken []string
	// onAcquire runs after a lease was taken, outside the leaser's lock (another process may act).
	onAcquire func()
}

type lease struct {
	l    *leaser
	name string
}

func (l *leaser) Acquire(_ context.Context, name string, _ time.Duration) (application.Lease, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.held[name] {
		return nil, false, nil
	}
	l.held[name] = true
	l.taken = append(l.taken, name)
	if l.onAcquire != nil {
		hook := l.onAcquire
		l.mu.Unlock()
		hook()
		l.mu.Lock()
	}
	return lease{l, name}, true, nil
}

func (x lease) Release(context.Context) error {
	x.l.mu.Lock()
	defer x.l.mu.Unlock()
	delete(x.l.held, x.name)
	return nil
}

func (l *leaser) hold(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held[name] = true
}

// hookSSO lets a test change what the SSO adapter returns or run code while EVE "answers".
type hookSSO struct {
	application.SSO
	mu         sync.Mutex
	onRefresh  func()
	trimScopes bool
	refreshes  int
	otherOwner string
	revokeErr  error
	otherChar  uint64
	seen       []string // refresh tokens EVE was asked about, in order
}

func (h *hookSSO) Exchange(ctx context.Context, code string, v secret.Secret) (application.Tokens, error) {
	t, err := h.SSO.Exchange(ctx, code, v)
	if h.trimScopes && len(t.Scopes) > 1 {
		t.Scopes = t.Scopes[:1]
	}
	return t, err
}

// Revoke fails when a test asks for it; otherwise it reaches the fake server.
func (h *hookSSO) Revoke(ctx context.Context, r secret.Secret) error {
	if h.revokeErr != nil {
		return h.revokeErr
	}
	return h.SSO.Revoke(ctx, r)
}

func (h *hookSSO) Refresh(ctx context.Context, r secret.Secret) (application.Tokens, error) {
	h.mu.Lock()
	h.refreshes++
	h.seen = append(h.seen, r.Reveal())
	hook := h.onRefresh
	h.mu.Unlock()
	t, err := h.SSO.Refresh(ctx, r)
	if err == nil && h.otherOwner != "" {
		t.OwnerHash = h.otherOwner
	}
	if err == nil && h.otherChar != 0 {
		t.Character = char(h.otherChar)
	}
	if hook != nil {
		hook()
	}
	return t, err
}

type source struct {
	mu     sync.Mutex
	name   string
	feat   string
	calls  []syncCall
	err    error
	report application.SyncReport
	// interval is what the source says it syncs every; zero means one hour.
	interval time.Duration
	onSync   func() // runs inside Sync, to play something happening while the source works
}

type syncCall struct {
	ws    id.Workspace
	ch    id.Character
	token string
}

func (s *source) Name() string    { return s.name }
func (s *source) Feature() string { return s.feat }
func (s *source) Interval() time.Duration {
	if s.interval == 0 {
		return time.Hour
	}
	return s.interval
}
func (s *source) Sync(_ context.Context, a authority.Actor, ch id.Character, token secret.Secret) (application.SyncReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, syncCall{a.Workspace(), ch, token.Reveal()})
	if s.onSync != nil {
		s.onSync()
	}
	return s.report, s.err
}

type purger struct {
	mu    sync.Mutex
	calls []string
	fail  bool
	// onPurge runs at the start of every purge, outside the purger's own lock.
	onPurge func()
}

func (p *purger) Name() string { return "test-purger" }
func (p *purger) Purge(_ context.Context, ws id.Workspace, ch id.Character, features []string) error {
	if p.onPurge != nil {
		p.onPurge()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		return errors.New("purge store down")
	}
	p.calls = append(p.calls, ws.String()+"/"+strconv.FormatUint(ch.Get(), 10)+"/"+strings.Join(features, ","))
	return nil
}

type rig struct {
	t       *testing.T
	svc     *application.Service
	store   *pgstore.Store
	srv     *ssotest.Server
	sso     *hookSSO
	clk     *clock.Manual
	leases  *leaser
	purger  *purger
	src     *source
	vault   *vault.Ring
	raw     *pgx.Conn
	oneTime *oneTime
}

func newRig(t *testing.T) *rig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 16, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	clk := clock.NewManual(t0)
	srv := ssotest.New(t, clk)
	client, err := sso.New(srv.Config(redirect, nil), clk)
	if err != nil {
		t.Fatal(err)
	}
	ring, err := vault.New(key(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	feats, err := domain.NewFeatures([]domain.Feature{{Name: "inventory", Scopes: []string{scopeA}}, {Name: "wallet", Scopes: []string{scopeA, scopeB}}})
	if err != nil {
		t.Fatal(err)
	}
	store := pgstore.New(pool)
	r := &rig{t: t, store: store, srv: srv, sso: &hookSSO{SSO: eve.NewSSO(client)}, clk: clk, leases: &leaser{held: map[string]bool{}},
		purger: &purger{}, src: &source{name: "inventory-sync", feat: "inventory"}, vault: ring, raw: pgtest.Connect(t, db),
		oneTime: &oneTime{m: map[string]string{}}}
	r.svc = application.New(application.Deps{Store: store, Vault: ring, Characters: store, SSO: r.sso, Secrets: eve.Secrets{}, OneTime: r.oneTime,
		Leases: r.leases, Clock: clk, Features: feats, Purgers: []application.Purger{r.purger}, Sources: []application.Source{r.src}, StateTTL: 10 * time.Minute})
	return r
}

func key(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

// link puts a character into a workspace the way accounts does.
func (r *rig) link(ws id.Workspace, ch uint64, owner string) {
	r.t.Helper()
	ctx := context.Background()
	if _, err := r.raw.Exec(ctx, `INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES ($1, 1) ON CONFLICT DO NOTHING`, ws.String()); err != nil {
		r.t.Fatal(err)
	}
	var ownerArg any = owner
	if owner == "" {
		ownerArg = nil
	}
	if _, err := r.raw.Exec(ctx, `INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at, owner_hash)
VALUES ($1, $2, 'Pilot', CASE WHEN EXISTS (SELECT 1 FROM accounts_characters WHERE workspace_id = $2 AND is_primary = 1 AND character_id <> $1) THEN 0 ELSE 1 END, 1, $3) ON CONFLICT (character_id) DO UPDATE SET workspace_id = excluded.workspace_id, owner_hash = excluded.owner_hash`, int64(ch), ws.String(), ownerArg); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) unlink(ch uint64) {
	r.t.Helper()
	if _, err := r.raw.Exec(context.Background(), `DELETE FROM accounts_characters WHERE character_id = $1`, int64(ch)); err != nil {
		r.t.Fatal(err)
	}
}

// consent plays a full consent in the browser for a linked character and returns the error of the
// callback. EVE answers with owner and scopes as given.
func (r *rig) consent(ws id.Workspace, ch uint64, owner string, features ...string) error {
	r.t.Helper()
	ctx := context.Background()
	r.srv.NextLogin(ssotest.Claims{Character: ch, Name: "Pilot", Owner: owner})
	u, err := r.svc.StartConsent(ctx, as(ws), char(ch), features)
	if err != nil {
		return err
	}
	return r.svc.FinishConsent(ctx, ws, stateOf(r.t, u), codeFor(r.t, u))
}

func (r *rig) count(table string) int {
	r.t.Helper()
	var n int
	if err := r.raw.QueryRow(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}
