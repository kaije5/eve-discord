package esi_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	lm0 = "Tue, 15 Dec 2026 14:34:22 GMT"
	t0  = clock.Millis(1_800_000_000_000)
)

type rig struct {
	srv *httptest.Server
	c   *esi.Client
	clk *clock.Manual
	mu  sync.Mutex
	// seen are the requests the server received.
	seen []*http.Request
}

func newRig(t *testing.T, reserve uint32, maxBody int64, h http.HandlerFunc) *rig {
	t.Helper()
	r := &rig{clk: clock.NewManual(t0)}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.seen = append(r.seen, req.Clone(req.Context()))
		r.mu.Unlock()
		h(w, req)
	}))
	t.Cleanup(r.srv.Close)
	base, _ := url.Parse(r.srv.URL)
	c, err := esi.New(esi.Config{BaseURL: base, UserAgent: "eve-companion-test/0.1", CompatibilityDate: "2026-12-01",
		Timeout: 5 * time.Second, TokenReserve: reserve, MaxBodyBytes: maxBody}, r.clk)
	if err != nil {
		t.Fatal(err)
	}
	r.c = c
	return r
}

func (r *rig) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

func ok(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

func TestRequestsCarryTheAgentAndCompatibilityDateAndNeverFollowRedirects(t *testing.T) {
	r := newRig(t, 0, 1<<20, ok("[]"))
	resp, err := r.c.Get(context.Background(), "/x", "g", "")
	if err != nil || resp.Status != 200 || string(resp.Body) != "[]" {
		t.Fatalf("%+v %v", resp, err)
	}
	got := r.seen[0]
	if got.Header.Get("User-Agent") != "eve-companion-test/0.1" || got.Header.Get("X-Compatibility-Date") != "2026-12-01" {
		t.Fatalf("headers %v", got.Header)
	}
	if got.Header.Get("Authorization") != "" {
		t.Fatal("anonymous request carried credentials")
	}
	other := newRig(t, 0, 1<<20, ok("secret"))
	redirecting := newRig(t, 0, 1<<20, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, other.srv.URL+"/x", http.StatusFound)
	})
	if _, err := redirecting.c.Get(context.Background(), "/x", "g", ""); err == nil {
		t.Fatal("a redirect was accepted")
	}
	if other.count() != 0 {
		t.Fatal("a redirect was followed")
	}
}

func TestAuthedRequestsSendTheBearerTokenAndNeverLeakItInErrors(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	_, err := r.c.GetAuthed(context.Background(), "/characters/1/assets", "assets", secret.New("tok-123"))
	if r.seen[0].Header.Get("Authorization") != "Bearer tok-123" {
		t.Fatalf("%v", r.seen[0].Header)
	}
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindUnauthorized || fault.CategoryOf(err) != fault.Authentication {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "tok-123") || strings.Contains(fmt.Sprintf("%+v %#v", e, e), "tok-123") {
		t.Fatal("token leaked")
	}
}

func TestACredentialThatCannotBeAHeaderValueIsRefusedBeforeTheNetwork(t *testing.T) {
	r := newRig(t, 0, 1<<20, ok("[]"))
	_, err := r.c.GetAuthed(context.Background(), "/x", "g", secret.New("leak-me\r\nX: y"))
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindProtocol || r.count() != 0 {
		t.Fatalf("%v %d", err, r.count())
	}
	if strings.Contains(err.Error(), "leak-me") {
		t.Fatalf("credential in error: %v", err)
	}
}

func TestCacheValidatorsAndPageCountAreReturned(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Last-Modified", lm0)
		w.Header().Set("Expires", "Tue, 15 Dec 2026 14:39:22 GMT")
		w.Header().Set("X-Pages", "3")
		_, _ = w.Write([]byte("[]"))
	})
	resp, err := r.c.Get(context.Background(), "/x", "g", "")
	if err != nil {
		t.Fatal(err)
	}
	if resp.ETag != `"abc"` || resp.LastModified != lm0 || resp.Pages != 3 || resp.Expires != clock.Millis(1_797_345_562_000) {
		t.Fatalf("%+v", resp)
	}
}

func TestConditionalRequestsReturnNotModifiedWithoutABody(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("If-None-Match") == `"abc"` {
			w.Header().Set("ETag", `"abc"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write([]byte("[]"))
	})
	resp, err := r.c.Get(context.Background(), "/x", "g", `"abc"`)
	if err != nil || resp.Status != 304 || len(resp.Body) != 0 || resp.ETag != `"abc"` {
		t.Fatalf("%+v %v", resp, err)
	}
}

func TestLastSuccessFollowsTheClockAndIgnoresFailures(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/gone":
			w.WriteHeader(http.StatusNotFound)
		case "/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/same":
			w.WriteHeader(http.StatusNotModified)
		default:
			_, _ = w.Write([]byte("[]"))
		}
	})
	if r.c.LastSuccess() != nil {
		t.Fatal("no request has succeeded yet")
	}
	for _, path := range []string{"/gone", "/busy"} {
		if _, err := r.c.Get(context.Background(), path, "g", ""); err == nil {
			t.Fatalf("%s must fail", path)
		}
	}
	if r.c.LastSuccess() != nil {
		t.Fatal("a failure is not a success")
	}
	if _, err := r.c.Get(context.Background(), "/ok", "g", ""); err != nil {
		t.Fatal(err)
	}
	if got := r.c.LastSuccess(); got == nil || *got != t0 {
		t.Fatalf("%v", got)
	}
	r.clk.Advance(90 * time.Second)
	if _, err := r.c.Get(context.Background(), "/same", "g", `"abc"`); err != nil {
		t.Fatal(err)
	}
	if got := r.c.LastSuccess(); got == nil || *got != t0+90_000 {
		t.Fatalf("a confirmed copy counts: %v", got)
	}
	r.clk.Advance(time.Minute)
	_, _ = r.c.Get(context.Background(), "/gone", "g", "")
	if got := r.c.LastSuccess(); *got != t0+90_000 {
		t.Fatalf("a later failure must not move it: %v", *got)
	}
}

func TestFailuresAreTypedAndBodiesNeverAppearInErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		kind   esi.Kind
		cat    fault.Category
	}{
		{500, esi.KindServer, fault.TransientInfra},
		{503, esi.KindServer, fault.TransientInfra},
		{404, esi.KindClient, fault.PermanentInfra},
		{400, esi.KindClient, fault.PermanentInfra},
		{401, esi.KindUnauthorized, fault.Authentication},
		{403, esi.KindUnauthorized, fault.Authentication},
	} {
		r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte("internal detail 4242"))
		})
		_, err := r.c.Get(context.Background(), "/x", "g", "")
		var e *esi.Error
		if !errors.As(err, &e) || e.Kind != c.kind || e.Status != c.status || fault.CategoryOf(err) != c.cat {
			t.Fatalf("%d: %v", c.status, err)
		}
		if strings.Contains(err.Error(), "4242") {
			t.Fatalf("%d: body leaked: %v", c.status, err)
		}
	}
}

func TestOversizedBodiesAndSlowServersAreRefused(t *testing.T) {
	r := newRig(t, 0, 100, ok(strings.Repeat("x", 500)))
	_, err := r.c.Get(context.Background(), "/x", "g", "")
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindTooLarge || fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("%v", err)
	}
	slow := newRig(t, 0, 1<<20, func(_ http.ResponseWriter, req *http.Request) { <-req.Context().Done() })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := slow.c.Get(ctx, "/x", "g", ""); err == nil || !errors.As(err, &e) || (e.Kind != esi.KindTimeout && e.Kind != esi.KindTransport) {
		t.Fatalf("%v", err)
	}
}

func TestPathsMustStayOnTheConfiguredHost(t *testing.T) {
	r := newRig(t, 0, 1<<20, ok("[]"))
	for _, bad := range []string{"http://evil.example/x", "//evil.example/x", "/a/../b", "x", "/a\\b", ""} {
		_, err := r.c.Get(context.Background(), bad, "g", "")
		var e *esi.Error
		if !errors.As(err, &e) || e.Kind != esi.KindProtocol {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if r.count() != 0 {
		t.Fatal("a bad path reached the network")
	}
}

func TestTooManyRequestsBlocksTheGroupUntilRetryAfterAndOtherGroupsStillGo(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := r.c.Get(context.Background(), "/x", "market-order", "")
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindRateLimited || e.RetryAfter != 30*time.Second || fault.CategoryOf(err) != fault.RateLimited {
		t.Fatalf("%v", err)
	}
	if got := fault.RetryOf(err); got.Class != fault.ClassRateLimit || got.After != 30*time.Second {
		t.Fatalf("retry-after not carried to the job system: %+v", got)
	}
	// Blocked locally: no second request is sent.
	_, err = r.c.Get(context.Background(), "/x", "market-order", "")
	if !errors.As(err, &e) || e.Kind != esi.KindThrottled || r.count() != 1 {
		t.Fatalf("%v, %d requests", err, r.count())
	}
	if _, err = r.c.Get(context.Background(), "/x", "other", ""); !errors.As(err, &e) || e.Kind != esi.KindRateLimited {
		t.Fatalf("another group should reach ESI: %v", err)
	}
	r.clk.Advance(31 * time.Second)
	if _, err := r.c.Get(context.Background(), "/x", "market-order", ""); !errors.As(err, &e) || e.Kind != esi.KindRateLimited {
		t.Fatalf("the block must end with the retry-after: %v", err)
	}
}

func TestErrorLimit420BlocksEveryGroupWithoutAnyRequest(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "20")
		w.WriteHeader(420)
	})
	_, _ = r.c.Get(context.Background(), "/x", "a", "")
	_, err := r.c.Get(context.Background(), "/x", "b", "")
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindThrottled || r.count() != 1 {
		t.Fatalf("%v %d", err, r.count())
	}
}

func TestBudgetBelowTheReserveDefersWithoutARequest(t *testing.T) {
	r := newRig(t, 600, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Ratelimit-Remaining", "500")
		_, _ = w.Write([]byte("[]"))
	})
	if _, err := r.c.Get(context.Background(), "/x", "market-order", ""); err != nil {
		t.Fatal(err)
	}
	_, err := r.c.Get(context.Background(), "/x", "market-order", "")
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindThrottled || e.RetryAfter <= 0 || r.count() != 1 {
		t.Fatalf("%v %d", err, r.count())
	}
}

func TestALowErrorLimitBlocksEveryGroupUntilItResets(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-ESI-Error-Limit-Remain", "5")
		w.Header().Set("X-ESI-Error-Limit-Reset", "20")
		_, _ = w.Write([]byte("[]"))
	})
	if _, err := r.c.Get(context.Background(), "/x", "a", ""); err != nil {
		t.Fatal(err)
	}
	var e *esi.Error
	if _, err := r.c.Get(context.Background(), "/x", "b", ""); !errors.As(err, &e) || e.Kind != esi.KindThrottled {
		t.Fatalf("%v", err)
	}
	r.clk.Advance(21 * time.Second)
	if _, err := r.c.Get(context.Background(), "/x", "b", ""); err != nil {
		t.Fatalf("still blocked after the reset: %v", err)
	}
}

func TestMarketHistoryIsLimitedToOneHundredRequestsAMinute(t *testing.T) {
	r := newRig(t, 0, 1<<20, ok("[]"))
	for i := 0; i < 100; i++ {
		if _, err := r.c.Get(context.Background(), "/h", "market-history", ""); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	var e *esi.Error
	if _, err := r.c.Get(context.Background(), "/h", "market-history", ""); !errors.As(err, &e) || e.Kind != esi.KindThrottled {
		t.Fatalf("the 101st request must wait: %v", err)
	}
	if r.count() != 100 {
		t.Fatalf("%d requests", r.count())
	}
	r.clk.Advance(61 * time.Second)
	if _, err := r.c.Get(context.Background(), "/h", "market-history", ""); err != nil {
		t.Fatalf("the window did not slide: %v", err)
	}
}

// pagedServer serves one-element arrays; lm, xpages and fail decide the headers and failures per page.
func pagedServer(t *testing.T, lm func(page int) string, xpages func(page int) int, fail func(page int) int) *rig {
	t.Helper()
	return newRig(t, 0, 1<<20, func(w http.ResponseWriter, req *http.Request) {
		p, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if status := fail(p); status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Last-Modified", lm(p))
		w.Header().Set("Expires", "Tue, 15 Dec 2026 14:39:22 GMT")
		w.Header().Set("X-Pages", strconv.Itoa(xpages(p)))
		_, _ = fmt.Fprintf(w, `[{"page":%d}]`, p)
	})
}

func pathFor(p int) string { return "/characters/1/assets?page=" + strconv.Itoa(p) }

func never(int) int { return 0 }

func TestAPagedReadReturnsEveryPageInOrderWithOneSnapshotTime(t *testing.T) {
	r := pagedServer(t, func(int) string { return lm0 }, func(int) int { return 3 }, never)
	got, err := r.c.GetAllPages(context.Background(), pathFor, "assets", secret.New("t"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Pages) != 3 || string(got.Pages[0]) != `[{"page":1}]` || string(got.Pages[2]) != `[{"page":3}]` {
		t.Fatalf("%q", got.Pages)
	}
	if got.LastModified != lm0 || got.ObservedAt != clock.Millis(1_797_345_262_000) || got.Expires == 0 {
		t.Fatalf("%+v", got)
	}
}

func TestASnapshotThatChangesBetweenPagesIsRejectedAndNothingPartialIsReturned(t *testing.T) {
	r := pagedServer(t, func(p int) string {
		if p == 3 {
			return "Tue, 15 Dec 2026 14:40:00 GMT"
		}
		return lm0
	}, func(int) int { return 3 }, never)
	got, err := r.c.GetAllPages(context.Background(), pathFor, "assets", secret.New("t"))
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindInconsistent || fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
	if len(got.Pages) != 0 || got.LastModified != "" {
		t.Fatalf("partial data returned: %+v", got)
	}
}

func TestAPageCountThatChangesBetweenPagesIsRejected(t *testing.T) {
	r := pagedServer(t, func(int) string { return lm0 }, func(p int) int { return 1 + p }, never)
	_, err := r.c.GetAllPages(context.Background(), pathFor, "assets", secret.New("t"))
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindInconsistent {
		t.Fatalf("%v", err)
	}
}

func TestAFailedFinalPageFailsTheWholeFetch(t *testing.T) {
	r := pagedServer(t, func(int) string { return lm0 }, func(int) int { return 3 }, func(p int) int {
		if p == 3 {
			return 503
		}
		return 0
	})
	got, err := r.c.GetAllPages(context.Background(), pathFor, "assets", secret.New("t"))
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindServer {
		t.Fatalf("%v", err)
	}
	if len(got.Pages) != 0 {
		t.Fatal("the pages read before the failure were returned as a result")
	}
	if r.count() != 3 {
		t.Fatalf("%d requests", r.count())
	}
}

func TestAnImplausiblePageCountIsAProtocolErrorBeforeAnyFurtherRequest(t *testing.T) {
	for _, pages := range []int{0, 501} {
		r := pagedServer(t, func(int) string { return lm0 }, func(int) int { return pages }, never)
		_, err := r.c.GetAllPages(context.Background(), pathFor, "assets", secret.New("t"))
		var e *esi.Error
		if !errors.As(err, &e) || e.Kind != esi.KindProtocol || r.count() != 1 {
			t.Fatalf("pages %d: %v (%d requests)", pages, err, r.count())
		}
	}
}

func TestAMissingPageHeaderMeansOnePage(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified", lm0)
		_, _ = w.Write([]byte("[]"))
	})
	got, err := r.c.GetAllPages(context.Background(), pathFor, "assets", secret.New("t"))
	if err != nil || len(got.Pages) != 1 || r.count() != 1 {
		t.Fatalf("%+v %v %d", got, err, r.count())
	}
}

func TestConfigurationIsValidated(t *testing.T) {
	base, _ := url.Parse("https://esi.example.test")
	for name, cfg := range map[string]esi.Config{
		"no agent":         {BaseURL: base, CompatibilityDate: "2026-12-01", Timeout: time.Second, MaxBodyBytes: 1},
		"no date":          {BaseURL: base, UserAgent: "a", Timeout: time.Second, MaxBodyBytes: 1},
		"bad date":         {BaseURL: base, UserAgent: "a", CompatibilityDate: "yesterday", Timeout: time.Second, MaxBodyBytes: 1},
		"no base":          {UserAgent: "a", CompatibilityDate: "2026-12-01", Timeout: time.Second, MaxBodyBytes: 1},
		"no timeout":       {BaseURL: base, UserAgent: "a", CompatibilityDate: "2026-12-01", MaxBodyBytes: 1},
		"no body limit":    {BaseURL: base, UserAgent: "a", CompatibilityDate: "2026-12-01", Timeout: time.Second},
		"header injection": {BaseURL: base, UserAgent: "a\r\nX: y", CompatibilityDate: "2026-12-01", Timeout: time.Second, MaxBodyBytes: 1},
	} {
		if _, err := esi.New(cfg, clock.NewManual(t0)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestAPublicPagedReadWithOnlyAPageOneValidatorSendsItOnPageOneAndReturnsEveryETag(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, req *http.Request) {
		p, _ := strconv.Atoi(req.URL.Query().Get("page"))
		w.Header().Set("Last-Modified", lm0)
		w.Header().Set("ETag", `"book-1"`)
		w.Header().Set("X-Pages", "3")
		_, _ = fmt.Fprintf(w, `[{"page":%d}]`, p)
	})
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", []string{`"old"`}, 50)
	if err != nil {
		t.Fatal(err)
	}
	if got.NotModified || len(got.Pages) != 3 || got.ETag != `"book-1"` || len(got.ETags) != 3 || got.ETags[2] != `"book-1"` || got.LastModified != lm0 || got.ObservedAt != clock.Millis(1_797_345_262_000) {
		t.Fatalf("%+v", got)
	}
	for i, req := range r.seen {
		want := ""
		if i == 0 {
			want = `"old"`
		}
		if req.Header.Get("If-None-Match") != want || req.Header.Get("Authorization") != "" {
			t.Fatalf("request %d: If-None-Match %q Authorization %q", i, req.Header.Get("If-None-Match"), req.Header.Get("Authorization"))
		}
	}
}

func TestAPublicPagedReadOfOnePageThatGets304ConfirmsWithTheNewWindow(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Expires", "Tue, 15 Dec 2026 14:39:22 GMT")
		w.Header().Set("X-Pages", "1")
		w.WriteHeader(http.StatusNotModified)
	})
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", []string{`"old"`}, 50)
	if err != nil || !got.NotModified || len(got.Pages) != 0 || got.Expires == 0 || r.count() != 1 {
		t.Fatalf("%+v %v %d", got, err, r.count())
	}
}

func TestAPublicPagedReadRefusesMorePagesThanTheCallerAllows(t *testing.T) {
	r := pagedServer(t, func(int) string { return lm0 }, func(int) int { return 51 }, never)
	_, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", nil, 50)
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindProtocol || r.count() != 1 {
		t.Fatalf("%v (%d requests)", err, r.count())
	}
}

func TestAPublicPagedReadRejectsAChangedSnapshotAndAFailedPage(t *testing.T) {
	r := pagedServer(t, func(p int) string {
		if p == 2 {
			return "Tue, 15 Dec 2026 14:40:00 GMT"
		}
		return lm0
	}, func(int) int { return 2 }, never)
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", nil, 50)
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindInconsistent || len(got.Pages) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	r = pagedServer(t, func(int) string { return lm0 }, func(int) int { return 2 }, func(p int) int {
		if p == 2 {
			return 503
		}
		return 0
	})
	if _, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", nil, 50); !errors.As(err, &e) || e.Kind != esi.KindServer {
		t.Fatalf("%v", err)
	}
}

// ---- conditional reads of every page (ADR 0048 amendment)

// book is a controllable multi-page public market: each page has a version; a request that carries
// the page's current ETag gets a 304. xpagesOn304 says whether a 304 repeats X-Pages.
type book struct {
	pages       int
	version     map[int]int // page -> version; absent means 1
	lm          string
	xpagesOn304 bool
	status      map[int]int // page -> forced status for a request (503, 429 ...)
}

func (b *book) etag(p int) string { return fmt.Sprintf(`"p%d-v%d"`, p, max(b.version[p], 1)) }

func (b *book) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		p, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if st := b.status[p]; st != 0 {
			w.WriteHeader(st)
			return
		}
		w.Header().Set("Expires", "Tue, 15 Dec 2026 14:39:22 GMT")
		w.Header().Set("ETag", b.etag(p))
		if req.Header.Get("If-None-Match") == b.etag(p) {
			if b.xpagesOn304 {
				w.Header().Set("X-Pages", strconv.Itoa(b.pages))
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Last-Modified", b.lm)
		w.Header().Set("X-Pages", strconv.Itoa(b.pages))
		_, _ = fmt.Fprintf(w, `[{"page":%d}]`, p)
	}
}

func etagsOf(b *book, n int) []string {
	out := make([]string, n)
	for p := 1; p <= n; p++ {
		out[p-1] = b.etag(p)
	}
	return out
}

// requests prints what the server saw as "page/validator" (validator "-" when none).
func requests(r *rig) []string {
	var out []string
	for _, q := range r.seen {
		v := q.Header.Get("If-None-Match")
		if v == "" {
			v = "-"
		}
		out = append(out, q.URL.Query().Get("page")+"/"+v)
	}
	return out
}

func TestEveryPageOfAStoredMarketIsConditionalAndAll304IsNotModified(t *testing.T) {
	b := &book{pages: 3, lm: lm0, xpagesOn304: true}
	r := newRig(t, 0, 1<<20, b.handler())
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", etagsOf(b, 3), 50)
	if err != nil || !got.NotModified || len(got.Pages) != 0 || got.Expires == 0 || len(got.ETags) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	want := []string{`1/"p1-v1"`, `2/"p2-v1"`, `3/"p3-v1"`}
	if fmt.Sprint(requests(r)) != fmt.Sprint(want) {
		t.Fatalf("requests %v, want %v", requests(r), want)
	}
}

func TestAChangeOnALaterPageIsNeverHiddenByAPageOne304(t *testing.T) {
	b := &book{pages: 3, lm: lm0, xpagesOn304: true, version: map[int]int{}}
	prev := etagsOf(b, 3)
	b.version[2] = 2
	r := newRig(t, 0, 1<<20, b.handler())
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", prev, 50)
	if err != nil || got.NotModified || len(got.Pages) != 3 || len(got.ETags) != 3 || got.ETags[1] != `"p2-v2"` || got.ETags[0] != `"p1-v1"` {
		t.Fatalf("%+v %v", got, err)
	}
	for i, body := range got.Pages {
		if string(body) != fmt.Sprintf(`[{"page":%d}]`, i+1) {
			t.Fatalf("page %d body %s", i+1, body)
		}
	}
	// page 1 and 2 conditional; page 1 again unconditionally (its 304 had no body); page 2 is reused;
	// page 3 is read unconditionally.
	want := []string{`1/"p1-v1"`, `2/"p2-v1"`, `1/-`, `3/-`}
	if fmt.Sprint(requests(r)) != fmt.Sprint(want) {
		t.Fatalf("requests %v, want %v", requests(r), want)
	}
}

func TestAPageOne200RereadsTheRestUnconditionally(t *testing.T) {
	b := &book{pages: 2, lm: lm0, xpagesOn304: true, version: map[int]int{}}
	prev := etagsOf(b, 2)
	b.version[1] = 2
	r := newRig(t, 0, 1<<20, b.handler())
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", prev, 50)
	if err != nil || got.NotModified || len(got.Pages) != 2 || got.ETag != `"p1-v2"` {
		t.Fatalf("%+v %v", got, err)
	}
	if want := []string{`1/"p1-v1"`, `2/-`}; fmt.Sprint(requests(r)) != fmt.Sprint(want) {
		t.Fatalf("requests %v, want %v", requests(r), want)
	}
}

func TestAChangedPageCountIsANewObservationNeverAConfirmation(t *testing.T) {
	for name, tc := range map[string]struct{ stored, now int }{"grows": {2, 3}, "shrinks": {3, 2}, "to one": {2, 1}, "from one": {1, 2}} {
		b := &book{pages: tc.now, lm: lm0, xpagesOn304: true}
		prev := etagsOf(b, tc.stored) // every stored page's ETag still matches: only the count moved
		r := newRig(t, 0, 1<<20, b.handler())
		got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", prev, 50)
		if err != nil || got.NotModified || len(got.Pages) != tc.now || len(got.ETags) != tc.now {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
	}
}

func TestA304WithoutXPagesDoesNotProveTheCountSoTheMarketIsReadInFull(t *testing.T) {
	b := &book{pages: 2, lm: lm0}
	r := newRig(t, 0, 1<<20, b.handler())
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", etagsOf(b, 2), 50)
	if err != nil || got.NotModified || len(got.Pages) != 2 || len(got.ETags) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAStoredPageWithoutAnETagCannotBeConfirmed(t *testing.T) {
	b := &book{pages: 2, lm: lm0, xpagesOn304: true}
	r := newRig(t, 0, 1<<20, b.handler())
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", []string{b.etag(1), ""}, 50)
	if err != nil || got.NotModified || len(got.Pages) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAFailedOr429PageConfirmsNothing(t *testing.T) {
	for _, status := range []int{503, 429, 404} {
		b := &book{pages: 3, lm: lm0, xpagesOn304: true, status: map[int]int{2: status}}
		r := newRig(t, 0, 1<<20, b.handler())
		got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", etagsOf(b, 3), 50)
		var e *esi.Error
		if !errors.As(err, &e) || got.NotModified || len(got.Pages) != 0 {
			t.Fatalf("status %d: %+v %v", status, got, err)
		}
	}
	// a failure after a page answered 200 is also only an error: nothing is returned.
	b := &book{pages: 3, lm: lm0, xpagesOn304: true, version: map[int]int{1: 2}, status: map[int]int{3: 503}}
	prev := []string{`"p1-v1"`, `"p2-v1"`, `"p3-v1"`}
	r := newRig(t, 0, 1<<20, b.handler())
	if got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", prev, 50); err == nil || got.NotModified || len(got.Pages) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestANotModifiedMarketWindowIsTheEarliestOfItsPages(t *testing.T) {
	r := newRig(t, 0, 1<<20, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("page") == "1" {
			w.Header().Set("Expires", "Tue, 15 Dec 2026 14:41:22 GMT")
		} else {
			w.Header().Set("Expires", "Tue, 15 Dec 2026 14:39:22 GMT")
		}
		w.Header().Set("X-Pages", "2")
		w.WriteHeader(http.StatusNotModified)
	})
	got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", []string{`"a"`, `"b"`}, 50)
	if err != nil || !got.NotModified || got.Expires != clock.Millis(1_797_345_562_000) {
		t.Fatalf("%+v %v", got, err)
	}
}

// Whatever the market does, a result may be NotModified only when every stored page answered 304,
// the count is proven and equal. Randomised over page counts, changed pages and 304 headers.
func TestNotModifiedOnlyWhenNoPageChangedAndTheCountIsProvenEqual(t *testing.T) {
	rng := rand.New(rand.NewSource(48))
	for i := 0; i < 300; i++ {
		stored := 1 + rng.Intn(5)
		now := stored
		if rng.Intn(3) == 0 {
			now = 1 + rng.Intn(6)
		}
		b := &book{pages: now, lm: lm0, xpagesOn304: rng.Intn(4) != 0, version: map[int]int{}}
		prev := etagsOf(b, stored)
		changed := false
		for p := 1; p <= stored; p++ {
			if rng.Intn(4) == 0 {
				b.version[p] = 2
				changed = true
			}
		}
		r := newRig(t, 0, 1<<20, b.handler())
		got, err := r.c.GetAllPagesPublic(context.Background(), pathFor, "market-order", prev, 50)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		wantNotModified := !changed && now == stored && b.xpagesOn304
		if got.NotModified != wantNotModified {
			t.Fatalf("case %d: stored %d now %d changed %v xpagesOn304 %v: NotModified %v", i, stored, now, changed, b.xpagesOn304, got.NotModified)
		}
		if !got.NotModified && (len(got.Pages) != now || len(got.ETags) != now) {
			t.Fatalf("case %d: a changed market must come back whole: %d pages, %d etags, want %d", i, len(got.Pages), len(got.ETags), now)
		}
		r.srv.Close()
	}
}
