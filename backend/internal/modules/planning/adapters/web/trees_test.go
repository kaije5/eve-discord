package web_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/kernel/trips"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const treeID = "fedcba9876543210fedcba9876543210"

// trees is a console that records what it was asked and answers what it was given.
type trees struct {
	view     application.TreeView
	settings application.HubSettings
	profiles []string
	open     []trips.OpenTrip
	err      error
	seen     id.Workspace
	calls    []string
	spec     application.TreeSpec
	list     []application.TreeSummary
	saved    application.HubSettings
}

func (c *trees) note(a actor.Actor, format string, args ...any) {
	c.seen = a.Workspace()
	c.calls = append(c.calls, fmt.Sprintf(format, args...))
}

func (c *trees) List(_ context.Context, a actor.Actor) ([]application.TreeSummary, error) {
	c.note(a, "list")
	return c.list, c.err
}

func (c *trees) Preview(_ context.Context, a actor.Actor, s application.TreeSpec) (application.TreeView, error) {
	c.note(a, "preview")
	c.spec = s
	return c.view, c.err
}

func (c *trees) Create(_ context.Context, a actor.Actor, s application.TreeSpec) (application.TreeView, error) {
	c.note(a, "create")
	c.spec = s
	return c.view, c.err
}

func (c *trees) Get(_ context.Context, a actor.Actor, tree string) (application.TreeView, error) {
	c.note(a, "get %s", tree)
	return c.view, c.err
}

func (c *trees) Flip(_ context.Context, a actor.Actor, tree string, version uint64, node id.Type, m domain.Mode) (application.TreeView, error) {
	c.note(a, "flip %s v%d %d %s", tree, version, node, m)
	return c.view, c.err
}

func (c *trees) SetPick(_ context.Context, a actor.Actor, tree string, version uint64, node id.Type, k inventory.GroupKey) (application.TreeView, error) {
	c.note(a, "pick %s v%d %d %s@%d/%d", tree, version, node, k.Source, k.LocationID, k.TypeID)
	return c.view, c.err
}

func (c *trees) ClearPick(_ context.Context, a actor.Actor, tree string, version uint64, node id.Type) (application.TreeView, error) {
	c.note(a, "clearpick %s v%d %d", tree, version, node)
	return c.view, c.err
}

func (c *trees) AcceptBuy(_ context.Context, a actor.Actor, tree string, node id.Type, trip string, tv uint64, hold string) (application.TreeView, error) {
	c.note(a, "accept %s %d trip=%s v%d hold=%s", tree, node, trip, tv, hold)
	return c.view, c.err
}

func (c *trees) Cancel(_ context.Context, a actor.Actor, tree string, version uint64) (application.TreeView, error) {
	c.note(a, "cancel %s v%d", tree, version)
	return c.view, c.err
}

func (c *trees) OpenTrips(_ context.Context, a actor.Actor) ([]trips.OpenTrip, error) {
	c.note(a, "opentrips")
	return c.open, c.err
}

func (c *trees) Settings(_ context.Context, a actor.Actor) (application.HubSettings, error) {
	c.note(a, "settings")
	return c.settings, c.err
}

func (c *trees) SetSettings(_ context.Context, a actor.Actor, s application.HubSettings) (application.HubSettings, error) {
	c.note(a, "setsettings")
	c.saved = s
	if c.err != nil {
		return application.HubSettings{}, c.err
	}
	return s, nil
}

func (c *trees) FacilityProfiles(_ context.Context, a actor.Actor) ([]string, error) {
	c.note(a, "profiles")
	return c.profiles, c.err
}

func price(t *testing.T, h int64) money.Price {
	t.Helper()
	p, err := money.NewPrice(h)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func sendTrees(t *testing.T, c *trees, method, path, ws, body string) *httptest.ResponseRecorder {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, c).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if ws != "" {
		r.Header.Set("X-Test-Workspace", ws)
		r.Header.Set("X-Test-Token", "t")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// sampleTree has a built root, a bought part with offers and stock, and a part that cannot be built.
func sampleTree(t *testing.T) application.TreeView {
	seen := clock.Millis(1_800_000_000_000)
	secs := uint64(1200)
	return application.TreeView{ID: treeID, Version: 4, Root: 5000, Units: 2, Source: inventory.CharacterSource(id.NewCharacter(7)), LocationID: 60_000_004,
		Nodes: []application.NodeView{
			{Type: 5000, Depth: 0, Quantity: 2, Mode: domain.ModeBuild, Buildable: true, Runs: 2, Surplus: 0, GoalID: strings.Repeat("a", 32),
				Inputs:   []domain.Input{{Type: 34, Need: 6}, {Type: 5200, Need: 2}},
				Position: nil, Build: domain.CompleteFigure(price(t, 120_050), true), Seconds: &secs,
				Verdict: domain.Verdict{Mark: domain.MarkBuild, Hub: 60_003_760, Blocks: []domain.Block{{Side: domain.SideBuy, Hub: 60_008_494, Why: domain.BlockStale}}},
				Offers: []domain.HubOffer{{Hub: 60_003_760, Buy: domain.CompleteFigure(price(t, 130_000), true), UnitsOffered: 500, HaulingCounted: true,
					ObservedAt: &seen, Freshness: market.Freshness{Kind: market.Fresh}},
					{Hub: 60_008_494, Buy: domain.PartialFigure(price(t, 90_000), 3, false, domain.ReasonLadderTooShort), UnitsOffered: 1,
						Freshness: market.Freshness{Kind: market.Stale, Age: 90 * 60 * 1_000_000_000}}}},
			{Type: 34, Depth: 1, Quantity: 6, Mode: domain.ModeBuy, Buildable: false, Reason: domain.ReasonNoRecipe,
				Build: domain.UnknownFigure(domain.ReasonNoRecipe), Offers: []domain.HubOffer{{Hub: 60_003_760, Buy: domain.UnknownFigure(domain.ReasonNoPrice),
					Freshness: market.Freshness{Kind: market.Unavailable}}},
				Position: &application.NodePosition{Received: 1, NeededNow: 2, ExpectedLocally: 0, StillToBuy: 3, ToBuild: 0},
				Stock: application.StockView{Picks: []application.PickView{{Key: inventory.GroupKey{Source: inventory.ManualSource(), LocationID: 60_000_004, TypeID: 34},
					Free: 9, Units: 2, Counts: true, Override: true}}},
				CommittedNotOnTrip: true},
		}}
}

func TestPreviewReadsTheSpecAndShowsTheTreeWithoutAnIDOrVersion(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &trees{view: sampleTree(t)}
	c.view.ID, c.view.Version = "", 0
	w := sendTrees(t, c, http.MethodPost, "/api/v1/planning/trees/preview", ws,
		`{"root_type_id":5000,"units":2,"source":"character:7","location_id":"60000004","build_all":true,"build":[5100,5200]}`)
	body := decode(t, w)
	want := application.TreeSpec{Root: 5000, Units: 2, Source: inventory.CharacterSource(id.NewCharacter(7)), LocationID: 60_000_004, BuildAll: true, Build: []id.Type{5100, 5200}}
	if w.Code != 200 || !reflect.DeepEqual(c.spec, want) || c.seen.String() != ws {
		t.Fatalf("%d %s\nspec %+v", w.Code, w.Body, c.spec)
	}
	if body["id"] != nil || body["version"] != nil || body["root_type_id"] != float64(5000) || body["units"] != "2" ||
		body["source"] != "character:7" || body["location_id"] != "60000004" {
		t.Fatalf("%s", w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%v", w.Header())
	}
}

func TestCreateAnswersCreatedWithTheTreeAndTheSameSpec(t *testing.T) {
	c := &trees{view: sampleTree(t)}
	w := sendTrees(t, c, http.MethodPost, "/api/v1/planning/trees", id.Random{}.Hex(),
		`{"root_type_id":5000,"units":2,"source":"manual","location_id":"60000004"}`)
	body := decode(t, w)
	if w.Code != 201 || body["id"] != treeID || body["version"] != float64(4) || c.spec.Source != inventory.ManualSource() || c.spec.BuildAll || len(c.spec.Build) != 0 {
		t.Fatalf("%d %s %+v", w.Code, w.Body, c.spec)
	}
}

func TestATreeBodyThatIsNotExactlyRightIsRefusedBeforeTheUseCase(t *testing.T) {
	ws := id.Random{}.Hex()
	for name, body := range map[string]string{
		"empty":                 ``,
		"not json":              `nope`,
		"an unknown member":     `{"root_type_id":5000,"units":2,"source":"manual","location_id":"1","x":1}`,
		"a second document":     `{"root_type_id":5000,"units":2,"source":"manual","location_id":"1"} {}`,
		"no root":               `{"units":2,"source":"manual","location_id":"1"}`,
		"no units":              `{"root_type_id":5000,"source":"manual","location_id":"1"}`,
		"units as text":         `{"root_type_id":5000,"units":"2","source":"manual","location_id":"1"}`,
		"negative units":        `{"root_type_id":5000,"units":-1,"source":"manual","location_id":"1"}`,
		"a fractional unit":     `{"root_type_id":5000,"units":1.5,"source":"manual","location_id":"1"}`,
		"a root above 32 bits":  `{"root_type_id":4294967296,"units":2,"source":"manual","location_id":"1"}`,
		"no source":             `{"root_type_id":5000,"units":2,"location_id":"1"}`,
		"a source that is junk": `{"root_type_id":5000,"units":2,"source":"corp:1","location_id":"1"}`,
		"no location":           `{"root_type_id":5000,"units":2,"source":"manual"}`,
		"a location as number":  `{"root_type_id":5000,"units":2,"source":"manual","location_id":1}`,
		"a location with sign":  `{"root_type_id":5000,"units":2,"source":"manual","location_id":"-1"}`,
		"a build list of junk":  `{"root_type_id":5000,"units":2,"source":"manual","location_id":"1","build":["x"]}`,
	} {
		for _, path := range []string{"/api/v1/planning/trees/preview", "/api/v1/planning/trees"} {
			c := &trees{view: sampleTree(t)}
			w := sendTrees(t, c, http.MethodPost, path, ws, body)
			if w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.calls) != 0 {
				t.Fatalf("%s %s: %d %s calls %v", name, path, w.Code, w.Body, c.calls)
			}
		}
	}
}

func TestATreeIsShownWithFiguresThatNeverTurnUnknownIntoZero(t *testing.T) {
	c := &trees{view: sampleTree(t)}
	w := sendTrees(t, c, http.MethodGet, "/api/v1/planning/trees/"+treeID, id.Random{}.Hex(), "")
	body := decode(t, w)
	nodes := body["nodes"].([]any)
	if w.Code != 200 || len(nodes) != 2 || c.calls[0] != "get "+treeID {
		t.Fatalf("%d %s %v", w.Code, w.Body, c.calls)
	}
	root, leaf := nodes[0].(map[string]any), nodes[1].(map[string]any)
	build := root["build"].(map[string]any)
	if build["state"] != "complete" || build["total"] != "120050" || build["fresh"] != true || root["seconds"] != "1200" ||
		root["type_id"] != float64(5000) || root["quantity"] != "2" || root["mode"] != "build" || root["goal_id"] != strings.Repeat("a", 32) || root["position"] != nil {
		t.Fatalf("root: %v", root)
	}
	verdict := root["verdict"].(map[string]any)
	blocks := verdict["blocks"].([]any)
	if verdict["mark"] != "build" || verdict["hub_id"] != "60003760" || len(blocks) != 1 ||
		!reflect.DeepEqual(blocks[0], map[string]any{"side": "buy", "hub_id": "60008494", "why": "stale"}) {
		t.Fatalf("verdict: %v", verdict)
	}
	offers := root["offers"].([]any)
	stale := offers[1].(map[string]any)
	partial := stale["buy"].(map[string]any)
	if partial["state"] != "partial" || partial["total"] != nil || partial["priced"] != "90000" || partial["unpriced"] != "3" || partial["fresh"] != false ||
		!reflect.DeepEqual(partial["reasons"], []any{"ladder_too_short"}) || stale["freshness"] != "stale" || stale["age_seconds"] != float64(5400) ||
		stale["units_offered"] != "1" || stale["observed_at_unix_ms"] != nil {
		t.Fatalf("partial offer: %v", stale)
	}
	first := offers[0].(map[string]any)
	if first["hub_id"] != "60003760" || first["hauling_counted"] != true || first["observed_at_unix_ms"] != "1800000000000" || first["freshness"] != "fresh" || first["age_seconds"] != nil {
		t.Fatalf("offer: %v", first)
	}
	// A part that cannot be built: the build figure is unknown, with its reason; its price is unknown, not 0.
	unknown := leaf["build"].(map[string]any)
	if unknown["state"] != "unknown" || unknown["total"] != nil || unknown["priced"] != nil || !reflect.DeepEqual(unknown["reasons"], []any{"no_recipe"}) ||
		leaf["buildable"] != false || leaf["reason"] != "no_recipe" || leaf["goal_id"] != nil || leaf["seconds"] != nil || leaf["committed_not_on_trip"] != true {
		t.Fatalf("leaf: %v", leaf)
	}
	noPrice := leaf["offers"].([]any)[0].(map[string]any)["buy"].(map[string]any)
	if noPrice["state"] != "unknown" || noPrice["total"] != nil || leaf["verdict"].(map[string]any)["mark"] != nil || leaf["verdict"].(map[string]any)["hub_id"] != nil ||
		len(leaf["verdict"].(map[string]any)["blocks"].([]any)) != 0 {
		t.Fatalf("unknown offer: %v", leaf)
	}
	pos := leaf["position"].(map[string]any)
	if !reflect.DeepEqual(pos, map[string]any{"received": "1", "needed_now": "2", "expected_locally": "0", "still_to_buy": "3", "to_build": "0"}) {
		t.Fatalf("position: %v", pos)
	}
	picks := leaf["stock"].(map[string]any)["picks"].([]any)
	if !reflect.DeepEqual(picks, []any{map[string]any{"source": "manual", "location_id": "60000004", "free": "9", "units": "2", "counts": true, "override": true}}) {
		t.Fatalf("picks: %v", picks)
	}
	if !reflect.DeepEqual(root["inputs"], []any{map[string]any{"type_id": float64(34), "need": "6"}, map[string]any{"type_id": float64(5200), "need": "2"}}) {
		t.Fatalf("inputs: %v", root["inputs"])
	}
	// Lists are never null.
	if leaf["inputs"] == nil || root["stock"].(map[string]any)["picks"] == nil || leaf["offers"] == nil {
		t.Fatalf("a list is null: %v", leaf)
	}
}

func TestEachTreeActionPassesTheVersionAndTheNodeToTheUseCase(t *testing.T) {
	ws := id.Random{}.Hex()
	for _, tc := range []struct {
		name, method, path, body, call string
	}{
		{"flip", http.MethodPut, "/nodes/5100/mode", `{"version":4,"mode":"build"}`, "flip " + treeID + " v4 5100 build"},
		{"flip to buy", http.MethodPut, "/nodes/5100/mode", `{"version":4,"mode":"buy"}`, "flip " + treeID + " v4 5100 buy"},
		{"pick", http.MethodPut, "/nodes/34/pick", `{"version":4,"source":"character:7","location_id":"60000009"}`, "pick " + treeID + " v4 34 character:7@60000009/34"},
		{"clear pick", http.MethodDelete, "/nodes/34/pick?version=4", ``, "clearpick " + treeID + " v4 34"},
		{"accept", http.MethodPost, "/nodes/34/accept", `{"trip":"trip-1","trip_version":3,"hold":"hold-1"}`, "accept " + treeID + " 34 trip=trip-1 v3 hold=hold-1"},
		{"accept with the default hold", http.MethodPost, "/nodes/34/accept", `{"trip":"trip-1","trip_version":3}`, "accept " + treeID + " 34 trip=trip-1 v3 hold="},
		{"cancel", http.MethodPost, "/cancel", `{"version":4}`, "cancel " + treeID + " v4"},
	} {
		c := &trees{view: sampleTree(t)}
		w := sendTrees(t, c, tc.method, "/api/v1/planning/trees/"+treeID+tc.path, ws, tc.body)
		if w.Code != 200 || len(c.calls) != 1 || c.calls[0] != tc.call || decode(t, w)["id"] != treeID || c.seen.String() != ws {
			t.Fatalf("%s: %d %s calls %v, want %q", tc.name, w.Code, w.Body, c.calls, tc.call)
		}
	}
}

func TestATreeActionWithABadPathOrBodyNeverReachesTheUseCase(t *testing.T) {
	ws := id.Random{}.Hex()
	base := "/api/v1/planning/trees/" + treeID
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"a tree id of the wrong shape", http.MethodGet, "/api/v1/planning/trees/not-an-id", ``, 404, "not_found"},
		{"an uppercase tree id", http.MethodGet, "/api/v1/planning/trees/" + strings.ToUpper(treeID), ``, 404, "not_found"},
		{"a node that is not a number", http.MethodPut, base + "/nodes/abc/mode", `{"version":1,"mode":"buy"}`, 400, "bad_request"},
		{"a node above 32 bits", http.MethodPut, base + "/nodes/4294967296/mode", `{"version":1,"mode":"buy"}`, 400, "bad_request"},
		{"no version", http.MethodPut, base + "/nodes/5/mode", `{"mode":"buy"}`, 400, "bad_request"},
		{"a mode that is not one", http.MethodPut, base + "/nodes/5/mode", `{"version":1,"mode":"wait"}`, 400, "bad_request"},
		{"an unknown member", http.MethodPut, base + "/nodes/5/mode", `{"version":1,"mode":"buy","x":1}`, 400, "bad_request"},
		{"a pick with a junk source", http.MethodPut, base + "/nodes/5/pick", `{"version":1,"source":"x","location_id":"1"}`, 400, "bad_request"},
		{"a pick with no location", http.MethodPut, base + "/nodes/5/pick", `{"version":1,"source":"manual"}`, 400, "bad_request"},
		{"a clear with no version", http.MethodDelete, base + "/nodes/5/pick", ``, 400, "bad_request"},
		{"a clear with a junk version", http.MethodDelete, base + "/nodes/5/pick?version=x", ``, 400, "bad_request"},
		{"an accept with no trip", http.MethodPost, base + "/nodes/5/accept", `{"trip_version":1}`, 400, "bad_request"},
		{"an accept with no trip version", http.MethodPost, base + "/nodes/5/accept", `{"trip":"t"}`, 400, "bad_request"},
		{"a cancel with no version", http.MethodPost, base + "/cancel", `{}`, 400, "bad_request"},
		{"a version as text", http.MethodPost, base + "/cancel", `{"version":"1"}`, 400, "bad_request"},
	} {
		c := &trees{view: sampleTree(t)}
		w := sendTrees(t, c, tc.method, tc.path, ws, tc.body)
		if w.Code != tc.status || decode(t, w)["error"] != tc.code || len(c.calls) != 0 {
			t.Fatalf("%s: %d %s calls %v", tc.name, w.Code, w.Body, c.calls)
		}
	}
}

func TestTreeFailuresHaveStableCodesAndNeverShowTheCause(t *testing.T) {
	ws := id.Random{}.Hex()
	for _, tc := range []struct {
		err    error
		status int
		code   string
		extra  map[string]any
	}{
		{application.ErrNotFound, 404, "not_found", nil},
		{application.ErrConflict, 409, "conflict", nil},
		{application.ErrPlanStarted, 409, "plan_started", nil},
		{application.ErrSuggestionsOff, 409, "suggestions_off", nil},
		{trips.ErrPaused, 409, "dispatch_paused", nil},
		{application.Invalid("That part is built, not bought."), 400, "rejected", map[string]any{"message": "That part is built, not bought."}},
		{&domain.TreeError{Kind: domain.ErrTreeLimit, Limit: domain.LimitBuildNodes, Type: 5100}, 400, "tree_limit", map[string]any{"limit": "build_nodes"}},
		{&domain.TreeError{Kind: domain.ErrTreeLimit, Limit: domain.LimitDepth, Type: 5100}, 400, "tree_limit", map[string]any{"limit": "depth"}},
		{&domain.TreeError{Kind: domain.ErrTreeCycle, Type: 5100}, 400, "tree_cycle", nil},
		{&domain.TreeError{Kind: domain.ErrTooLarge, Type: 5100}, 400, "too_large", nil},
		{domain.ErrTooLarge, 400, "too_large", nil},
		{&domain.TreeError{Kind: domain.ErrInvalidTree, Type: 5100}, 400, "invalid_tree", nil},
		{application.Unavailable(errors.New("pq: relation planning_trees missing")), 503, "unavailable", nil},
		{errors.New("pq: relation planning_trees missing"), 503, "unavailable", nil},
	} {
		for _, call := range []struct{ method, path, body string }{
			{http.MethodPost, "/api/v1/planning/trees/preview", `{"root_type_id":5000,"units":2,"source":"manual","location_id":"1"}`},
			{http.MethodPost, "/api/v1/planning/trees", `{"root_type_id":5000,"units":2,"source":"manual","location_id":"1"}`},
			{http.MethodGet, "/api/v1/planning/trees", ``},
			{http.MethodGet, "/api/v1/planning/trees/" + treeID, ``},
			{http.MethodPost, "/api/v1/planning/trees/" + treeID + "/cancel", `{"version":1}`},
			{http.MethodGet, "/api/v1/planning/open-trips", ``},
			{http.MethodGet, "/api/v1/planning/settings", ``},
		} {
			w := sendTrees(t, &trees{err: tc.err}, call.method, call.path, ws, call.body)
			got := decode(t, w)
			if w.Code != tc.status || got["error"] != tc.code || strings.Contains(w.Body.String(), "pq:") || strings.Contains(w.Body.String(), "planning_trees") || strings.Contains(w.Body.String(), "5100") {
				t.Fatalf("%v on %s: %d %s", tc.err, call.path, w.Code, w.Body)
			}
			for k, v := range tc.extra {
				if got[k] != v {
					t.Fatalf("%v: %s is %v, want %v", tc.err, k, got[k], v)
				}
			}
		}
	}
}

func TestTheTreesOfAWorkspaceAreListedAsHeadersInTheOrderTheUseCaseGives(t *testing.T) {
	ws := id.Random{}.Hex()
	c := &trees{list: []application.TreeSummary{
		{ID: treeID, Root: 5000, Units: 2, Source: inventory.CharacterSource(id.NewCharacter(7)), LocationID: 60_000_004, State: application.TreeActive, Version: 4, Goals: 3,
			CreatedAt: 1_800_000_000_000, UpdatedAt: 1_800_000_060_000},
		{ID: strings.Repeat("b", 32), Root: 5100, Units: 1, Source: inventory.ManualSource(), LocationID: 60_000_005, State: application.TreeCancelled, Version: 2, Goals: 1,
			CreatedAt: 1_700_000_000_000, UpdatedAt: 1_700_000_000_000},
	}}
	w := sendTrees(t, c, http.MethodGet, "/api/v1/planning/trees", ws, "")
	body := decode(t, w)
	list, _ := body["trees"].([]any)
	if w.Code != 200 || len(list) != 2 || c.seen.String() != ws || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	want := map[string]any{"id": treeID, "root_type_id": float64(5000), "units": "2", "source": "character:7", "location_id": "60000004",
		"state": "active", "version": float64(4), "goals": float64(3), "created_at_unix_ms": "1800000000000", "updated_at_unix_ms": "1800000060000"}
	if !reflect.DeepEqual(list[0], want) || list[1].(map[string]any)["state"] != "cancelled" || list[1].(map[string]any)["source"] != "manual" {
		t.Fatalf("%s", w.Body)
	}
	// No tree is an empty list, not null.
	w = sendTrees(t, &trees{}, http.MethodGet, "/api/v1/planning/trees", ws, "")
	if got := decode(t, w); w.Code != 200 || !reflect.DeepEqual(got["trees"], []any{}) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestOpenTripsAreListedWithTheirHolds(t *testing.T) {
	c := &trees{open: []trips.OpenTrip{{ID: "trip-1", Name: "Run", Version: 3, OriginLabel: "Jita", DestinationLabel: "Home", UpdatedAt: 1_800_000_000_000,
		Holds: []trips.Hold{{ID: "hold-1", Name: "Bay", CapacityMicroM3: 5_000_000_000, Specialised: true, Accepted: []id.Type{34, 35}}}}}}
	w := sendTrees(t, c, http.MethodGet, "/api/v1/planning/open-trips", id.Random{}.Hex(), "")
	body := decode(t, w)
	trs := body["trips"].([]any)
	want := map[string]any{"id": "trip-1", "name": "Run", "version": float64(3), "origin": "Jita", "destination": "Home", "updated_at_unix_ms": "1800000000000",
		"holds": []any{map[string]any{"id": "hold-1", "name": "Bay", "capacity_micro_m3": "5000000000", "specialised": true, "accepted": []any{float64(34), float64(35)}}}}
	if w.Code != 200 || len(trs) != 1 || !reflect.DeepEqual(trs[0], want) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	empty := decode(t, sendTrees(t, &trees{}, http.MethodGet, "/api/v1/planning/open-trips", id.Random{}.Hex(), ""))
	if !reflect.DeepEqual(empty["trips"], []any{}) {
		t.Fatalf("no trips is an empty list: %v", empty)
	}
}

func TestSettingsAreShownWithTheProfilesThatCanBeChosen(t *testing.T) {
	rate := int64(250)
	c := &trees{settings: application.HubSettings{Hubs: []uint64{60_003_760, 60_008_494}, ValuationHub: 60_003_760, HaulingRate: &rate, FacilityProfile: "Home"},
		profiles: []string{"Home", "Outpost"}}
	w := sendTrees(t, c, http.MethodGet, "/api/v1/planning/settings", id.Random{}.Hex(), "")
	want := map[string]any{"hubs": []any{"60003760", "60008494"}, "valuation_hub": "60003760", "hauling_rate": "250", "facility_profile": "Home",
		"facility_profiles": []any{"Home", "Outpost"}}
	if w.Code != 200 || !reflect.DeepEqual(decode(t, w), want) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	none := decode(t, sendTrees(t, &trees{}, http.MethodGet, "/api/v1/planning/settings", id.Random{}.Hex(), ""))
	if !reflect.DeepEqual(none, map[string]any{"hubs": []any{}, "valuation_hub": nil, "hauling_rate": nil, "facility_profile": nil, "facility_profiles": []any{}}) {
		t.Fatalf("a workspace with no settings has no hubs and no profile, not zeros: %v", none)
	}
}

func TestSavingSettingsPassesEveryFieldAndAnswersTheSavedOnes(t *testing.T) {
	c := &trees{profiles: []string{"Home"}}
	w := sendTrees(t, c, http.MethodPut, "/api/v1/planning/settings", id.Random{}.Hex(),
		`{"hubs":["60003760","60008494"],"valuation_hub":"60008494","hauling_rate":"250","facility_profile":"Home"}`)
	rate := int64(250)
	want := application.HubSettings{Hubs: []uint64{60_003_760, 60_008_494}, ValuationHub: 60_008_494, HaulingRate: &rate, FacilityProfile: "Home"}
	if w.Code != 200 || !reflect.DeepEqual(c.saved, want) {
		t.Fatalf("%d %s saved %+v", w.Code, w.Body, c.saved)
	}
	// Null clears the optional ones.
	c = &trees{}
	w = sendTrees(t, c, http.MethodPut, "/api/v1/planning/settings", id.Random{}.Hex(), `{"hubs":["1"],"valuation_hub":"1","hauling_rate":null,"facility_profile":null}`)
	if w.Code != 200 || c.saved.HaulingRate != nil || c.saved.FacilityProfile != "" {
		t.Fatalf("%d %s saved %+v", w.Code, w.Body, c.saved)
	}
	// A refusal of the use case is shown as rejected, with its sentence.
	c = &trees{err: application.Invalid("That facility profile is not one of yours. Choose one from the list.")}
	w = sendTrees(t, c, http.MethodPut, "/api/v1/planning/settings", id.Random{}.Hex(), `{"hubs":["1"],"valuation_hub":"1","facility_profile":"Elsewhere"}`)
	if w.Code != 400 || decode(t, w)["error"] != "rejected" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func TestSettingsBodiesThatAreNotExactlyRightNeverReachTheUseCase(t *testing.T) {
	for name, body := range map[string]string{
		"no hubs member":         `{"valuation_hub":"1"}`,
		"hubs as numbers":        `{"hubs":[1],"valuation_hub":"1"}`,
		"a hub with a sign":      `{"hubs":["-1"],"valuation_hub":"1"}`,
		"a valuation hub as num": `{"hubs":["1"],"valuation_hub":1}`,
		"no valuation hub":       `{"hubs":["1"]}`,
		"a negative rate":        `{"hubs":["1"],"valuation_hub":"1","hauling_rate":"-5"}`,
		"a rate as a number":     `{"hubs":["1"],"valuation_hub":"1","hauling_rate":5}`,
		"a profile as a number":  `{"hubs":["1"],"valuation_hub":"1","facility_profile":5}`,
		"an unknown member":      `{"hubs":["1"],"valuation_hub":"1","extra":1}`,
		"more than 8 hubs":       `{"hubs":["1","2","3","4","5","6","7","8","9"],"valuation_hub":"1"}`,
	} {
		c := &trees{}
		w := sendTrees(t, c, http.MethodPut, "/api/v1/planning/settings", id.Random{}.Hex(), body)
		if w.Code != 400 || decode(t, w)["error"] != "bad_request" || len(c.calls) != 0 {
			t.Fatalf("%s: %d %s calls %v", name, w.Code, w.Body, c.calls)
		}
	}
}

func TestEveryTreeRouteNeedsASessionAndAMutationNeedsTheToken(t *testing.T) {
	base := "/api/v1/planning/trees/" + treeID
	routes := []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/planning/trees/preview", `{"root_type_id":5000,"units":2,"source":"manual","location_id":"1"}`},
		{http.MethodPost, "/api/v1/planning/trees", `{"root_type_id":5000,"units":2,"source":"manual","location_id":"1"}`},
		{http.MethodGet, "/api/v1/planning/trees", ``},
		{http.MethodGet, base, ``},
		{http.MethodPut, base + "/nodes/5/mode", `{"version":1,"mode":"buy"}`},
		{http.MethodPut, base + "/nodes/5/pick", `{"version":1,"source":"manual","location_id":"1"}`},
		{http.MethodDelete, base + "/nodes/5/pick?version=1", ``},
		{http.MethodPost, base + "/nodes/5/accept", `{"trip":"t","trip_version":1}`},
		{http.MethodPost, base + "/cancel", `{"version":1}`},
		{http.MethodGet, "/api/v1/planning/open-trips", ``},
		{http.MethodGet, "/api/v1/planning/settings", ``},
		{http.MethodPut, "/api/v1/planning/settings", `{"hubs":["1"],"valuation_hub":"1"}`},
	}
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, &trees{view: sampleTree(t)}).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range routes {
		c := &trees{view: sampleTree(t)}
		if w := sendTrees(t, c, r.method, r.path, "", r.body); w.Code != 401 || len(c.calls) != 0 {
			t.Fatalf("%s %s without a session: %d, calls %v", r.method, r.path, w.Code, c.calls)
		}
		if r.method == http.MethodGet {
			continue
		}
		c = &trees{view: sampleTree(t)}
		hh, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, &console{}, c).Mounts()...)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
		req.Header.Set("X-Test-Workspace", id.Random{}.Hex())
		w := httptest.NewRecorder()
		hh.ServeHTTP(w, req)
		if w.Code != 403 || len(c.calls) != 0 {
			t.Fatalf("%s %s without the token: %d, calls %v", r.method, r.path, w.Code, c.calls)
		}
	}
	_ = h
}

func TestTheWorkspaceComesFromTheSessionAndNothingInTheRequest(t *testing.T) {
	a, b := id.Random{}.Hex(), id.Random{}.Hex()
	c := &trees{view: sampleTree(t)}
	for _, ws := range []string{a, b} {
		sendTrees(t, c, http.MethodGet, "/api/v1/planning/trees/"+treeID, ws, "")
		if c.seen.String() != ws {
			t.Fatalf("the use case saw %s, the session was %s", c.seen, ws)
		}
	}
	// A workspace id in the body is not a member of any request.
	w := sendTrees(t, c, http.MethodPost, "/api/v1/planning/trees/"+treeID+"/cancel", a, `{"version":1,"workspace_id":"`+b+`"}`)
	if w.Code != 400 {
		t.Fatalf("a workspace id in the body must be refused: %d", w.Code)
	}
}
