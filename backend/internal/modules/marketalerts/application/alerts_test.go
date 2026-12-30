package application_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

const t0 = clock.Millis(1_800_000_000_000)

var (
	forge = market.Market{Region: 10000002, Type: 34}
	alice = id.NewDiscordUser(111)
	bob   = id.NewDiscordUser(222)
)

func price(h int64) money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return p
}

func pptr(h int64) *money.Price { p := price(h); return &p }

type seq struct{ n int }

func (s *seq) New() string { s.n++; return fmt.Sprintf("00000000-0000-4000-8000-%012d", s.n) }

// ---- in-memory store: the same compare-and-set rules the PostgreSQL store enforces.

type memStore struct {
	mu        sync.Mutex
	alerts    map[application.AlertID]*application.Alert
	next      int64
	crossings map[string]application.Crossing // by event key
	unusable  []application.AlertID
	kicks     []job.Envelope
	conflicts int // WriteEvaluation reports "not written" this many times before it works
	writes    int
	limit     bool
	// pauseAllowed stands for the store's newest-sent-trigger check inside Change.
	pauseAllowed func(application.AlertID, int64) bool
}

func newMem() *memStore {
	return &memStore{alerts: map[application.AlertID]*application.Alert{}, crossings: map[string]application.Crossing{}}
}

func (m *memStore) Create(_ context.Context, n application.NewAlert) (application.AlertID, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limit {
		return 0, false, nil
	}
	held := uint32(0)
	for _, a := range m.alerts {
		if a.Owner == n.Owner && (a.Status == application.Active || a.Status == application.Paused) {
			held++
		}
	}
	if held >= n.Max {
		return 0, false, nil
	}
	m.next++
	a := &application.Alert{ID: application.AlertID(m.next), Owner: n.Owner, DemandKey: n.DemandKey, Spec: n.Spec, CooldownMs: n.CooldownMs,
		Status: application.Active, State: domain.State{Phase: domain.Unknown}, CreatedAt: n.Now}
	m.alerts[a.ID] = a
	m.kicks = append(m.kicks, n.Kick(a.ID))
	return a.ID, true, nil
}

func (m *memStore) Get(_ context.Context, id application.AlertID) (*application.Alert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.alerts[id]; ok {
		c := *a
		return &c, nil
	}
	return nil, nil
}

func (m *memStore) list(keep func(*application.Alert) bool) []application.Alert {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []application.Alert
	for i := int64(1); i <= m.next; i++ {
		if a, ok := m.alerts[application.AlertID(i)]; ok && keep(a) {
			out = append(out, *a)
		}
	}
	return out
}

func (m *memStore) ByOwner(_ context.Context, o id.DiscordUser) ([]application.Alert, error) {
	return m.list(func(a *application.Alert) bool { return a.Owner == o && a.Status != application.Deleted }), nil
}
func (m *memStore) ActiveOnMarket(_ context.Context, mk market.Market) ([]application.Alert, error) {
	return m.list(func(a *application.Alert) bool { return a.Spec.Market == mk && a.Status == application.Active }), nil
}
func (m *memStore) AllActive(context.Context) ([]application.Alert, error) {
	return m.list(func(a *application.Alert) bool { return a.Status == application.Active }), nil
}
func (m *memStore) CountActive(_ context.Context, o id.DiscordUser) (uint32, error) {
	return uint32(len(m.list(func(a *application.Alert) bool { return a.Owner == o && a.Status == application.Active }))), nil
}
func (m *memStore) CountHeld(_ context.Context, o id.DiscordUser) (uint32, error) {
	return uint32(len(m.list(func(a *application.Alert) bool {
		return a.Owner == o && (a.Status == application.Active || a.Status == application.Paused)
	}))), nil
}

func (m *memStore) Change(_ context.Context, c application.Change) (application.ChangeResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.alerts[c.ID]
	if !ok || a.Owner != c.Owner || a.Status == application.Deleted {
		return application.ChangeResult{}, nil
	}
	res := application.ChangeResult{Found: true, Before: a.Status}
	if c.PauseEvent != 0 && (m.pauseAllowed == nil || !m.pauseAllowed(c.ID, c.PauseEvent)) {
		res.Superseded = true
		return res, nil
	}
	for _, f := range c.From {
		if f == a.Status {
			res.Applied = true
		}
	}
	if !res.Applied {
		return res, nil
	}
	a.Status = c.To
	a.Version++
	if c.To == application.Active {
		a.State.Phase = domain.Unknown
		m.kicks = append(m.kicks, c.Kick(a.Spec.Market, a.Version))
	}
	return res, nil
}

func (m *memStore) RecordUnusable(_ context.Context, id application.AlertID, _ clock.Millis) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unusable = append(m.unusable, id)
	return nil
}

func (m *memStore) WriteEvaluation(_ context.Context, w application.EvaluationWrite) (application.WriteResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
	a := m.alerts[w.ID]
	if m.conflicts > 0 {
		m.conflicts--
		a.Version++ // somebody else wrote
		return application.WriteResult{}, nil
	}
	if a == nil || a.Version != w.ExpectedVersion || a.Status != application.Active {
		return application.WriteResult{}, nil
	}
	a.State, a.Version = w.State, a.Version+1
	obs, now := w.ObservedAt, w.Now
	a.LastObservedAt, a.LastEvaluatedAt = &obs, &now
	if w.State.Completed {
		a.Status = application.Completed
	}
	res := application.WriteResult{Written: true}
	if w.Crossing != nil {
		key := fmt.Sprintf("alert:%d:v%d", w.ID, a.Version)
		if _, dup := m.crossings[key]; !dup {
			m.crossings[key] = *w.Crossing
			res.Recorded = true
		}
	}
	return res, nil
}

func (m *memStore) crossingList() []application.Crossing {
	var out []application.Crossing
	for _, c := range m.crossings {
		out = append(out, c)
	}
	return out
}

// ---- fakes of the other modules

type prices struct {
	mu       sync.Mutex
	obs      market.Observation
	baseline *market.Baseline
	reads    int
}

func fresh(p int64, at clock.Millis) market.Observation {
	return market.Observation{Price: pptr(p), ObservedAt: &at, Freshness: market.Freshness{Kind: market.Fresh}}
}

func (p *prices) Price(context.Context, market.Market, market.Scope, market.Side) (market.Observation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	return p.obs, nil
}
func (p *prices) Baseline(context.Context, market.Market, uint32) (*market.Baseline, error) {
	return p.baseline, nil
}

type policy struct {
	mu     sync.Mutex
	perms  map[id.DiscordUser]application.Permission
	blocks []application.BlockReason
	at     []clock.Millis
}

func (p *policy) Permission(_ context.Context, u id.DiscordUser) (application.Permission, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v, ok := p.perms[u]; ok {
		return v, nil
	}
	return application.Allowed, nil
}
func (p *policy) Block(_ context.Context, _ id.DiscordUser, r application.BlockReason, at clock.Millis) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocks, p.at = append(p.blocks, r), append(p.at, at)
	return nil
}

type demand struct {
	mu    sync.Mutex
	held  map[string]market.Market
	calls []string
	err   error
	// releaseErr fails Release.
	releaseErr error
}

func newDemand() *demand { return &demand{held: map[string]market.Market{}} }

func (d *demand) Hold(_ context.Context, h string, m market.Market) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, "hold "+h)
	if d.err != nil {
		return d.err
	}
	d.held[h] = m
	return nil
}
func (d *demand) Release(_ context.Context, h string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, "release "+h)
	if d.releaseErr != nil {
		return d.releaseErr
	}
	delete(d.held, h)
	return nil
}
func (d *demand) ReplaceHolds(_ context.Context, prefix string, hs []market.Hold) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for k := range d.held {
		if strings.HasPrefix(k, prefix) {
			delete(d.held, k)
		}
	}
	var skipped []string
	for _, h := range hs {
		if h.Market.Region == 1 {
			skipped = append(skipped, h.Holder)
			continue
		}
		d.held[h.Holder] = h.Market
	}
	return skipped, nil
}

type catalog struct{}

func (catalog) ItemName(_ context.Context, t id.Type) (string, bool, error) {
	if t == 34 {
		return "Tritanium", true, nil
	}
	return "", false, nil
}
func (catalog) RegionName(_ context.Context, r id.Region) (string, bool, error) {
	if r == 10000002 {
		return "The Forge", true, nil
	}
	return "", false, nil
}
func (catalog) Station(_ context.Context, s uint64) (string, id.Region, bool, error) {
	if s == 60003760 {
		return "Jita IV - Moon 4", 10000002, true, nil
	}
	if s == 60008494 {
		return "Amarr VIII", 10000043, true, nil
	}
	return "", 0, false, nil
}

// ---- rig

type rig struct {
	t      *testing.T
	store  *memStore
	prices *prices
	policy *policy
	demand *demand
	sync   *application.DemandSync
	clk    *clock.Manual
	eval   *application.Evaluator
	svc    *application.Service
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, store: newMem(), prices: &prices{}, policy: &policy{perms: map[id.DiscordUser]application.Permission{}}, demand: newDemand(), clk: clock.NewManual(t0)}
	r.sync = application.NewDemandSync(r.store, r.demand)
	r.eval = application.NewEvaluator(r.store, r.prices, r.policy, r.sync, r.clk, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.svc = application.NewService(application.ServiceDeps{Store: r.store, Demand: r.demand, Sync: r.sync, Catalog: catalog{}, Clock: r.clk, IDs: &seq{}},
		application.Settings{Cooldown: time.Hour, MaxPerUser: 3, PeriodsDays: []uint32{7, 30}})
	return r
}

func absolute(h int64, d domain.Direction) domain.Threshold {
	th, err := domain.AbsoluteThreshold(price(h), d)
	if err != nil {
		panic(err)
	}
	return th
}

func spec(h int64, repeat bool) application.Spec {
	return application.Spec{Market: forge, Scope: market.Region(), Side: market.Sell, Threshold: absolute(h, domain.Above), Repeat: repeat}
}

func (r *rig) create(owner id.DiscordUser, s application.Spec) application.AlertID {
	r.t.Helper()
	id, err := r.svc.Create(context.Background(), owner, s)
	if err != nil {
		r.t.Fatalf("create: %v", err)
	}
	return id
}

func (r *rig) evaluate() application.Report {
	r.t.Helper()
	rep, err := r.eval.EvaluateMarket(context.Background(), forge, "corr")
	if err != nil {
		r.t.Fatalf("evaluate: %v", err)
	}
	return rep
}

func (r *rig) alert(id application.AlertID) application.Alert {
	r.t.Helper()
	a, _ := r.store.Get(context.Background(), id)
	if a == nil {
		r.t.Fatalf("alert %d missing", id)
	}
	return *a
}

// ---- evaluation

func TestACrossingIsRecordedOnceWithTheNumbersThatCausedIt(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	r.prices.obs = fresh(1500, t0-1000)
	rep := r.evaluate()
	if rep.Triggered != 1 || rep.Evaluated != 1 {
		t.Fatalf("report = %+v", rep)
	}
	cs := r.store.crossingList()
	if len(cs) != 1 || !cs[0].Triggered || cs[0].Price.Hundredths() != 1500 || cs[0].Delivery != application.DeliveryPending ||
		cs[0].Owner != alice || cs[0].Alert != a || cs[0].ObservedAt != t0-1000 || cs[0].CreatedAt != t0 {
		t.Fatalf("crossings = %+v", cs)
	}
	got := r.alert(a)
	if got.State.Phase != domain.Met || got.Version != 1 || got.LastObservedAt == nil || *got.LastObservedAt != t0-1000 {
		t.Fatalf("alert = %+v", got)
	}
	// The same market evaluated again changes nothing and records nothing.
	rep = r.evaluate()
	if rep.Triggered != 0 || len(r.store.crossingList()) != 1 {
		t.Fatalf("second evaluation: %+v, %d crossings", rep, len(r.store.crossingList()))
	}
}

func TestTwoUsersOnOneMarketGetDistinctDecisions(t *testing.T) {
	r := newRig(t)
	r.policy.perms[bob] = application.NoConsent
	a := r.create(alice, spec(1000, true))
	b := r.create(bob, spec(1000, true))
	r.prices.obs = fresh(1500, t0)
	r.evaluate()
	got := map[id.DiscordUser]application.Disposition{}
	for _, c := range r.store.crossingList() {
		got[c.Owner] = c.Delivery
	}
	if got[alice] != application.DeliveryPending || got[bob] != application.DeliverySuppressedConsent || len(got) != 2 {
		t.Fatalf("deliveries = %v (alerts %d %d)", got, a, b)
	}
}

func TestABlockedOwnerGetsASuppressedCrossing(t *testing.T) {
	r := newRig(t)
	r.policy.perms[alice] = application.Blocked
	r.create(alice, spec(1000, true))
	r.prices.obs = fresh(1500, t0)
	r.evaluate()
	if cs := r.store.crossingList(); len(cs) != 1 || cs[0].Delivery != application.DeliverySuppressedBlocked {
		t.Fatalf("crossings = %+v", cs)
	}
}

func TestACooldownCrossingIsRecordedButNeverNotified(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	r.prices.obs = fresh(1500, t0)
	r.evaluate()
	r.prices.obs = fresh(500, t0+1000) // clears the condition
	r.evaluate()
	r.clk.Advance(time.Minute)
	r.prices.obs = fresh(1600, t0+2000) // met again inside the one hour cooldown
	rep := r.evaluate()
	if rep.Suppressed != 1 || rep.Triggered != 0 {
		t.Fatalf("report = %+v (alert %+v)", rep, r.alert(a))
	}
	var pending, cooldown int
	for _, c := range r.store.crossingList() {
		switch c.Delivery {
		case application.DeliveryPending:
			pending++
		case application.DeliverySuppressedCooldown:
			cooldown++
			if c.Triggered {
				t.Fatal("a cooldown crossing is marked triggered")
			}
		}
	}
	if pending != 1 || cooldown != 1 {
		t.Fatalf("pending %d cooldown %d", pending, cooldown)
	}
}

func TestStaleMissingAndOlderDataNeverTriggerAndWriteNothing(t *testing.T) {
	for name, obs := range map[string]market.Observation{
		"stale":       {Price: pptr(2000), ObservedAt: func() *clock.Millis { v := t0; return &v }(), Freshness: market.Freshness{Kind: market.Stale, Age: time.Hour}},
		"unavailable": {Freshness: market.Freshness{Kind: market.Unavailable}},
	} {
		r := newRig(t)
		a := r.create(alice, spec(1000, true))
		r.prices.obs = obs
		rep := r.evaluate()
		if rep.Skipped != 1 || rep.Evaluated != 0 || r.store.writes != 0 || r.alert(a).Version != 0 || len(r.store.crossingList()) != 0 {
			t.Fatalf("%s: report %+v writes %d", name, rep, r.store.writes)
		}
	}
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	r.prices.obs = fresh(500, t0)
	r.evaluate()
	r.prices.obs = fresh(5000, t0-1) // older than what the alert has seen
	rep := r.evaluate()
	if rep.Skipped != 1 || len(r.store.crossingList()) != 0 || r.alert(a).State.Phase != domain.Armed {
		t.Fatalf("older observation: %+v %+v", rep, r.alert(a))
	}
}

func TestAFreshSnapshotWithoutAPriceIsRecordedAsHandled(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	at := t0
	r.prices.obs = market.Observation{ObservedAt: &at, Freshness: market.Freshness{Kind: market.Fresh}}
	rep := r.evaluate()
	if rep.Skipped != 1 || len(r.store.unusable) != 1 || r.store.unusable[0] != a || r.store.writes != 0 {
		t.Fatalf("report %+v unusable %v writes %d", rep, r.store.unusable, r.store.writes)
	}
}

func TestAVersionConflictReReadsTheAlertAndTheMarketAndTriesAgain(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	r.prices.obs = fresh(1500, t0)
	r.store.conflicts = 1
	rep := r.evaluate()
	if rep.Triggered != 1 || r.store.writes != 2 || r.alert(a).Version != 2 || r.prices.reads != 2 {
		t.Fatalf("report %+v writes %d version %d reads %d", rep, r.store.writes, r.alert(a).Version, r.prices.reads)
	}
	if len(r.store.crossingList()) != 1 {
		t.Fatalf("crossings = %d, want exactly one", len(r.store.crossingList()))
	}
}

func TestAnAlertPausedDuringTheEvaluationIsLeftAlone(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	r.prices.obs = fresh(1500, t0)
	r.store.conflicts = 1
	r.store.alerts[a].Status = application.Paused
	// The listed alert was active; the conflict write finds it paused.
	rep, err := r.eval.EvaluateMarket(context.Background(), forge, "c")
	if err != nil || len(r.store.crossingList()) != 0 {
		t.Fatalf("report %+v err %v crossings %d", rep, err, len(r.store.crossingList()))
	}
}

func TestConflictsThatNeverEndFailTheJobSoItIsRetried(t *testing.T) {
	r := newRig(t)
	r.create(alice, spec(1000, true))
	r.prices.obs = fresh(1500, t0)
	r.store.conflicts = 100
	_, err := r.eval.EvaluateMarket(context.Background(), forge, "c")
	if !errors.Is(err, application.ErrContended) || fault.CategoryOf(err) != fault.TransientInfra || r.store.writes != 5 {
		t.Fatalf("err %v category %v writes %d", err, fault.CategoryOf(err), r.store.writes)
	}
}

func TestAOneTimeAlertCompletesAndReleasesItsMarket(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, false))
	if len(r.demand.held) != 1 {
		t.Fatalf("held = %v", r.demand.held)
	}
	r.prices.obs = fresh(1500, t0)
	r.evaluate()
	if got := r.alert(a); got.Status != application.Completed || !got.State.Completed {
		t.Fatalf("alert = %+v", got)
	}
	if len(r.demand.held) != 0 {
		t.Fatalf("a completed alert still holds %v", r.demand.held)
	}
	r.evaluate()
	if len(r.store.crossingList()) != 1 {
		t.Fatalf("crossings = %d", len(r.store.crossingList()))
	}
}

func TestAPercentageAlertNeedsABaselineAndRecordsTheDeviation(t *testing.T) {
	r := newRig(t)
	th, err := domain.PercentageThreshold(domain.PercentFromHundredths(1000), domain.Above, 30) // 10 %
	if err != nil {
		t.Fatal(err)
	}
	a := r.create(alice, application.Spec{Market: forge, Scope: market.Region(), Side: market.Sell, Threshold: th, Repeat: true})
	r.prices.obs = fresh(1200, t0)
	if rep := r.evaluate(); rep.Skipped != 1 || len(r.store.crossingList()) != 0 {
		t.Fatalf("without a baseline: %+v", rep)
	}
	r.prices.baseline = &market.Baseline{Average: price(1000), WindowDays: 30, DaysUsed: 30, ComputedAt: t0}
	r.evaluate()
	cs := r.store.crossingList()
	if len(cs) != 1 || cs[0].Baseline == nil || cs[0].Baseline.Hundredths() != 1000 || cs[0].Deviation != "20" {
		t.Fatalf("crossings = %+v (alert %+v)", cs, r.alert(a))
	}
}

// ---- service

func TestCreatingAnAlertHoldsItsMarketAndQueuesAFirstEvaluation(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	got := r.alert(a)
	if got.Status != application.Active || got.Owner != alice || got.CooldownMs != 3_600_000 {
		t.Fatalf("alert = %+v", got)
	}
	if h, ok := r.demand.held[got.Holder()]; !ok || h != forge || !strings.HasPrefix(got.Holder(), "market-alerts:") {
		t.Fatalf("held = %v", r.demand.held)
	}
	k := r.store.kicks[0]
	if k.JobType != "EvaluateMarketAlerts" || k.IdempotencyKey != fmt.Sprintf("alert-created:%d", a) || string(k.Payload) != `{"region_id":10000002,"type_id":34}` {
		t.Fatalf("kick = %+v %s", k, k.Payload)
	}
}

func TestCreateRefusesBadInputBeforeAnythingIsWritten(t *testing.T) {
	r := newRig(t)
	pct, _ := domain.PercentageThreshold(domain.PercentFromHundredths(500), domain.Above, 14)
	for name, s := range map[string]application.Spec{
		"unsupported period": {Market: forge, Scope: market.Region(), Side: market.Sell, Threshold: pct},
		"unknown item":       {Market: market.Market{Region: forge.Region, Type: 99}, Scope: market.Region(), Side: market.Sell, Threshold: absolute(1, domain.Above)},
		"unknown region":     {Market: market.Market{Region: 5, Type: forge.Type}, Scope: market.Region(), Side: market.Sell, Threshold: absolute(1, domain.Above)},
		"unknown station":    {Market: forge, Scope: market.Location(1), Side: market.Sell, Threshold: absolute(1, domain.Above)},
		"station elsewhere":  {Market: forge, Scope: market.Location(60008494), Side: market.Sell, Threshold: absolute(1, domain.Above)},
	} {
		if _, err := r.svc.Create(context.Background(), alice, s); fault.CategoryOf(err) != fault.Validation {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if len(r.store.alerts) != 0 || len(r.demand.calls) != 0 {
		t.Fatalf("a refused create wrote: %d alerts, demand calls %v", len(r.store.alerts), r.demand.calls)
	}
	// A player structure is not in the static data and is accepted.
	if _, err := r.svc.Create(context.Background(), alice, application.Spec{Market: forge, Scope: market.Location(1_000_000_000_001), Side: market.Sell, Threshold: absolute(1, domain.Above)}); err != nil {
		t.Fatalf("structure: %v", err)
	}
}

func TestTheLimitIsPerOwnerAndAFailedCreateReleasesItsHold(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 3; i++ {
		r.create(alice, spec(1000+int64(i), true))
	}
	_, err := r.svc.Create(context.Background(), alice, spec(5000, true))
	var le *application.LimitError
	if !errors.As(err, &le) || le.Max != 3 {
		t.Fatalf("err = %v", err)
	}
	if len(r.demand.held) != 3 {
		t.Fatalf("held = %v, want the three alerts' holds only", r.demand.held)
	}
	r.create(bob, spec(1, true)) // another owner is unaffected
	// The store refuses at the limit even though the pre-check passed (a concurrent create).
	r2 := newRig(t)
	r2.store.limit = true
	if _, err := r2.svc.Create(context.Background(), alice, spec(1000, true)); !errors.As(err, &le) || len(r2.demand.held) != 0 {
		t.Fatalf("err %v held %v", err, r2.demand.held)
	}
}

func TestAHoldThatFailsCreatesNoAlert(t *testing.T) {
	r := newRig(t)
	r.demand.err = fault.New(fault.TransientInfra, "demand down")
	if _, err := r.svc.Create(context.Background(), alice, spec(1000, true)); err == nil || len(r.store.alerts) != 0 {
		t.Fatalf("err %v alerts %d", err, len(r.store.alerts))
	}
}

func TestPauseResumeAndDeleteMoveTheHoldAndAreScopedToTheOwner(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	ctx := context.Background()
	if err := r.svc.Pause(ctx, bob, a); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("another user's alert: %v", err)
	}
	if err := r.svc.Pause(ctx, alice, a); err != nil || len(r.demand.held) != 0 || r.alert(a).Status != application.Paused {
		t.Fatalf("pause: %v held %v", err, r.demand.held)
	}
	var se *application.StateError
	if err := r.svc.Pause(ctx, alice, a); !errors.As(err, &se) || se.Status != application.Paused {
		t.Fatalf("pausing twice: %v", err)
	}
	if err := r.svc.Resume(ctx, alice, a); err != nil || len(r.demand.held) != 1 || r.alert(a).State.Phase != domain.Unknown {
		t.Fatalf("resume: %v held %v", err, r.demand.held)
	}
	if k := r.store.kicks[len(r.store.kicks)-1]; k.IdempotencyKey != fmt.Sprintf("alert-resumed:%d:%d", a, r.alert(a).Version) {
		t.Fatalf("resume kick = %+v", k)
	}
	if err := r.svc.Resume(ctx, alice, a); err != nil || len(r.demand.held) != 1 {
		t.Fatalf("resuming an active alert must only repair the hold: %v", err)
	}
	if err := r.svc.Delete(ctx, alice, a); err != nil || len(r.demand.held) != 0 {
		t.Fatalf("delete: %v held %v", err, r.demand.held)
	}
	if err := r.svc.Resume(ctx, alice, a); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("a deleted alert behaves as missing: %v", err)
	}
	if list, _ := r.svc.List(ctx, alice); len(list) != 0 {
		t.Fatalf("list = %+v", list)
	}
}

func TestReconcileMakesTheHoldsExactlyTheActiveAlertsAndReportsSkippedOnes(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(1000, true))
	bad := r.create(alice, spec(2000, true))
	r.store.alerts[bad].Spec.Market.Region = 1 // the region left the catalog after the alert was created
	r.demand.held["market-alerts:orphan"] = forge
	skipped, err := r.sync.Reconcile(context.Background())
	if err != nil || len(skipped) != 1 || skipped[0] != bad {
		t.Fatalf("skipped %v err %v", skipped, err)
	}
	if _, ok := r.demand.held["market-alerts:orphan"]; ok {
		t.Fatal("an orphan hold survived")
	}
	if _, ok := r.demand.held[r.alert(a).Holder()]; !ok {
		t.Fatalf("held = %v", r.demand.held)
	}
}
