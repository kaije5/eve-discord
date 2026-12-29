package app_test

// A harness for looking at the L02 web shell (apps/web) against this backend in a real browser. It
// is skipped unless G05E_BROWSER_SERVE names a file: the test then seeds every module the shell
// has a page for, writes the address and the session of the signed-in pilot to that file, and keeps
// serving until the file `<name>.stop` appears. It is a tool, not a check: nothing here asserts.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestServeSeededAppForABrowser(t *testing.T) {
	out := os.Getenv("G05E_BROWSER_SERVE")
	if out == "" {
		t.Skip("G05E_BROWSER_SERVE is not set")
	}
	dist := os.Getenv("G05E_BROWSER_ASSETS")
	if dist == "" {
		t.Fatal("G05E_BROWSER_ASSETS must name the built apps/web/dist")
	}
	const addr = "127.0.0.1:58731"
	// The seeding requests carry the origin the app is configured with.
	defer func(was string) { origin = was }(origin)
	origin = "http://" + addr
	w := newTodayWorld(t, "WEB__ASSETS_DIR", dist, "APP__BIND_ADDR", addr, "APP__PUBLIC_BASE_URL", origin,
		"EVE__REDIRECT_URI", origin+"/auth/callback", "FINANCE__ENABLED", "true")
	a := w.signIn(t, pilot(90000501, "Alpha"))
	w.seedAllSources(t, a)
	body, _ := json.Marshal(map[string]string{"url": "http://" + addr, "cookie_name": a.session.Name, "cookie_value": a.session.Value, "csrf": a.csrf})
	if err := os.WriteFile(out, body, 0o600); err != nil {
		t.Fatal(err)
	}
	stop := out + ".stop"
	for deadline := time.Now().Add(25 * time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if _, err := os.Stat(filepath.Clean(stop)); err == nil {
			return
		}
	}
}
