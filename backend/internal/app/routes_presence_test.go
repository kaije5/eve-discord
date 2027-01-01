package app_test

import (
	"context"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"os"
	"path/filepath"
	"testing"
)

func webConfigKV(t *testing.T, extra ...string) []string {
	t.Helper()
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	return append([]string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist}, extra...)
}

func TestFeatureRoutesExistOnlyWhenTheirModuleIsOn(t *testing.T) {
	e := setup(t)
	off, _ := start(t, e, e.config(t, webConfigKV(t)...))
	for _, path := range []string{"/api/v1/grants", "/api/v1/stock", "/api/v1/industry", "/api/v1/colonies", "/api/v1/planning"} {
		if code, body := get(t, off, path); code != 404 || body != `{"error":"not_found"}` {
			t.Errorf("%s with its module off: %d %q", path, code, body)
		}
	}
	// Today is the one exception: it exists whenever the web interface is on and shows the sources that
	// are on (ADR 0039).
	if code, _ := get(t, off, "/api/v1/today"); code != 401 {
		t.Errorf("/api/v1/today with the web interface on: %d, want 401 without a session", code)
	}
	e2 := setup(t)
	on, _ := start(t, e2, e2.config(t, webConfigKV(t, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true")...))
	for _, path := range []string{"/api/v1/grants", "/api/v1/stock"} {
		if code, body := get(t, on, path); code != 401 || body != `{"error":"unauthenticated"}` {
			t.Errorf("%s with its module on: %d %q", path, code, body)
		}
	}
}

// An EVE redirect path on an operational endpoint would shadow it or crash the route table. Start-up
// refuses it and names the path. Only the web interface mounts the callback, so without it the
// redirect path is never served and nothing can collide.
func TestTheEveCallbackCannotSitOnAnOperationalRoute(t *testing.T) {
	for _, web := range []bool{true} {
		for _, path := range []string{"/metrics", "/healthz", "/readyz"} {
			e := setup(t)
			kv := []string{"EVE__REDIRECT_URI", "http://localhost:8080" + path}
			if web {
				kv = append(webConfigKV(t), kv...)
			}
			cfg := e.config(t, kv...)
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("web=%v %s: start panicked: %v", web, path, p)
					}
				}()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r, err := app.Start(ctx, cfg, e.logger())
				if err == nil {
					cancel()
					_ = r.Wait()
					t.Errorf("web=%v %s: start accepted the callback on an operational route", web, path)
					return
				}
				if !strings.Contains(err.Error(), path) {
					t.Errorf("web=%v %s: error does not name the path: %v", web, path, err)
				}
			}()
		}
	}
}
