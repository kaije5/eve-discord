package httpserver_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

func get(h http.Handler, method, path string) (int, http.Header, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	b, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, rec.Header(), string(b)
}

func TestHealthzIsLivenessOnlyAndChecksNoDependency(t *testing.T) {
	var probed atomic.Bool
	h := httpserver.New(httpserver.Ops{Probes: []httpserver.Probe{{Name: "postgres", Check: func(context.Context) error {
		probed.Store(true)
		return errors.New("down")
	}}}})
	code, _, body := get(h, "GET", "/healthz")
	if code != 200 || body != "ok" || probed.Load() {
		t.Fatalf("%d %q probed=%v", code, body, probed.Load())
	}
}

func TestUnknownPathIs404(t *testing.T) {
	if code, _, _ := get(httpserver.New(httpserver.Ops{}), "GET", "/nope"); code != 404 {
		t.Fatal(code)
	}
}

func TestReadyzReportsFailureNamesOnlyThenRecoversWithoutRestart(t *testing.T) {
	var down atomic.Bool
	failing := func(context.Context) error {
		if down.Load() {
			return errors.New("secret detail postgres://user:pw@host")
		}
		return nil
	}
	h := httpserver.New(httpserver.Ops{Timeout: time.Second, Probes: []httpserver.Probe{
		{Name: "postgres", Check: failing}, {Name: "redis", Check: func(context.Context) error { return nil }},
	}})
	if code, _, body := get(h, "GET", "/readyz"); code != 200 || body != "ready" {
		t.Fatalf("up: %d %q", code, body)
	}
	down.Store(true)
	code, _, body := get(h, "GET", "/readyz")
	if code != 503 || body != "not ready: postgres" || strings.Contains(body, "secret") {
		t.Fatalf("down: %d %q", code, body)
	}
	down.Store(false)
	if code, _, _ := get(h, "GET", "/readyz"); code != 200 {
		t.Fatalf("recovered: %d", code)
	}
}

func TestAHangingProbeTimesOutAsNotReady(t *testing.T) {
	h := httpserver.New(httpserver.Ops{Timeout: 20 * time.Millisecond, Probes: []httpserver.Probe{
		{Name: "redis", Check: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
	}})
	if code, _, body := get(h, "GET", "/readyz"); code != 503 || body != "not ready: redis" {
		t.Fatalf("%d %q", code, body)
	}
}

func TestMetricsServesPrometheusText(t *testing.T) {
	h := httpserver.New(httpserver.Ops{Metrics: func(context.Context) string { return "up 1\n" }})
	code, hdr, body := get(h, "GET", "/metrics")
	if code != 200 || body != "up 1\n" || hdr.Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("%d %q %v", code, body, hdr)
	}
}

func TestMountedRoutesAreServedAndReservedPathsCannotBeShadowed(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("mounted")) })
	h := httpserver.New(httpserver.Ops{}, httpserver.Mount{Pattern: "GET /auth/callback", Handler: ok})
	if code, _, body := get(h, "GET", "/auth/callback"); code != 200 || body != "mounted" {
		t.Fatalf("%d %q", code, body)
	}
	for _, reserved := range httpserver.ReservedPaths {
		if err := httpserver.CheckNotReserved(reserved); err == nil {
			t.Errorf("%s may be mounted", reserved)
		}
	}
	if err := httpserver.CheckNotReserved("/auth/callback"); err != nil {
		t.Fatal(err)
	}
}

func TestAPIFallbackAnswersAJSONNotFoundThatIsNotCached(t *testing.T) {
	h := httpserver.New(httpserver.Ops{}, httpserver.APIFallback())
	code, hdr, body := get(h, "GET", "/api/v1/unknown")
	if code != 404 || body != `{"error":{"code":"not_found"}}` || hdr.Get("Cache-Control") != "no-store" ||
		hdr.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %q %v", code, body, hdr)
	}
}

type fakeAuth struct{ d httpserver.Decision }

func (f fakeAuth) Authorize(*http.Request) httpserver.Decision { return f.d }

func TestMonitoringNeedsAnAuthorizerForEveryRoute(t *testing.T) {
	reads := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("overview:" + r.PathValue("route")))
	})
	cases := []struct {
		d            httpserver.Decision
		method, path string
		code         int
		body         string
	}{
		{httpserver.Allowed, "GET", "/api/v1/monitoring/overview", 200, "overview:overview"},
		{httpserver.Unauthenticated, "GET", "/api/v1/monitoring/overview", 401, `{"error":{"code":"unauthenticated"}}`},
		{httpserver.Denied, "GET", "/api/v1/monitoring/overview", 403, `{"error":{"code":"forbidden"}}`},
		{httpserver.Allowed, "POST", "/api/v1/monitoring/overview", 405, `{"error":{"code":"method_not_allowed"}}`},
		{httpserver.Allowed, "GET", "/api/v1/monitoring/other", 404, `{"error":{"code":"not_found"}}`},
		{httpserver.Allowed, "GET", "/api/v1/monitoring", 404, `{"error":{"code":"not_found"}}`},
	}
	for _, c := range cases {
		h := httpserver.New(httpserver.Ops{}, httpserver.Monitoring(fakeAuth{c.d}, reads))
		code, hdr, body := get(h, c.method, c.path)
		if code != c.code || body != c.body || hdr.Get("Cache-Control") != "no-store" {
			t.Errorf("%v %s %s: %d %q %v", c.d, c.method, c.path, code, body, hdr)
		}
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func fetch(addr, path string) (int, string, error) {
	resp, err := http.Get("http://" + addr + path)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

func TestServeAnswersOverARealSocketThenStopsWhenCancelled(t *testing.T) {
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- httpserver.Serve(ctx, ln, httpserver.New(httpserver.Ops{}), time.Second) }()
	if code, body, err := fetch(ln.Addr().String(), "/healthz"); err != nil || code != 200 || body != "ok" {
		t.Fatalf("%d %q %v", code, body, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
	if _, _, err := fetch(ln.Addr().String(), "/healthz"); err == nil {
		t.Fatal("still accepting connections")
	}
}

func TestCancelBeforeServeReturnsNilImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := httpserver.Serve(ctx, listen(t), httpserver.New(httpserver.Ops{}), time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestAnInFlightRequestCompletesDuringShutdown(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = w.Write([]byte("finished"))
	})
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- httpserver.Serve(ctx, ln, httpserver.New(httpserver.Ops{}, httpserver.Mount{Pattern: "GET /slow", Handler: slow}), 5*time.Second)
	}()
	result := make(chan string, 1)
	go func() { _, body, _ := fetch(ln.Addr().String(), "/slow"); result <- body }()
	<-started
	cancel()
	select {
	case <-done:
		t.Fatal("Serve returned while a request was running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if body := <-result; body != "finished" {
		t.Fatalf("body %q", body)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestAfterTheGraceAHangingRequestIsCancelledAndAnswered503(t *testing.T) {
	started := make(chan struct{})
	hang := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- httpserver.Serve(ctx, ln, httpserver.New(httpserver.Ops{}, httpserver.Mount{Pattern: "GET /hang", Handler: hang}), 50*time.Millisecond)
	}()
	type res struct {
		code int
		err  error
	}
	result := make(chan res, 1)
	go func() { code, _, err := fetch(ln.Addr().String(), "/hang"); result <- res{code, err} }()
	<-started
	cancel()
	select {
	case r := <-result:
		if r.err != nil || r.code != 503 {
			t.Fatalf("client saw %d %v", r.code, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hanging request was never cancelled")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestListenFailsClearlyWhenThePortIsInUse(t *testing.T) {
	ln := listen(t)
	defer ln.Close()
	if _, err := httpserver.Listen(ln.Addr().String()); err == nil || !strings.Contains(err.Error(), "bind") {
		t.Fatalf("err = %v", err)
	}
}
