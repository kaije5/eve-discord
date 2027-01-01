package pgstore_test

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// storeLadders stores a snapshot with ladders at the given locations for a market held by holder.
func (r rig) storeLadders(holder string, m market.Market, observed int64, locations ...uint64) {
	r.t.Helper()
	sid := r.hold(holder, m)
	var ladders []domain.LocationLadder
	for _, l := range locations {
		ladders = append(ladders, ladder(l))
	}
	snap := application.NewSnapshot{ObservedAt: t0 + clock.Millis(observed), FetchedAt: t0 + clock.Millis(observed) + 1000, OrderCount: 3, WithLevels: true, Ladders: ladders}
	if _, err := r.store.StoreSnapshot(context.Background(), sid, snap, rows(1000, 900), nil); err != nil {
		r.t.Fatal(err)
	}
}

func TestLevelsManyAnswersEveryKeyAsLevelsDoes(t *testing.T) {
	r := setup(t)
	r.storeLadders("a", forge, 0, 60003760)      // a ladder at 60003760, an empty book at 60003761 (rows() has orders there)
	r.storeLadders("b", domain1, 5000, 60003760) // another region and observation time
	sidNoLevels := r.hold("c", tritan)           // a snapshot written without ladders
	if _, err := r.store.StoreSnapshot(context.Background(), sidNoLevels, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 1}, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	ghost := market.Market{Region: 10000002, Type: 9999} // never subscribed
	keys := []application.LevelKey{
		{Market: forge, Location: 60003760}, {Market: forge, Location: 60003761}, {Market: forge, Location: 60009999},
		{Market: domain1, Location: 60003760}, {Market: tritan, Location: 60003760}, {Market: ghost, Location: 60003760},
		{Market: forge, Location: 60003760}, // a repeated key
	}
	got, err := r.store.LevelsMany(context.Background(), keys)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		want, err := r.store.Levels(context.Background(), k.Market, k.Location)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got[k], want) {
			t.Fatalf("key %+v: batch %+v, single %+v", k, got[k], want)
		}
	}
	if got[keys[0]] == nil || got[keys[1]] == nil || got[keys[4]] != nil || got[keys[5]] != nil {
		t.Fatalf("presence wrong: quoted=%v emptyBook=%v noLevels=%v ghost=%v", got[keys[0]], got[keys[1]], got[keys[4]], got[keys[5]])
	}
	if got[keys[3]].ObservedAt != t0+5000 {
		t.Fatalf("second region observed %d, want its own", got[keys[3]].ObservedAt)
	}
	if none, err := r.store.LevelsMany(context.Background(), nil); err != nil || len(none) != 0 {
		t.Fatalf("no keys = %+v %v", none, err)
	}
}

// A thousand pairs are one read, not a thousand. The budget is the measured time with wide
// headroom for a loaded CI host; the figure itself is in docs/architecture/market-data.md.
func TestLevelsManyReadsAThousandPairsWithinABudget(t *testing.T) {
	r := setup(t)
	r.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) SELECT g, 'Item ' || g, 'item ' || g, 1 FROM generate_series(1000, 1249) AS g`)
	var keys []application.LevelKey
	for n := 0; n < 250; n++ {
		m := market.Market{Region: 10000002, Type: id.Type(1000 + n)}
		locs := []uint64{60003760, 60003761, 60003762, 60003763}
		r.storeLadders(fmt.Sprintf("h:%d", n), m, 0, locs...)
		for _, l := range locs {
			keys = append(keys, application.LevelKey{Market: m, Location: l})
		}
	}
	if _, err := r.store.LevelsMany(context.Background(), keys[:4]); err != nil { // the first use of a statement prepares it
		t.Fatal(err)
	}
	start := time.Now()
	got, err := r.store.LevelsMany(context.Background(), keys)
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("LevelsMany of %d keys: %v", len(keys), took)
	start = time.Now()
	for _, k := range keys {
		if _, err := r.store.Levels(context.Background(), k.Market, k.Location); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("Levels x %d one by one: %v", len(keys), time.Since(start))
	if len(got) != 1000 {
		t.Fatalf("answers = %d", len(got))
	}
	for _, i := range []int{0, 1, 499, 999} {
		want, _ := r.store.Levels(context.Background(), keys[i].Market, keys[i].Location)
		if !reflect.DeepEqual(got[keys[i]], want) {
			t.Fatalf("key %+v: batch %+v, single %+v", keys[i], got[keys[i]], want)
		}
	}
	if took > time.Second {
		t.Fatalf("1,000 pairs took %v", took)
	}
}

func TestHistoryManyAnswersEveryMarketAsHistoryDoes(t *testing.T) {
	r := setup(t)
	record := func(holder string, m market.Market, days ...domain.HistoryDay) {
		sid := r.hold(holder, m)
		err := r.store.RecordHistory(context.Background(), sid, application.HistoryUpdate{Days: days, ETag: "h", FetchedAt: t0, ScheduleKey: application.HistoryKey(m), LoadFrom: 90,
			Recompute: func([]domain.HistoryDay) ([]market.Baseline, *application.Event) {
				return []market.Baseline{{Average: *price(600), WindowDays: 30, DaysUsed: uint32(len(days)), TotalVolume: 20}}, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
	}
	record("a", forge, day(100, 500), day(101, 700))
	record("b", domain1, day(99, 300))
	r.hold("c", tritan) // subscribed, no days, no baseline row
	ghost := market.Market{Region: 10000002, Type: 9999}
	ms := []market.Market{forge, domain1, tritan, ghost, forge}
	got, err := r.store.HistoryMany(context.Background(), ms, 90, 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		days, rev, err := r.store.History(context.Background(), m, 90, 30)
		if err != nil {
			t.Fatal(err)
		}
		h, has := got[m]
		if m == ghost {
			if has {
				t.Fatalf("a market nobody subscribed to has history %+v", h)
			}
			continue
		}
		if !has || h.Revision != rev || !reflect.DeepEqual(h.Days, days) {
			t.Fatalf("market %+v: batch %+v (%v), single %+v rev %d", m, h, has, days, rev)
		}
	}
	if len(got[forge].Days) != 2 || got[forge].Revision == 0 || len(got[tritan].Days) != 0 || got[tritan].Revision != 0 {
		t.Fatalf("forge %+v tritan %+v", got[forge], got[tritan])
	}
	if none, err := r.store.HistoryMany(context.Background(), nil, 90, 30); err != nil || len(none) != 0 {
		t.Fatalf("no markets = %+v %v", none, err)
	}
}
