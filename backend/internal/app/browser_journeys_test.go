package app_test

// The server side of the G06.2 browser journeys (apps/web/e2e-go). It is a tool, not a check:
// nothing here asserts, and it is skipped unless G062_SERVE is set. The test starts two real
// applications on fixed local ports, serving the built web assets: "full" has every module on,
// "off" has logistics, finance, industry, planning, contracts and colonies off. Upstreams are
// controlled servers (EVE SSO, EVE ESI, Discord). A small control server on its own port lets the
// Playwright specs do what only an upstream would do (choose who signs in next, change what the
// EVE data says) and read durable state to prove an effect. Nothing here can reach production: the
// databases and Redis are the throwaway servers named by TEST_POSTGRES_URL and TEST_REDIS_URL.
//
// Seeds use the services and the rows a sync would have stored, the same way the end-to-end tests
// of this package do; every browser action goes through the real routes.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

type journeyWorld struct {
	name string
	w    *todayWorld
}

type controlTask struct {
	f    func(t *testing.T) (any, int)
	done chan controlResult
}

type controlResult struct {
	body   any
	status int
}

var identifier = regexp.MustCompile(`^[a-z_]{1,64}$`)

func TestServeBrowserJourneys(t *testing.T) {
	ready := os.Getenv("G062_SERVE")
	if ready == "" {
		t.Skip("G062_SERVE is not set")
	}
	dist := os.Getenv("G062_ASSETS")
	if dist == "" {
		t.Fatal("G062_ASSETS must name the built apps/web/dist")
	}
	addr := func(env, def string) string {
		if v := os.Getenv(env); v != "" {
			return v
		}
		return def
	}
	fullAddr, offAddr, ctlAddr := addr("G062_FULL_ADDR", "127.0.0.1:59171"), addr("G062_OFF_ADDR", "127.0.0.1:59173"), addr("G062_CONTROL_ADDR", "127.0.0.1:59172")
	base := func(a string) []string {
		o := "http://" + a
		// One loopback address signs in dozens of pilots a minute here; the per-address limit
		// (default 20) is covered by the accounts tests, not by these journeys.
		return []string{"WEB__ASSETS_DIR", dist, "APP__BIND_ADDR", a, "APP__PUBLIC_BASE_URL", o, "EVE__REDIRECT_URI", o + "/auth/callback",
			"WEB__SIGN_IN_PER_ADDRESS_PER_MINUTE", "1000"}
	}
	full := &journeyWorld{"full", newWallClockTodayWorld(t, append(base(fullAddr), "FINANCE__ENABLED", "true")...)}
	off := &journeyWorld{"off", newWallClockTodayWorld(t, append(base(offAddr),
		"LOGISTICS__ENABLED", "false", "PLANNING__ENABLED", "false", "INDUSTRY__ENABLED", "false", "CONTRACTS__ENABLED", "false",
		"COLONIES__ENABLED", "false", "FINANCE__ENABLED", "false")...)}
	worlds := map[string]*journeyWorld{"full": full, "off": off}

	tasks := make(chan controlTask)
	stop := make(chan struct{})
	// run hands a function to the test goroutine, which owns t, and waits for it.
	run := func(f func(t *testing.T) (any, int)) controlResult {
		done := make(chan controlResult, 1)
		select {
		case tasks <- controlTask{f, done}:
			return <-done
		case <-stop:
			return controlResult{map[string]string{"error": "stopping"}, 503}
		}
	}
	reply := func(w http.ResponseWriter, r controlResult) {
		w.Header().Set("Content-Type", "application/json")
		if r.status == 0 {
			r.status = 200
		}
		w.WriteHeader(r.status)
		_ = json.NewEncoder(w).Encode(r.body)
	}
	bad := controlResult{map[string]string{"error": "missing or bad parameter"}, 400}
	pick := func(r *http.Request) (*journeyWorld, bool) { w, ok := worlds[r.URL.Query().Get("world")]; return w, ok }

	mux := http.NewServeMux()
	mux.HandleFunc("GET /control/ready", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, controlResult{map[string]bool{"ready": true}, 200})
	})
	mux.HandleFunc("POST /control/next-login", func(w http.ResponseWriter, r *http.Request) {
		jw, ok := pick(r)
		var in struct {
			Character uint64 `json:"character"`
			Name      string `json:"name"`
		}
		if !ok || json.NewDecoder(r.Body).Decode(&in) != nil || in.Character == 0 || in.Name == "" {
			reply(w, bad)
			return
		}
		jw.w.sso.NextLogin(ssotest.Claims{Character: in.Character, Name: in.Name, Owner: "owner-" + in.Name})
		reply(w, controlResult{map[string]bool{"ok": true}, 200})
	})
	mux.HandleFunc("POST /control/seed", func(w http.ResponseWriter, r *http.Request) {
		jw, ok := pick(r)
		var in struct {
			Scenario  string `json:"scenario"`
			Workspace string `json:"workspace"`
			Character uint64 `json:"character"`
		}
		if !ok || json.NewDecoder(r.Body).Decode(&in) != nil || in.Workspace == "" {
			reply(w, bad)
			return
		}
		reply(w, run(func(t *testing.T) (any, int) { return seedJourney(t, jw.w, in.Scenario, in.Workspace, in.Character) }))
	})
	mux.HandleFunc("GET /control/count", func(w http.ResponseWriter, r *http.Request) {
		jw, ok := pick(r)
		table, ws := r.URL.Query().Get("table"), r.URL.Query().Get("workspace")
		if !ok || !identifier.MatchString(table) || ws == "" {
			reply(w, bad)
			return
		}
		reply(w, run(func(t *testing.T) (any, int) {
			// Only a table that has a workspace column can be counted.
			if jw.w.count(t, `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1 AND column_name = 'workspace_id'`, table) == 0 {
				return map[string]string{"error": "no such workspace table"}, 404
			}
			return map[string]int{"count": jw.w.count(t, "SELECT COUNT(*) FROM "+table+" WHERE workspace_id = $1", ws)}, 200
		}))
	})
	mux.HandleFunc("POST /control/stop", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, controlResult{map[string]bool{"stopping": true}, 200})
		go func() { time.Sleep(100 * time.Millisecond); close(stop) }()
	})
	ln, err := net.Listen("tcp", ctlAddr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Shutdown(context.Background()) }()
	if err := os.WriteFile(ready, []byte(`{"full":"http://`+fullAddr+`","off":"http://`+offAddr+`","control":"http://`+ctlAddr+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(40 * time.Minute)
	for {
		select {
		case task := <-tasks:
			body, status := task.f(t)
			task.done <- controlResult{body, status}
		case <-stop:
			return
		case <-deadline:
			return
		}
	}
}

// seedJourney does what a sync, a job or an upstream would have done for one workspace.
func seedJourney(t *testing.T, w *todayWorld, scenario, workspace string, character uint64) (any, int) {
	t.Helper()
	ws, err := id.ParseWorkspace(workspace)
	if err != nil {
		return map[string]string{"error": "bad workspace"}, 400
	}
	u := user{workspace: workspace, pilot: ssotest.Claims{Character: character}}
	now := w.now()
	switch scenario {
	case "colony": // an extractor that ends in three hours
		w.colony(t, u, now+hours(3))
	case "evidence-sooner": // the next colonies sync shows the program ending sooner
		w.setExtractorExpiry(t, u, now+hours(2))
	case "evidence-restarted": // ... or restarted a week out
		w.setExtractorExpiry(t, u, now+hours(24*7))
	case "esi-assets": // what ESI answers to the assets read of this character
		w.esi.set(character, assetsOfA())
	case "grant-reauth": // EVE stopped accepting the stored permission
		w.sql(t, `UPDATE grants_grants SET status = 'needs_reauth' WHERE workspace_id = $1`, workspace)
	case "industry-finished": // a plan whose job ended a minute ago, over stock the pilot entered
		ctx := t.Context()
		bp, err := w.r.Industry().AddBlueprint(ctx, ws, industry.NewBlueprint{BlueprintType: 1000, ProductType: planProduct, ProductPerRun: 2,
			Kind: industry.Original, RecipeVersion: "v1", Materials: []industry.Material{{Type: planBought, Base: 10}}})
		if err != nil {
			t.Fatalf("blueprint: %v", err)
		}
		plan, err := w.r.Industry().CreatePlan(ctx, ws, industry.NewPlan{BlueprintID: bp.ID, Name: "Hull run", Runs: 2,
			Source: inventory.ManualSource(), LocationID: planHome})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		if _, err := w.r.Industry().Install(ctx, ws, plan.ID, plan.Version, now-clock.Millis(time.Minute/time.Millisecond)); err != nil {
			t.Fatalf("install: %v", err)
		}
	default:
		return map[string]string{"error": "unknown scenario " + strconv.Quote(scenario)}, 400
	}
	return map[string]string{"seeded": scenario}, 200
}
