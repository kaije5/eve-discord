package application_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

const t0 = clock.Millis(1_800_000_000_000) // 2027-01-15T08:00:00Z, well inside its UTC day

var forge = market.Market{Region: 10000002, Type: 34}

func price(h int64) money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return p
}

type ids struct{ n int }

func (i *ids) New() string { i.n++; return fmt.Sprintf("00000000-0000-4000-8000-%012d", i.n) }

// ---- fakes of the stores

type fakeStore struct {
	m        market.Market
	demand   int64
	found    bool
	head     *application.SnapshotHead
	touched  []clock.Millis
	stored   []application.NewSnapshot
	rows     [][]domain.LocationBest
	events   []*application.Event
	accept   bool
	histETag string
	histExp  clock.Millis
	updates  []application.HistoryUpdate
	baseline [][]market.Baseline
	histEv   []*application.Event
	err      error
}

func newStore() *fakeStore { return &fakeStore{m: forge, demand: 1, found: true, accept: true} }

func (f *fakeStore) Subscription(context.Context, application.SubscriptionID) (market.Market, int64, bool, error) {
	return f.m, f.demand, f.found, f.err
}
func (f *fakeStore) SnapshotHead(context.Context, application.SubscriptionID) (*application.SnapshotHead, error) {
	return f.head, f.err
}
func (f *fakeStore) TouchSnapshot(_ context.Context, _ application.SubscriptionID, fetched, _ clock.Millis) error {
	f.touched = append(f.touched, fetched)
	return nil
}
func (f *fakeStore) StoreSnapshot(_ context.Context, _ application.SubscriptionID, s application.NewSnapshot, r []domain.LocationBest, ev *application.Event) (bool, error) {
	if !f.accept {
		return false, nil
	}
	f.stored, f.rows, f.events = append(f.stored, s), append(f.rows, r), append(f.events, ev)
	return true, nil
}
func (f *fakeStore) HistoryHead(context.Context, application.SubscriptionID) (string, clock.Millis, error) {
	return f.histETag, f.histExp, f.err
}
func (f *fakeStore) RecordHistory(_ context.Context, _ application.SubscriptionID, u application.HistoryUpdate) error {
	b, ev := u.Recompute(u.Days)
	f.updates, f.baseline, f.histEv = append(f.updates, u), append(f.baseline, b), append(f.histEv, ev)
	return nil
}

type fakeOrders struct {
	res   application.OrdersResult
	err   error
	calls int
	etags []string
}

func (f *fakeOrders) Orders(_ context.Context, _ market.Market, ifNoneMatch []string) (application.OrdersResult, error) {
	f.calls++
	f.etags = ifNoneMatch
	return f.res, f.err
}

type fakeHistory struct {
	res   application.HistoryResult
	calls int
	etag  string
}

func (f *fakeHistory) History(_ context.Context, _ market.Market, ifNoneMatch string) (application.HistoryResult, error) {
	f.calls++
	f.etag = ifNoneMatch
	return f.res, nil
}

func job() application.FetchJob {
	return application.FetchJob{SubscriptionID: 7, Region: uint32(forge.Region), Type: uint32(forge.Type)}
}

func orders(clk clock.Clock, store *fakeStore, src *fakeOrders, publish bool) *application.OrdersCollector {
	return application.NewOrdersCollector(store, src, clk, &ids{}, publish, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func book() []domain.Order {
	return []domain.Order{
		{LocationID: 60003760, Price: price(1000), VolumeRemain: 10, MinVolume: 1},
		{LocationID: 60003760, Price: price(900), VolumeRemain: 5, MinVolume: 1, IsBuy: true},
	}
}

// ---- orders

func TestACollectionWithoutDemandOrForAnotherMarketSendsNoRequest(t *testing.T) {
	for name, mutate := range map[string]func(*fakeStore){
		"no subscription": func(s *fakeStore) { s.found = false },
		"no demand":       func(s *fakeStore) { s.demand = 0 },
		"other market":    func(s *fakeStore) { s.m = market.Market{Region: 1, Type: 1} },
	} {
		store, src := newStore(), &fakeOrders{}
		mutate(store)
		out, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "c")
		if err != nil || out != application.Skipped || src.calls != 0 {
			t.Fatalf("%s: outcome %v err %v calls %d", name, out, err, src.calls)
		}
	}
}

func TestACollectionBeforeTheCacheWindowEndsSendsNoRequest(t *testing.T) {
	store, src := newStore(), &fakeOrders{}
	store.head = &application.SnapshotHead{ObservedAt: t0, Expires: t0 + 60_000}
	clk := clock.NewManual(t0 + 59_999)
	out, _ := orders(clk, store, src, true).Collect(context.Background(), job(), "c")
	if out != application.Skipped || src.calls != 0 {
		t.Fatalf("outcome %v calls %d, want skipped before the window ends", out, src.calls)
	}
	clk.Set(t0 + 60_000)
	src.res = application.OrdersResult{Orders: book(), ObservedAt: t0 + 61_000}
	out, err := orders(clk, store, src, true).Collect(context.Background(), job(), "c")
	if err != nil || out != application.Stored || src.calls != 1 {
		t.Fatalf("outcome %v err %v calls %d, want a fetch once the window ended", out, err, src.calls)
	}
}

func TestACollectionSendsTheStoredETagAndATouchOnNotModified(t *testing.T) {
	store, src := newStore(), &fakeOrders{res: application.OrdersResult{NotModified: true, Expires: t0 + 99}}
	store.head = &application.SnapshotHead{ObservedAt: t0 - 5000, ETag: "tag-1", PageETags: []string{"tag-1", "tag-2"}}
	out, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "c")
	if err != nil || out != application.NotModified {
		t.Fatalf("outcome %v err %v", out, err)
	}
	if fmt.Sprint(src.etags) != "[tag-1 tag-2]" || len(store.touched) != 1 || store.touched[0] != t0 || len(store.stored) != 0 {
		t.Fatalf("etags %q touched %v stored %d", src.etags, store.touched, len(store.stored))
	}
}

func TestAStoredSnapshotCarriesTheBestPricesAndOneEventKeyedByTheObservation(t *testing.T) {
	store := newStore()
	src := &fakeOrders{res: application.OrdersResult{Orders: book(), ObservedAt: t0 - 1000, ETag: "e", Expires: t0 + 300_000}}
	out, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "corr-1")
	if err != nil || out != application.Stored {
		t.Fatalf("outcome %v err %v", out, err)
	}
	if got := store.stored[0]; got.OrderCount != 2 || got.ObservedAt != t0-1000 || got.FetchedAt != t0 || got.ETag != "e" {
		t.Fatalf("snapshot = %+v", got)
	}
	row := store.rows[0][0]
	if row.BestSell.Hundredths() != 1000 || row.BestBuy.Hundredths() != 900 {
		t.Fatalf("row = %+v", row)
	}
	ev := store.events[0]
	if ev == nil || ev.Type != "MarketSnapshotUpdated" || ev.Queue != "AlertsEvaluate" ||
		ev.Envelope.IdempotencyKey != fmt.Sprintf("snapshot:7:%d", t0-1000) || ev.Envelope.CorrelationID != "corr-1" {
		t.Fatalf("event = %+v", ev)
	}
	var p market.SnapshotUpdated
	if err := json.Unmarshal(ev.Envelope.Payload, &p); err != nil || p.Region != 10000002 || p.Type != 34 || p.ObservedAt != int64(t0-1000) {
		t.Fatalf("payload = %s %v", ev.Envelope.Payload, err)
	}
	if len(ev.Envelope.JobID) != 36 || ev.Envelope.SchemaVersion != 1 || ev.Envelope.JobType != "MarketSnapshotUpdated" {
		t.Fatalf("envelope = %+v", ev.Envelope)
	}
}

func TestNoEventIsWrittenWhileNothingConsumesThem(t *testing.T) {
	store := newStore()
	src := &fakeOrders{res: application.OrdersResult{Orders: book(), ObservedAt: t0}}
	if _, err := orders(clock.NewManual(t0), store, src, false).Collect(context.Background(), job(), "c"); err != nil {
		t.Fatal(err)
	}
	if store.events[0] != nil {
		t.Fatalf("event = %+v, want none", store.events[0])
	}
}

func TestAnOlderObservationIsReportedAndStoresNothingNew(t *testing.T) {
	store := newStore()
	store.accept = false
	src := &fakeOrders{res: application.OrdersResult{Orders: book(), ObservedAt: t0 - 9}}
	out, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "c")
	if err != nil || out != application.Older {
		t.Fatalf("outcome %v err %v", out, err)
	}
}

func TestASourceFailureLeavesTheStoredSnapshotAlone(t *testing.T) {
	store := newStore()
	boom := fault.New(fault.TransientInfra, "ESI is down")
	src := &fakeOrders{err: boom}
	_, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "c")
	if !errors.Is(err, boom) || len(store.stored) != 0 || len(store.touched) != 0 {
		t.Fatalf("err %v stored %d touched %d", err, len(store.stored), len(store.touched))
	}
}

func TestAnEmptyMarketIsStoredAsACompleteSnapshotWithNoPrices(t *testing.T) {
	store := newStore()
	src := &fakeOrders{res: application.OrdersResult{ObservedAt: t0}}
	out, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "c")
	if err != nil || out != application.Stored || store.stored[0].OrderCount != 0 || len(store.rows[0]) != 0 {
		t.Fatalf("outcome %v err %v stored %+v rows %v", out, err, store.stored, store.rows)
	}
}

// ---- history

func histories(clk clock.Clock, store *fakeStore, src *fakeHistory, publish bool) *application.HistoryCollector {
	return application.NewHistoryCollector(store, src, clk, &ids{}, []uint32{7, 30}, publish)
}

func days(today domain.UnixDay, n int, avg int64) []domain.HistoryDay {
	var out []domain.HistoryDay
	for i := 1; i <= n; i++ {
		out = append(out, domain.HistoryDay{Day: today - domain.UnixDay(i), Average: price(avg), Volume: 100, OrderCount: 3})
	}
	return out
}

func TestHistoryRecomputesABaselineForEachPeriodFromCompleteDaysOnly(t *testing.T) {
	store := newStore()
	today := domain.DayContaining(t0)
	// Today's partial day is in the feed but is not part of any window.
	feed := append(days(today, 30, 1000), domain.HistoryDay{Day: today, Average: price(999_999), Volume: 1, OrderCount: 1})
	src := &fakeHistory{res: application.HistoryResult{Days: feed, ETag: "h", Expires: t0 + 3_600_000}}
	out, err := histories(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "corr")
	if err != nil || out != application.Stored {
		t.Fatalf("outcome %v err %v", out, err)
	}
	got := store.baseline[0]
	if len(got) != 2 || got[0].WindowDays != 7 || got[1].WindowDays != 30 || got[0].Average.Hundredths() != 1000 || got[1].DaysUsed != 30 {
		t.Fatalf("baselines = %+v", got)
	}
	u := store.updates[0]
	if u.ScheduleKey != "market-history:10000002:34" || u.LoadFrom != today-30 || u.ETag != "h" {
		t.Fatalf("update = %+v", u)
	}
}

func TestHistoryEventKeyRepeatsWithinAUTCDayAndChangesTheNextDay(t *testing.T) {
	store := newStore()
	today := domain.DayContaining(t0)
	src := &fakeHistory{res: application.HistoryResult{Days: days(today, 30, 1000)}}
	clk := clock.NewManual(t0)
	c := histories(clk, store, src, true)
	for i := 0; i < 2; i++ {
		if _, err := c.Collect(context.Background(), job(), "c"); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Hour)
	}
	clk.Advance(24 * time.Hour)
	if _, err := c.Collect(context.Background(), job(), "c"); err != nil {
		t.Fatal(err)
	}
	k := func(i int) string { return store.histEv[i].Envelope.IdempotencyKey }
	if k(0) != k(1) || k(1) == k(2) || k(0) != fmt.Sprintf("baseline:7:%d", today) {
		t.Fatalf("keys: %q %q %q", k(0), k(1), k(2))
	}
}

func TestHistoryWithoutEnoughDaysPublishesNoBaselineAndNoEvent(t *testing.T) {
	store := newStore()
	src := &fakeHistory{res: application.HistoryResult{}}
	if _, err := histories(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "c"); err != nil {
		t.Fatal(err)
	}
	if len(store.baseline[0]) != 0 || store.histEv[0] != nil {
		t.Fatalf("baselines %v event %v", store.baseline[0], store.histEv[0])
	}
}

func TestHistorySkipsBeforeItsCacheWindowAndSendsTheStoredETagAfter(t *testing.T) {
	store := newStore()
	store.histETag, store.histExp = "old", t0+1000
	src := &fakeHistory{res: application.HistoryResult{NotModified: true}}
	clk := clock.NewManual(t0)
	c := histories(clk, store, src, true)
	if out, _ := c.Collect(context.Background(), job(), "c"); out != application.Skipped || src.calls != 0 {
		t.Fatalf("outcome %v calls %d", out, src.calls)
	}
	clk.Set(t0 + 1000)
	out, err := c.Collect(context.Background(), job(), "c")
	if err != nil || out != application.NotModified || src.etag != "old" {
		t.Fatalf("outcome %v err %v etag %q", out, err, src.etag)
	}
}

// ---- reader

type fakeRead struct {
	snap     *application.StoredSnapshot
	days     []domain.HistoryDay
	revision clock.Millis
	first    domain.UnixDay
	// many answers HistoryMany; manyCalls counts the round trips.
	many      map[market.Market]application.StoredHistory
	manyCalls int
	manyFirst domain.UnixDay
	manyAsked []market.Market
}

func (f *fakeRead) HistoryMany(_ context.Context, ms []market.Market, first domain.UnixDay, _ uint32) (map[market.Market]application.StoredHistory, error) {
	f.manyCalls++
	f.manyFirst, f.manyAsked = first, ms
	return f.many, nil
}

func (f *fakeRead) Snapshot(context.Context, market.Market) (*application.StoredSnapshot, error) {
	return f.snap, nil
}
func (f *fakeRead) History(_ context.Context, _ market.Market, first domain.UnixDay, _ uint32) ([]domain.HistoryDay, clock.Millis, error) {
	f.first = first
	return f.days, f.revision, nil
}

func TestThePriceIsUnavailableWithoutASnapshotAndFreshThenStaleWithOne(t *testing.T) {
	p := price(1000)
	read := &fakeRead{}
	clk := clock.NewManual(t0)
	r := application.NewReader(read, clk, 30*time.Minute)
	obs, err := r.Price(context.Background(), forge, market.Region(), market.Sell)
	if err != nil || obs.Price != nil || obs.Freshness.Kind != market.Unavailable {
		t.Fatalf("obs = %+v %v", obs, err)
	}
	read.snap = &application.StoredSnapshot{ObservedAt: t0, FetchedAt: t0, Locations: []domain.LocationBest{{LocationID: 60003760, BestSell: &p, SellVolume: 1}}}
	obs, _ = r.Price(context.Background(), forge, market.Region(), market.Sell)
	if obs.Price == nil || obs.Price.Hundredths() != 1000 || obs.Freshness.Kind != market.Fresh || obs.ObservedAt == nil || *obs.ObservedAt != t0 {
		t.Fatalf("fresh obs = %+v", obs)
	}
	clk.Advance(31 * time.Minute)
	obs, _ = r.Price(context.Background(), forge, market.Region(), market.Sell)
	if obs.Freshness.Kind != market.Stale {
		t.Fatalf("freshness = %v, want stale", obs.Freshness.Kind)
	}
	obs, _ = r.Price(context.Background(), forge, market.Region(), market.Buy)
	if obs.Price != nil {
		t.Fatalf("a side with no order has price %v", obs.Price)
	}
}

func TestTheBaselineIsRecomputedForTheCurrentDayAndCarriesTheStoredRevision(t *testing.T) {
	today := domain.DayContaining(t0)
	read := &fakeRead{days: days(today, 30, 1000), revision: t0 - 5}
	r := application.NewReader(read, clock.NewManual(t0), time.Hour)
	b, err := r.Baseline(context.Background(), forge, 30)
	if err != nil || b == nil || b.Average.Hundredths() != 1000 || b.DaysUsed != 30 || b.ComputedAt != t0-5 {
		t.Fatalf("baseline = %+v %v", b, err)
	}
	if read.first != today-30 {
		t.Fatalf("read from day %d, want %d", read.first, today-30)
	}
	read.days = nil
	if b, err := r.Baseline(context.Background(), forge, 30); b != nil || err != nil {
		t.Fatalf("baseline without days = %+v %v, want none (never zero)", b, err)
	}
}

func TestBaselinesAnswerEachMarketAsBaselineDoesInOneStoreRead(t *testing.T) {
	today := domain.DayContaining(t0)
	tritanium, pyerite, isogen := market.Market{Region: 10000002, Type: 34}, market.Market{Region: 10000002, Type: 35}, market.Market{Region: 10000043, Type: 34}
	read := &fakeRead{many: map[market.Market]application.StoredHistory{
		tritanium: {Days: days(today, 30, 1000), Revision: t0 - 5},
		pyerite:   {Days: nil, Revision: 0}, // a subscription with no days
		// isogen has no subscription: absent
	}}
	r := application.NewReader(read, clock.NewManual(t0), time.Hour)
	got, err := r.Baselines(context.Background(), []market.Market{tritanium, pyerite, isogen, tritanium}, 30)
	if err != nil {
		t.Fatal(err)
	}
	if read.manyCalls != 1 || len(read.manyAsked) != 3 || read.manyFirst != today-30 {
		t.Fatalf("reads = %d of %v from day %d: want one read of three distinct markets from %d", read.manyCalls, read.manyAsked, read.manyFirst, today-30)
	}
	b, has := got[tritanium]
	if !has || b.Average.Hundredths() != 1000 || b.DaysUsed != 30 || b.ComputedAt != t0-5 {
		t.Fatalf("baseline = %+v", b)
	}
	single := &fakeRead{days: days(today, 30, 1000), revision: t0 - 5}
	want, _ := application.NewReader(single, clock.NewManual(t0), time.Hour).Baseline(context.Background(), tritanium, 30)
	if want == nil || b != *want {
		t.Fatalf("batch %+v, single %+v", b, want)
	}
	if _, has := got[pyerite]; has {
		t.Fatalf("a market with no days has a baseline %+v: want none, never zero", got[pyerite])
	}
	if _, has := got[isogen]; has {
		t.Fatalf("a market with no history has a baseline %+v", got[isogen])
	}
}

func TestBaselinesOfNothingReadNothing(t *testing.T) {
	read := &fakeRead{}
	got, err := application.NewReader(read, clock.NewManual(t0), time.Hour).Baselines(context.Background(), nil, 30)
	if err != nil || len(got) != 0 || read.manyCalls != 0 {
		t.Fatalf("Baselines(nil) = %+v %v, %d reads", got, err, read.manyCalls)
	}
}

// ---- demand

type fakeSubs struct{ holds map[string]market.Market }

func (f *fakeSubs) Hold(_ context.Context, h string, m market.Market, _ clock.Millis) (application.SubscriptionID, error) {
	f.holds[h] = m
	return 1, nil
}
func (f *fakeSubs) Release(_ context.Context, h string, _ clock.Millis) error {
	delete(f.holds, h)
	return nil
}
func (f *fakeSubs) ReplaceHolds(_ context.Context, _ string, hs []market.Hold, _ clock.Millis) ([]string, error) {
	for _, h := range hs {
		f.holds[h.Holder] = h.Market
	}
	return nil, nil
}
func (f *fakeSubs) Reconcile(context.Context, clock.Millis) (application.ReconcileReport, error) {
	return application.ReconcileReport{Created: 3}, nil
}

func TestDemandRefusesBadKeysAndHoldsOutsideTheReplacedPrefix(t *testing.T) {
	subs := &fakeSubs{holds: map[string]market.Market{}}
	d := application.NewDemand(subs, clock.NewManual(t0))
	long := string(make([]byte, 201))
	for name, err := range map[string]error{
		"empty hold":     d.Hold(context.Background(), "", forge),
		"long hold":      d.Hold(context.Background(), long, forge),
		"empty release":  d.Release(context.Background(), ""),
		"empty prefix":   second(d.ReplaceHolds(context.Background(), "", nil)),
		"foreign holder": second(d.ReplaceHolds(context.Background(), "alert:", []market.Hold{{Holder: "other:1", Market: forge}})),
	} {
		if fault.CategoryOf(err) != fault.Validation {
			t.Fatalf("%s: err = %v, want validation", name, err)
		}
	}
	if len(subs.holds) != 0 {
		t.Fatalf("a refused call reached the store: %v", subs.holds)
	}
	if err := d.Hold(context.Background(), "alert:1", forge); err != nil || subs.holds["alert:1"] != forge {
		t.Fatalf("hold: %v %v", err, subs.holds)
	}
	if _, err := d.ReplaceHolds(context.Background(), "alert:", []market.Hold{{Holder: "alert:2", Market: forge}}); err != nil {
		t.Fatal(err)
	}
	if rep, err := d.Reconcile(context.Background()); err != nil || rep.Created != 3 {
		t.Fatalf("reconcile = %+v %v", rep, err)
	}
}

func second[T any](_ T, err error) error { return err }

// A 304 is ESI's own confirmation that the book is unchanged. The price keeps the observation time
// of the data (alerts and "what changed" rest on it); only its age is counted from the
// confirmation.
func TestAConfirmedPriceStaysFreshButKeepsItsObservationTime(t *testing.T) {
	p := price(1000)
	confirmed := t0 + clock.Millis((20 * time.Minute).Milliseconds())
	read := &fakeRead{snap: &application.StoredSnapshot{ObservedAt: t0, ConfirmedAt: confirmed, FetchedAt: confirmed,
		Locations: []domain.LocationBest{{LocationID: 60003760, BestSell: &p, SellVolume: 1}}}}
	clk := clock.NewManual(t0)
	r := application.NewReader(read, clk, 15*time.Minute)
	for _, c := range []struct {
		name string
		now  time.Duration
		want market.FreshnessKind
		age  time.Duration
	}{
		{"30 minutes after the data, 10 after the confirmation", 30 * time.Minute, market.Fresh, 0},
		{"exactly the limit after the confirmation", 35 * time.Minute, market.Fresh, 0},
		{"one millisecond past it", 35*time.Minute + time.Millisecond, market.Stale, 15*time.Minute + time.Millisecond},
	} {
		clk.Set(t0 + clock.Millis(c.now.Milliseconds()))
		obs, err := r.Price(context.Background(), forge, market.Region(), market.Sell)
		if err != nil || obs.Freshness.Kind != c.want || obs.Freshness.Age != c.age || obs.ObservedAt == nil || *obs.ObservedAt != t0 {
			t.Fatalf("%s: obs = %+v %v", c.name, obs, err)
		}
	}
}

func TestAConfirmedLadderIsFreshFromTheConfirmation(t *testing.T) {
	confirmed := t0 + clock.Millis((20 * time.Minute).Milliseconds())
	clk := clock.NewManual(t0 + clock.Millis((30 * time.Minute).Milliseconds()))
	store := &fakeDepth{levels: &application.StoredLevels{ObservedAt: t0, ConfirmedAt: confirmed}}
	r := application.NewDepthReader(store, fakeStations{10000002}, clk, 15*time.Minute)
	q, err := r.Depth(context.Background(), 60003760, 34)
	if err != nil || q.State != market.Quoted || q.Freshness.Kind != market.Fresh || q.ObservedAt == nil || *q.ObservedAt != t0 {
		t.Fatalf("quote = %+v %v", q, err)
	}
	clk.Set(t0 + clock.Millis((36 * time.Minute).Milliseconds()))
	if q, _ = r.Depth(context.Background(), 60003760, 34); q.Freshness.Kind != market.Stale {
		t.Fatalf("a ladder 16 minutes after its confirmation is %v, want stale", q.Freshness.Kind)
	}
}

// A 304 writes one touch at the time of the reply and nothing else: no snapshot, no event.
func TestANotModifiedReplyConfirmsAtTheReplyTimeAndStoresNothing(t *testing.T) {
	store := newStore()
	store.head = &application.SnapshotHead{ObservedAt: t0 - 1000, ETag: "e1", Expires: t0 - 1}
	clk := clock.NewManual(t0)
	out, err := orders(clk, store, &fakeOrders{res: application.OrdersResult{NotModified: true, Expires: t0 + 300_000}}, true).Collect(context.Background(), job(), "corr")
	if err != nil || out != application.NotModified || len(store.touched) != 1 || store.touched[0] != t0 || len(store.stored) != 0 || len(store.events) != 0 {
		t.Fatalf("out %v err %v touched %v stored %d events %d", out, err, store.touched, len(store.stored), len(store.events))
	}
}

// An ESI failure is never a confirmation, and a full answer stores its own observation and no touch.
func TestAFailedFetchConfirmsNothing(t *testing.T) {
	store := newStore()
	store.head = &application.SnapshotHead{ObservedAt: t0 - 1000, ETag: "e1", Expires: t0 - 1}
	src := &fakeOrders{err: fault.New(fault.TransientInfra, "upstream 503")}
	if _, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "corr"); err == nil || len(store.touched) != 0 {
		t.Fatalf("err %v touched %v", err, store.touched)
	}
}

func TestAChangedBookAnswersWithADataNotAConfirmation(t *testing.T) {
	store := newStore()
	store.head = &application.SnapshotHead{ObservedAt: t0 - 1000, ETag: "e1", Expires: t0 - 1}
	res := application.OrdersResult{ObservedAt: t0 - 500, ETag: "e2", Expires: t0 + 300_000}
	out, err := orders(clock.NewManual(t0), store, &fakeOrders{res: res}, true).Collect(context.Background(), job(), "corr")
	if err != nil || out != application.Stored || len(store.touched) != 0 || len(store.stored) != 1 || store.stored[0].ObservedAt != t0-500 {
		t.Fatalf("out %v err %v touched %v stored %+v", out, err, store.touched, store.stored)
	}
}

// ---- a 304 confirms only a whole market (ADR 0048 amendment)

// A head written before per-page validators existed has a page-one ETag only. Nothing proves how
// many pages it had, so the source gets no validators and reads the market in full.
func TestAHeadWithoutPageETagsIsReadInFullNotConfirmed(t *testing.T) {
	store := newStore()
	store.head = &application.SnapshotHead{ObservedAt: t0 - 1000, ETag: "legacy", Expires: t0 - 1}
	src := &fakeOrders{res: application.OrdersResult{Orders: book(), ObservedAt: t0 - 1000, PageETags: []string{"legacy"}, ETag: "legacy"}}
	out, err := orders(clock.NewManual(t0), store, src, true).Collect(context.Background(), job(), "c")
	if err != nil || len(src.etags) != 0 || len(store.touched) != 0 || out != application.Stored || len(store.stored) != 1 {
		t.Fatalf("out %v err %v sent %v touched %v stored %d", out, err, src.etags, store.touched, len(store.stored))
	}
	if fmt.Sprint(store.stored[0].PageETags) != "[legacy]" {
		t.Fatalf("stored %+v", store.stored[0])
	}
}

// A full read that came back as exactly the stored observation (same time, same validator of every
// page) is the whole market seen unchanged: it confirms like an all-304 answer and writes no snapshot.
func TestAFullReadOfTheSameObservationConfirmsWithoutAWrite(t *testing.T) {
	store := newStore()
	store.head = &application.SnapshotHead{ObservedAt: t0 - 1000, ETag: "a", PageETags: []string{"a", "b"}, Expires: t0 - 1}
	res := application.OrdersResult{Orders: book(), ObservedAt: t0 - 1000, ETag: "a", PageETags: []string{"a", "b"}, Expires: t0 + 300_000}
	out, err := orders(clock.NewManual(t0), store, &fakeOrders{res: res}, true).Collect(context.Background(), job(), "c")
	if err != nil || out != application.NotModified || len(store.touched) != 1 || len(store.stored) != 0 || len(store.events) != 0 {
		t.Fatalf("out %v err %v touched %v stored %d events %d", out, err, store.touched, len(store.stored), len(store.events))
	}
}

// Every way a full answer can differ from the stored book is a new observation that is stored, never
// a confirmation.
func TestAFullReadThatDiffersInAnyWayIsStoredNeverConfirmed(t *testing.T) {
	head := func() *application.SnapshotHead {
		return &application.SnapshotHead{ObservedAt: t0 - 1000, ETag: "a", PageETags: []string{"a", "b"}, Expires: t0 - 1}
	}
	for name, res := range map[string]application.OrdersResult{
		"page 2 changed":  {ObservedAt: t0 - 1000, PageETags: []string{"a", "b2"}},
		"page 1 changed":  {ObservedAt: t0 - 1000, PageETags: []string{"a2", "b"}},
		"page count grew": {ObservedAt: t0 - 1000, PageETags: []string{"a", "b", "c"}},
		"page count fell": {ObservedAt: t0 - 1000, PageETags: []string{"a"}},
		"newer time":      {ObservedAt: t0 - 500, PageETags: []string{"a", "b"}},
		"no validators":   {ObservedAt: t0 - 1000},
	} {
		store := newStore()
		store.head = head()
		res.Orders = book()
		out, err := orders(clock.NewManual(t0), store, &fakeOrders{res: res}, true).Collect(context.Background(), job(), "c")
		if err != nil || out != application.Stored || len(store.touched) != 0 || len(store.stored) != 1 {
			t.Fatalf("%s: out %v err %v touched %v stored %d", name, out, err, store.touched, len(store.stored))
		}
		if fmt.Sprint(store.stored[0].PageETags) != fmt.Sprint(res.PageETags) {
			t.Fatalf("%s: stored validators %v, want %v", name, store.stored[0].PageETags, res.PageETags)
		}
	}
}

// A failed, rate-limited or partial read is an error before any write: nothing is confirmed.
func TestARateLimitedOrPartialReadConfirmsNothing(t *testing.T) {
	for name, err := range map[string]error{
		"429":     fault.New(fault.RateLimited, "ESI asked to slow down"),
		"partial": fault.New(fault.UpstreamProtocol, "Last-Modified changed between pages"),
	} {
		store := newStore()
		store.head = &application.SnapshotHead{ObservedAt: t0 - 1000, PageETags: []string{"a", "b"}, Expires: t0 - 1}
		if _, got := orders(clock.NewManual(t0), store, &fakeOrders{err: err}, true).Collect(context.Background(), job(), "c"); got == nil || len(store.touched) != 0 || len(store.stored) != 0 {
			t.Fatalf("%s: err %v touched %v stored %d", name, got, store.touched, len(store.stored))
		}
	}
}
