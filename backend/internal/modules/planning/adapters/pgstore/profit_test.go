package pgstore_test

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

var _ application.ProfitStore = (*pgstore.Store)(nil)

func wsOf(t *testing.T, raw string) id.Workspace {
	t.Helper()
	ws, err := id.ParseWorkspace(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func amt(h int64) money.Opt[money.Amount] {
	a, err := money.NewAmount(h)
	if err != nil {
		panic(err)
	}
	return money.Known(a)
}

func TestProfitSettingsReadAsTheDefaultsAtVersionZeroUntilSaved(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	got, err := r.store.ProfitSettings(ctx, a)
	if err != nil || !reflect.DeepEqual(got, application.DefaultProfitSettings()) || got.Version != 0 {
		t.Fatalf("default settings %+v: %v", got, err)
	}
	if got.Objective != application.ObjectiveProfitPerHour || got.Basis != application.BasisInstant || got.BatchRuns != 10 || len(got.Hubs) != 0 || got.HasBuild {
		t.Fatalf("the defaults are not the design's: %+v", got)
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_profit_settings`); n != 0 {
		t.Fatalf("reading wrote %d rows", n)
	}
}

func TestProfitSettingsRoundTripEveryFieldAndGuardTheVersion(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	char, _ := id.CharacterFromDB(90_000_001)
	limit, _ := money.NewPrice(250_000_000_00)
	margin := uint64(500)
	s := application.ProfitSettings{Objective: application.ObjectiveMargin, Basis: application.BasisListed, BatchRuns: 1000,
		Hubs: []uint64{60003760, 60008494, 60011866}, ValuationHub: 60008494,
		HasBuild: true, BuildSource: inventory.CharacterSource(char), BuildLocation: 60003760,
		FacilityProfile: "Home", MinMarginBP: &margin, ExposureCap: &limit, FeeCharacter: char}

	v, err := r.store.PutProfitSettings(ctx, a, s, 0, 100)
	if err != nil || v != 1 {
		t.Fatalf("first save: version %d, %v", v, err)
	}
	got, err := r.store.ProfitSettings(ctx, a)
	s.Version = 1
	if err != nil || !reflect.DeepEqual(got, s) {
		t.Fatalf("round trip:\n got %+v\nwant %+v (%v)", got, s, err)
	}

	// A stale version, including "none stored" after a save, is a conflict and changes nothing.
	for _, stale := range []uint64{0, 2} {
		if _, err := r.store.PutProfitSettings(ctx, a, application.DefaultProfitSettings(), stale, 200); !errors.Is(err, application.ErrConflict) {
			t.Fatalf("version %d: %v, want a conflict", stale, err)
		}
	}
	if again, _ := r.store.ProfitSettings(ctx, a); !reflect.DeepEqual(again, s) {
		t.Fatalf("a refused save changed the settings: %+v", again)
	}

	// The next save clears every optional field and counts the version up.
	plain := application.DefaultProfitSettings()
	plain.Hubs, plain.ValuationHub = []uint64{60003760}, 60003760
	plain.HasBuild, plain.BuildSource = true, inventory.ManualSource()
	plain.BuildLocation = 60003760
	if v, err := r.store.PutProfitSettings(ctx, a, plain, 1, 300); err != nil || v != 2 {
		t.Fatalf("second save: %d, %v", v, err)
	}
	got, _ = r.store.ProfitSettings(ctx, a)
	plain.Version = 2
	if !reflect.DeepEqual(got, plain) {
		t.Fatalf("second round trip:\n got %+v\nwant %+v", got, plain)
	}
	if got.MinMarginBP != nil || got.ExposureCap != nil || got.FacilityProfile != "" {
		t.Fatalf("optional fields were not cleared: %+v", got)
	}

	// Another workspace keeps its own defaults and version.
	if other, _ := r.store.ProfitSettings(ctx, wsOf(t, wsB)); other.Version != 0 {
		t.Fatalf("the other workspace reads version %d", other.Version)
	}
}

func TestProfitSettingsOfAWorkspaceThatIsGoneAreNotFound(t *testing.T) {
	r := setup(t)
	gone := wsOf(t, strings.Repeat("d", 32))
	if _, err := r.store.PutProfitSettings(ctx, gone, application.DefaultProfitSettings(), 0, 1); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("got %v, want not found", err)
	}
}

func TestTwoSavesFromOneVersionAreDecidedOneAfterTheOther(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	var wg sync.WaitGroup
	results := make([]error, 8)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := application.DefaultProfitSettings()
			s.BatchRuns = uint64(i + 1)
			_, results[i] = r.store.PutProfitSettings(ctx, a, s, 0, clock.Millis(i))
		}()
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, application.ErrConflict):
			t.Fatalf("unexpected failure: %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d saves from version 0 succeeded, want exactly 1", won)
	}
}

func TestTheWatchlistKeepsTheOrderItemsWereAddedAndOneRowPerProduct(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	for i, p := range []id.Type{900, 100, 500} {
		if err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: p}, clock.Millis(1000+i)); err != nil {
			t.Fatal(err)
		}
	}
	// Putting a listed product again changes its efficiencies and keeps its place.
	if err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: 100, AssumedME: 10, AssumedTE: 20}, 5000); err != nil {
		t.Fatal(err)
	}
	got, err := r.store.ProfitWatch(ctx, a)
	want := []application.ProfitWatchItem{{Product: 900, AddedAt: 1000}, {Product: 100, AssumedME: 10, AssumedTE: 20, AddedAt: 1001}, {Product: 500, AddedAt: 1002}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("watchlist\n got %+v\nwant %+v (%v)", got, want, err)
	}
	// The same millisecond sorts by product, so the order is total.
	for _, p := range []id.Type{30, 20, 10} {
		if err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: p}, 9000); err != nil {
			t.Fatal(err)
		}
	}
	got, _ = r.store.ProfitWatch(ctx, a)
	var tail []id.Type
	for _, it := range got[3:] {
		tail = append(tail, it.Product)
	}
	if !reflect.DeepEqual(tail, []id.Type{10, 20, 30}) {
		t.Fatalf("items added together came back as %v", tail)
	}
}

func TestTheWatchlistIsCappedAtFiftyAndARepeatedPutAtTheCapStillWorks(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	for i := 1; i <= application.MaxProfitWatch; i++ {
		if err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: id.Type(i)}, 1); err != nil {
			t.Fatalf("item %d: %v", i, err)
		}
	}
	if err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: 51}, 1); !errors.Is(err, application.ErrProfitLimit) {
		t.Fatalf("the 51st item: %v, want the limit", err)
	}
	if err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: 7, AssumedME: 5}, 2); err != nil {
		t.Fatalf("changing a listed item at the cap: %v", err)
	}
	// The cap is per workspace.
	if err := r.store.PutProfitWatch(ctx, wsOf(t, wsB), application.ProfitWatchItem{Product: 51}, 1); err != nil {
		t.Fatalf("the other workspace: %v", err)
	}
	// Removing one makes room, and removing an item that is not listed is not an error.
	if err := r.store.RemoveProfitWatch(ctx, a, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.store.RemoveProfitWatch(ctx, a, 1); err != nil {
		t.Fatalf("removing twice: %v", err)
	}
	if err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: 51}, 3); err != nil {
		t.Fatalf("after room was made: %v", err)
	}
}

func TestTheWatchlistCapHoldsWhenAddsRunAtTheSameTime(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, limited := 0, 0
	for i := 1; i <= application.MaxProfitWatch+14; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: id.Type(i)}, 1)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, application.ErrProfitLimit):
				limited++
			default:
				t.Errorf("item %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if stored := r.count(`SELECT COUNT(*) FROM planning_profit_watch`); ok != application.MaxProfitWatch || limited != 14 || stored != application.MaxProfitWatch {
		t.Fatalf("%d added, %d refused, %d stored", ok, limited, stored)
	}
}

func TestHiddenBlueprintsAreASetCappedAt500(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	for _, bp := range []id.Type{30, 10, 20, 10} {
		if err := r.store.HideBlueprint(ctx, a, bp, 1); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.store.ProfitHidden(ctx, a)
	if err != nil || !reflect.DeepEqual(got, []id.Type{10, 20, 30}) {
		t.Fatalf("hidden %v: %v", got, err)
	}
	for i := 100; r.count(`SELECT COUNT(*) FROM planning_profit_hidden`) < application.MaxProfitHidden; i++ {
		if err := r.store.HideBlueprint(ctx, a, id.Type(i), 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.HideBlueprint(ctx, a, 99999, 1); !errors.Is(err, application.ErrProfitLimit) {
		t.Fatalf("the 501st: %v, want the limit", err)
	}
	if err := r.store.HideBlueprint(ctx, a, 10, 2); err != nil {
		t.Fatalf("hiding one already hidden at the cap: %v", err)
	}
	if err := r.store.UnhideBlueprint(ctx, a, 10); err != nil {
		t.Fatal(err)
	}
	if err := r.store.UnhideBlueprint(ctx, a, 10); err != nil {
		t.Fatalf("unhiding twice: %v", err)
	}
	if err := r.store.HideBlueprint(ctx, a, 99999, 3); err != nil {
		t.Fatalf("after room was made: %v", err)
	}
}

func TestDismissalsKeepTheEvidenceReplaceOnRepeatAndAreCapped(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	loss := application.ProfitDismissal{Product: 7, Fingerprint: "bp:1:10:20|v3|Home|instant|10|60003760|-", Figure: amt(-12_345), DismissedAt: 100}
	unknown := application.ProfitDismissal{Product: 3, Fingerprint: "x", DismissedAt: 50}
	for _, d := range []application.ProfitDismissal{loss, unknown} {
		if err := r.store.DismissProfit(ctx, a, d); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.store.ProfitDismissals(ctx, a)
	if err != nil || !reflect.DeepEqual(got, []application.ProfitDismissal{unknown, loss}) {
		t.Fatalf("dismissals\n got %+v\nwant %+v (%v)", got, []application.ProfitDismissal{unknown, loss}, err)
	}
	if _, known := got[0].Figure.Get(); known {
		t.Fatal("an unknown figure came back known")
	}
	again := application.ProfitDismissal{Product: 7, Fingerprint: "changed", Figure: amt(9_000_000_000_00), DismissedAt: 900}
	if err := r.store.DismissProfit(ctx, a, again); err != nil {
		t.Fatal(err)
	}
	got, _ = r.store.ProfitDismissals(ctx, a)
	if len(got) != 2 || !reflect.DeepEqual(got[1], again) {
		t.Fatalf("a repeated dismissal did not replace the first: %+v", got)
	}
	for i := 1000; r.count(`SELECT COUNT(*) FROM planning_profit_dismissals`) < application.MaxProfitDismissals; i++ {
		if err := r.store.DismissProfit(ctx, a, application.ProfitDismissal{Product: id.Type(i), Fingerprint: "f", DismissedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.store.DismissProfit(ctx, a, application.ProfitDismissal{Product: 99999, Fingerprint: "f"}); !errors.Is(err, application.ErrProfitLimit) {
		t.Fatalf("the 501st: %v, want the limit", err)
	}
	if err := r.store.DismissProfit(ctx, a, application.ProfitDismissal{Product: 7, Fingerprint: "again"}); err != nil {
		t.Fatalf("dismissing again at the cap: %v", err)
	}
	if err := r.store.RestoreProfit(ctx, a, 7); err != nil {
		t.Fatal(err)
	}
	if err := r.store.RestoreProfit(ctx, a, 7); err != nil {
		t.Fatalf("restoring twice: %v", err)
	}
	if err := r.store.DismissProfit(ctx, a, application.ProfitDismissal{Product: 99999, Fingerprint: "f"}); err != nil {
		t.Fatalf("after room was made: %v", err)
	}
}

func TestSeenRowsKeepEveryFigureIncludingUnknownAndNegativeOnes(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	full := application.ProfitSeen{Product: 11, Invested: amt(1_000_000_00), Gross: amt(1_250_000_00), Fees: amt(43_750_00),
		Profit: amt(206_250_00), ProfitPerHour: amt(41_250_00), ObservedAt: 500, SeenAt: 600}
	loss := application.ProfitSeen{Product: 12, Invested: amt(5_00), Gross: amt(1_00), Fees: amt(0), Profit: amt(-4_00), ObservedAt: 700, SeenAt: 800}
	bare := application.ProfitSeen{Product: 13, ObservedAt: 900, SeenAt: 1000}
	for _, s := range []application.ProfitSeen{full, loss, bare} {
		if err := r.store.RecordProfitSeen(ctx, a, s); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.store.ProfitSeen(ctx, a, []id.Type{11, 12, 13, 14})
	want := map[id.Type]application.ProfitSeen{11: full, 12: loss, 13: bare}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("seen\n got %+v\nwant %+v (%v)", got, want, err)
	}
	if only, _ := r.store.ProfitSeen(ctx, a, []id.Type{12}); len(only) != 1 {
		t.Fatalf("asking for one product returned %d", len(only))
	}
	if none, err := r.store.ProfitSeen(ctx, a, nil); err != nil || len(none) != 0 {
		t.Fatalf("asking for nothing returned %v (%v)", none, err)
	}
	full.Profit, full.SeenAt = amt(1), 2000
	if err := r.store.RecordProfitSeen(ctx, a, full); err != nil {
		t.Fatal(err)
	}
	got, _ = r.store.ProfitSeen(ctx, a, []id.Type{11})
	if !reflect.DeepEqual(got[11], full) || r.count(`SELECT COUNT(*) FROM planning_profit_seen`) != 3 {
		t.Fatalf("recording again did not replace the row: %+v", got[11])
	}
}

func TestSeenRowsStayAtOneHundredFiftyByReplacingTheOneSeenLongestAgo(t *testing.T) {
	r := setup(t)
	a := wsOf(t, wsA)
	for i := 1; i <= application.MaxProfitSeen; i++ {
		if err := r.store.RecordProfitSeen(ctx, a, application.ProfitSeen{Product: id.Type(i), SeenAt: clock.Millis(1000 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	// A row seen again is no longer the oldest.
	if err := r.store.RecordProfitSeen(ctx, a, application.ProfitSeen{Product: 1, SeenAt: 5000}); err != nil {
		t.Fatal(err)
	}
	if err := r.store.RecordProfitSeen(ctx, a, application.ProfitSeen{Product: 9001, SeenAt: 6000}); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_profit_seen WHERE workspace_id = $1`, wsA); n != application.MaxProfitSeen {
		t.Fatalf("%d seen rows, want %d", n, application.MaxProfitSeen)
	}
	got, _ := r.store.ProfitSeen(ctx, a, []id.Type{1, 2, 3, 9001})
	if _, ok := got[2]; ok || len(got) != 3 {
		t.Fatalf("the row seen longest ago (product 2) should have gone: %v", got)
	}
	// A different workspace has a cap of its own.
	for i := 1; i <= application.MaxProfitSeen; i++ {
		if err := r.store.RecordProfitSeen(ctx, wsOf(t, wsB), application.ProfitSeen{Product: id.Type(i), SeenAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM planning_profit_seen WHERE workspace_id = $1`, wsA); n != application.MaxProfitSeen {
		t.Fatalf("workspace A lost rows to workspace B: %d", n)
	}
}

func TestNoWorkspaceSeesOrChangesAnotherWorkspacesProfitRows(t *testing.T) {
	r := setup(t)
	a, b := wsOf(t, wsA), wsOf(t, wsB)
	s := application.DefaultProfitSettings()
	s.Hubs, s.ValuationHub = []uint64{1}, 1
	if _, err := r.store.PutProfitSettings(ctx, a, s, 0, 1); err != nil {
		t.Fatal(err)
	}
	must0 := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must0(r.store.PutProfitWatch(ctx, a, application.ProfitWatchItem{Product: 5}, 1))
	must0(r.store.HideBlueprint(ctx, a, 6, 1))
	must0(r.store.DismissProfit(ctx, a, application.ProfitDismissal{Product: 7, Fingerprint: "f"}))
	must0(r.store.RecordProfitSeen(ctx, a, application.ProfitSeen{Product: 8, SeenAt: 1}))

	// B reads nothing of A's.
	if got, _ := r.store.ProfitSettings(ctx, b); got.Version != 0 || len(got.Hubs) != 0 {
		t.Fatalf("B reads A's settings: %+v", got)
	}
	if w, _ := r.store.ProfitWatch(ctx, b); len(w) != 0 {
		t.Fatalf("B reads A's watchlist: %+v", w)
	}
	if h, _ := r.store.ProfitHidden(ctx, b); len(h) != 0 {
		t.Fatalf("B reads A's hidden list: %v", h)
	}
	if d, _ := r.store.ProfitDismissals(ctx, b); len(d) != 0 {
		t.Fatalf("B reads A's dismissals: %+v", d)
	}
	if seen, _ := r.store.ProfitSeen(ctx, b, []id.Type{8}); len(seen) != 0 {
		t.Fatalf("B reads A's seen rows: %+v", seen)
	}
	// B's removals, restores and stale-version saves leave A's rows alone.
	must0(r.store.RemoveProfitWatch(ctx, b, 5))
	must0(r.store.UnhideBlueprint(ctx, b, 6))
	must0(r.store.RestoreProfit(ctx, b, 7))
	if _, err := r.store.PutProfitSettings(ctx, b, application.DefaultProfitSettings(), 1, 2); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("B saved over a version it never had: %v", err)
	}
	for _, tbl := range profitTables {
		if got := r.count(fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE workspace_id = $1", tbl), wsA); got != 1 {
			t.Fatalf("%s: A has %d rows, want 1", tbl, got)
		}
	}
}

// profitRows gives a workspace one row in every profit table.
func (r *rig) profitRows(ws string) {
	r.t.Helper()
	w := wsOf(r.t, ws)
	s := application.DefaultProfitSettings()
	s.Hubs, s.ValuationHub = []uint64{60003760}, 60003760
	_, err := r.store.PutProfitSettings(ctx, w, s, 0, 1)
	for _, e := range []error{
		err,
		r.store.PutProfitWatch(ctx, w, application.ProfitWatchItem{Product: 5}, 1),
		r.store.HideBlueprint(ctx, w, 6, 1),
		r.store.DismissProfit(ctx, w, application.ProfitDismissal{Product: 7, Fingerprint: "f", DismissedAt: 1}),
		r.store.RecordProfitSeen(ctx, w, application.ProfitSeen{Product: 8, SeenAt: 1}),
	} {
		if e != nil {
			r.t.Fatal(e)
		}
	}
}

func TestTheEraserRemovesEveryProfitRowOfTheWorkspaceAndOnlyThat(t *testing.T) {
	r := setup(t)
	r.profitRows(wsA)
	r.profitRows(wsB)
	for _, tbl := range profitTables {
		if r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA) != 1 {
			t.Fatalf("%s has no row to erase: the test proves nothing", tbl)
		}
	}
	// Twice: erasing is idempotent.
	for i := 0; i < 2; i++ {
		if _, err := application.NewEraser(r.store).EraseWorkspace(ctx, r.a.Workspace()); err != nil {
			t.Fatal(err)
		}
	}
	for _, tbl := range profitTables {
		if left := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA); left != 0 {
			t.Fatalf("%s: %d rows left", tbl, left)
		}
		if kept := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsB); kept != 1 {
			t.Fatalf("%s: the other workspace has %d rows, want 1", tbl, kept)
		}
	}
}

func TestRemovingTheWorkspaceRowRemovesTheProfitRowsToo(t *testing.T) {
	r := setup(t)
	r.profitRows(wsA)
	r.profitRows(wsB)
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	for _, tbl := range profitTables {
		if left := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsA); left != 0 {
			t.Fatalf("%s: %d rows left", tbl, left)
		}
		if kept := r.count("SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", wsB); kept != 1 {
			t.Fatalf("%s: the other workspace lost its row", tbl)
		}
	}
}

func TestProfitWorkspacesListsOnlyWorkspacesThatSavedAHubList(t *testing.T) {
	r := setup(t)
	a, b := wsOf(t, wsA), wsOf(t, wsB)
	got, err := r.store.ProfitWorkspaces(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("no settings stored: %v %v", got, err)
	}
	// A saved choice without a hub holds no market, so the workspace is not listed.
	noHub := application.DefaultProfitSettings()
	if _, err := r.store.PutProfitSettings(ctx, a, noHub, 0, clock.Millis(1)); err != nil {
		t.Fatal(err)
	}
	withHub := application.DefaultProfitSettings()
	withHub.Hubs, withHub.ValuationHub = []uint64{60003760}, 60003760
	if _, err := r.store.PutProfitSettings(ctx, b, withHub, 0, clock.Millis(1)); err != nil {
		t.Fatal(err)
	}
	got, err = r.store.ProfitWorkspaces(ctx)
	if err != nil || len(got) != 1 || got[0] != b {
		t.Fatalf("only the workspace with a hub: %v %v", got, err)
	}
}
