package webassets_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/webassets"
)

const index = "<!doctype html><title>EVE Companion</title><div id=root></div>"

func site(t *testing.T) (string, http.Handler) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "dist")
	must(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o755))
	write(t, dir, "index.html", index)
	write(t, dir, "assets/index-abc123.js", "console.log(1)")
	write(t, dir, "assets/index-abc123.css", "body{}")
	write(t, dir, "favicon.svg", "<svg/>")
	s, err := webassets.Load(dir)
	must(t, err)
	return dir, s.Handler()
}

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func call(h http.Handler, method, uri string) (int, http.Header, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, uri, nil))
	body, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, rec.Header(), string(body)
}

func TestTheAppRootServesTheShellThatMustNotBeCached(t *testing.T) {
	_, h := site(t)
	for _, uri := range []string{"/app", "/app/"} {
		code, hdr, body := call(h, "GET", uri)
		if code != 200 || body != index || hdr.Get("Content-Type") != "text/html; charset=utf-8" || hdr.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: %d %q %v", uri, code, body, hdr)
		}
	}
}

func TestDirectPathsInsideTheAppReloadIntoTheShell(t *testing.T) {
	_, h := site(t)
	for _, uri := range []string{"/app/today", "/app/stock/manual", "/app/settings/profile"} {
		if code, _, body := call(h, "GET", uri); code != 200 || body != index {
			t.Errorf("%s: %d %q", uri, code, body)
		}
	}
}

func TestBuiltAssetsAreServedWithTheirTypeAndCachedForAYear(t *testing.T) {
	_, h := site(t)
	code, hdr, body := call(h, "GET", "/app/assets/index-abc123.js")
	if code != 200 || body != "console.log(1)" || hdr.Get("Content-Type") != "text/javascript; charset=utf-8" ||
		hdr.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("js: %d %v", code, hdr)
	}
	if _, hdr, _ := call(h, "GET", "/app/assets/index-abc123.css"); hdr.Get("Content-Type") != "text/css; charset=utf-8" {
		t.Errorf("css: %v", hdr)
	}
	_, hdr, _ = call(h, "GET", "/app/favicon.svg")
	if hdr.Get("Content-Type") != "image/svg+xml" || hdr.Get("Cache-Control") != "no-cache" {
		t.Errorf("svg: %v", hdr)
	}
}

func TestAMissingFileIsA404AndNeverTheShell(t *testing.T) {
	_, h := site(t)
	for _, uri := range []string{"/app/assets/missing.js", "/app/assets/", "/app/assets/index-abc123.js.map", "/app/other.png"} {
		code, _, body := call(h, "GET", uri)
		if code != 404 || strings.Contains(body, "EVE Companion") {
			t.Errorf("%s: %d %q", uri, code, body)
		}
	}
}

func TestFilesOutsideTheBuiltDirectoryCannotBeReached(t *testing.T) {
	dir, h := site(t)
	write(t, filepath.Dir(dir), "outside.txt", "secret")
	for _, uri := range []string{"/app/../outside.txt", "/app/%2e%2e/outside.txt", "/app/assets/..%2f..%2foutside.txt",
		"/app//etc/passwd", "/app/..%5coutside.txt"} {
		if _, _, body := call(h, "GET", uri); strings.Contains(body, "secret") {
			t.Errorf("%s leaks", uri)
		}
	}
}

func TestOnlyReadsAreAllowedAndHeadWorks(t *testing.T) {
	_, h := site(t)
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		if code, _, _ := call(h, m, "/app/"); code != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d", m, code)
		}
	}
	code, hdr, body := call(h, "HEAD", "/app/")
	if code != 200 || body != "" || hdr.Get("Content-Type") == "" {
		t.Errorf("HEAD: %d %q %v", code, body, hdr)
	}
}

func TestEveryResponseCarriesTheBrowserHardeningHeaders(t *testing.T) {
	_, h := site(t)
	for _, uri := range []string{"/app/", "/app/assets/index-abc123.js", "/app/assets/missing.js"} {
		_, hdr, _ := call(h, "GET", uri)
		if hdr.Get("X-Content-Type-Options") != "nosniff" || hdr.Get("Referrer-Policy") != "no-referrer" || hdr.Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: %v", uri, hdr)
		}
	}
	_, hdr, _ := call(h, "GET", "/app/")
	csp := hdr.Get("Content-Security-Policy")
	for _, part := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'",
		"base-uri 'none'", "form-action 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, part) {
			t.Errorf("%q missing from %q", part, csp)
		}
	}
	if strings.Contains(csp, "unsafe") {
		t.Errorf("csp allows unsafe: %q", csp)
	}
	if _, hdr, _ := call(h, "GET", "/app/assets/index-abc123.js"); hdr.Get("Content-Security-Policy") != "" {
		t.Error("only html carries the policy")
	}
}

func TestRoutesOutsideTheAppAreNotServed(t *testing.T) {
	_, h := site(t)
	for _, uri := range []string{"/", "/api/v1/me", "/application", "/index.html"} {
		if code, _, _ := call(h, "GET", uri); code != 404 {
			t.Errorf("%s: %d", uri, code)
		}
	}
}

func TestLoadingFailsLoudlyForAMissingDirectoryOrShell(t *testing.T) {
	if _, err := webassets.Load("/definitely/not/here"); !errors.Is(err, webassets.ErrUnreadable) {
		t.Errorf("missing dir: %v", err)
	}
	if _, err := webassets.Load(t.TempDir()); !errors.Is(err, webassets.ErrNoShell) {
		t.Errorf("no shell: %v", err)
	}
}

func TestLoadingRefusesAnOversizedSiteOrTooManyFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "index.html", index)
	must(t, os.WriteFile(filepath.Join(dir, "big.js"), make([]byte, 9<<20), 0o644))
	if _, err := webassets.Load(dir); !errors.Is(err, webassets.ErrTooLarge) {
		t.Errorf("big: %v", err)
	}
	many := t.TempDir()
	write(t, many, "index.html", index)
	for i := 0; i < 500; i++ {
		write(t, many, "f"+strings.Repeat("x", 1)+string(rune('a'+i%26))+string(rune('a'+i/26%26))+string(rune('a'+i/676))+".js", "1")
	}
	if _, err := webassets.Load(many); !errors.Is(err, webassets.ErrTooLarge) {
		t.Errorf("many: %v", err)
	}
}

func TestLoadingIgnoresSymlinksSoALinkCannotExposeOtherFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "index.html", index)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	must(t, os.WriteFile(secret, []byte("secret"), 0o600))
	must(t, os.Symlink(secret, filepath.Join(dir, "leak.txt")))
	s, err := webassets.Load(dir)
	must(t, err)
	code, _, body := call(s.Handler(), "GET", "/app/leak.txt")
	if code != 404 || strings.Contains(body, "secret") {
		t.Errorf("%d %q", code, body)
	}
}
