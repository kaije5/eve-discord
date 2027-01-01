// Package esi is the shared client for EVE's ESI: pinned User-Agent and X-Compatibility-Date, a local
// rate budget fed by response headers, conditional requests, bounded bodies, no redirects and
// consistent multi-page reads. It sends one request per call and never retries: callers (jobs) decide,
// using the typed error and its retry-after. Bearer tokens travel as secret.Secret and never appear
// in errors or logs; response bodies never appear in errors.
package esi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
)

// MaxPages is the most pages one result may span; a larger X-Pages is a protocol error.
const MaxPages = 500

// Config is the client's settings.
type Config struct {
	// BaseURL is https://esi.evetech.net in production.
	BaseURL *url.URL
	// UserAgent names the app, version and contact; ESI may ban generic agents.
	UserAgent string
	// CompatibilityDate is the X-Compatibility-Date, YYYY-MM-DD.
	CompatibilityDate string
	Timeout           time.Duration
	// TokenReserve is how many tokens of every rate-limit group stay unused.
	TokenReserve uint32
	MaxBodyBytes int64
}

// Kind classifies a failure.
type Kind uint8

const (
	// KindRateLimited: ESI answered 429 or 420; wait RetryAfter.
	KindRateLimited Kind = iota + 1
	// KindThrottled: the local budget forbids a request now; nothing was sent.
	KindThrottled
	KindServer
	// KindUnauthorized: 401 or 403, the access token is refused or lacks the scope.
	KindUnauthorized
	KindClient
	KindTimeout
	KindTransport
	KindTooLarge
	KindProtocol
	// KindInconsistent: the pages of one result did not belong together. Nothing is kept.
	KindInconsistent
)

// Error is an ESI failure. It holds no response body and no credential.
type Error struct {
	Kind       Kind
	Status     int
	RetryAfter time.Duration
	reason     string
	cause      error
}

func (e *Error) Error() string {
	switch e.Kind {
	case KindRateLimited:
		return "ESI rate limit hit"
	case KindThrottled:
		return "ESI request deferred by the local rate budget"
	case KindServer:
		return fmt.Sprintf("ESI server error %d", e.Status)
	case KindUnauthorized:
		return fmt.Sprintf("ESI refused the access token (status %d)", e.Status)
	case KindClient:
		return fmt.Sprintf("ESI rejected the request with status %d", e.Status)
	case KindTimeout:
		return "ESI request timed out"
	case KindTransport:
		return "ESI is unreachable"
	case KindTooLarge:
		return "ESI response is larger than allowed"
	case KindInconsistent:
		return "ESI data changed while it was being fetched: " + e.reason
	default:
		return "ESI response is not usable: " + e.reason
	}
}

// Category is how the job system classifies the failure.
func (e *Error) Category() fault.Category {
	switch e.Kind {
	case KindRateLimited, KindThrottled:
		return fault.RateLimited
	case KindServer, KindTimeout, KindTransport, KindInconsistent:
		return fault.TransientInfra
	case KindUnauthorized:
		return fault.Authentication
	case KindClient:
		return fault.PermanentInfra
	default:
		return fault.UpstreamProtocol
	}
}

// Unwrap exposes the classification, and a cancelled context where that was the cause.
func (e *Error) Unwrap() []error {
	var f *fault.Error
	if e.Category() == fault.RateLimited {
		f = fault.NewRateLimited(e.RetryAfter, e.Error())
	} else {
		f = fault.New(e.Category(), e.Error())
	}
	if e.cause != nil {
		return []error{f, e.cause}
	}
	return []error{f}
}

func fail(k Kind, reason string) *Error { return &Error{Kind: k, reason: reason} }

// Response is what ESI answered. A 304 has an empty body.
type Response struct {
	Status       int
	Body         []byte
	ETag         string
	LastModified string
	// Expires is zero when the header is absent or unreadable.
	Expires clock.Millis
	// Pages is X-Pages when HasPages.
	Pages    int
	HasPages bool
}

// Client talks to ESI. It is safe for concurrent use; the rate budget is shared by every caller.
type Client struct {
	base    *url.URL
	http    *http.Client
	clk     clock.Clock
	budget  *budget
	ua      string
	compat  string
	maxBody int64
	// lastOK is the clock time of the newest successful answer; noSuccess before the first.
	lastOK atomic.Int64
}

const noSuccess = int64(-1)

// LastSuccess is when ESI last answered a request with a success (2xx) or a confirmed cached copy
// (304), or nil before the first. Failures and local throttling never move it.
func (c *Client) LastSuccess() *clock.Millis {
	v := c.lastOK.Load()
	if v == noSuccess {
		return nil
	}
	at := clock.Millis(v)
	return &at
}

// New validates the configuration and builds the client.
func New(cfg Config, clk clock.Clock) (*Client, error) {
	switch {
	case cfg.BaseURL == nil || cfg.BaseURL.Host == "" || (cfg.BaseURL.Scheme != "https" && cfg.BaseURL.Scheme != "http"):
		return nil, errors.New("esi: a base URL is required")
	case cfg.UserAgent == "" || hasControl(cfg.UserAgent):
		return nil, errors.New("esi: a User-Agent without control characters is required")
	case cfg.Timeout <= 0:
		return nil, errors.New("esi: a request timeout is required")
	case cfg.MaxBodyBytes <= 0:
		return nil, errors.New("esi: a response size limit is required")
	}
	if _, err := time.Parse("2006-01-02", cfg.CompatibilityDate); err != nil {
		return nil, errors.New("esi: the compatibility date must be YYYY-MM-DD")
	}
	base := *cfg.BaseURL
	c := &Client{
		base: &base,
		http: &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		clk:  clk, budget: newBudget(clk, cfg.TokenReserve), ua: cfg.UserAgent, compat: cfg.CompatibilityDate, maxBody: cfg.MaxBodyBytes,
	}
	c.lastOK.Store(noSuccess)
	return c, nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func (c *Client) urlFor(pathAndQuery string) (*url.URL, error) {
	if !strings.HasPrefix(pathAndQuery, "/") || strings.HasPrefix(pathAndQuery, "//") || strings.Contains(pathAndQuery, "..") ||
		strings.Contains(pathAndQuery, "://") || strings.Contains(pathAndQuery, "\\") || hasControl(pathAndQuery) {
		return nil, fail(KindProtocol, "invalid request path")
	}
	rel, err := url.Parse(pathAndQuery)
	if err != nil {
		return nil, fail(KindProtocol, "invalid request path")
	}
	u := c.base.ResolveReference(rel)
	if u.Scheme != c.base.Scheme || u.Host != c.base.Host {
		return nil, fail(KindProtocol, "invalid request path")
	}
	return u, nil
}

// Get sends one anonymous GET. group names the rate-limit group of the route (for example
// "market-order"); ifNoneMatch makes the request conditional when not empty.
func (c *Client) Get(ctx context.Context, pathAndQuery, group, ifNoneMatch string) (Response, error) {
	return c.do(ctx, pathAndQuery, group, ifNoneMatch, nil)
}

// GetAuthed is Get with a bearer token. 401 and 403 are KindUnauthorized.
func (c *Client) GetAuthed(ctx context.Context, pathAndQuery, group string, token secret.Secret) (Response, error) {
	return c.do(ctx, pathAndQuery, group, "", &token)
}

func headerUint(h http.Header, name string) (int, bool) {
	v := strings.TrimSpace(h.Get(name))
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 31)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

func (c *Client) do(ctx context.Context, pathAndQuery, group, ifNoneMatch string, bearer *secret.Secret) (Response, error) {
	u, err := c.urlFor(pathAndQuery)
	if err != nil {
		return Response{}, err
	}
	var authValue string
	if bearer != nil {
		authValue = "Bearer " + bearer.Reveal()
		if hasControl(authValue) {
			return Response{}, fail(KindProtocol, "invalid access token")
		}
	}
	if until := c.budget.acquire(group); until != 0 {
		wait := time.Duration(until-c.clk.Now()) * time.Millisecond
		if wait < time.Second {
			wait = time.Second
		}
		return Response{}, &Error{Kind: KindThrottled, RetryAfter: wait}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Response{}, fail(KindProtocol, "invalid request")
	}
	req.Header.Set("User-Agent", c.ua)
	req.Header.Set("X-Compatibility-Date", c.compat)
	req.Header.Set("Accept", "application/json")
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	if authValue != "" {
		req.Header.Set("Authorization", authValue)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Response{}, transportFailure(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	h := resp.Header
	if remaining, ok := headerUint(h, "X-Ratelimit-Remaining"); ok {
		c.budget.record(group, uint32(remaining))
	}
	remain, hasRemain := headerUint(h, "X-Esi-Error-Limit-Remain")
	reset, hasReset := headerUint(h, "X-Esi-Error-Limit-Reset")
	if hasRemain && hasReset {
		c.budget.recordErrorLimit(uint32(remain), time.Duration(reset)*time.Second)
	}
	status := resp.StatusCode
	switch {
	case status == http.StatusTooManyRequests || status == 420:
		after := 60 * time.Second
		if s, ok := headerUint(h, "Retry-After"); ok {
			after = time.Duration(s) * time.Second
		}
		until := c.clk.Now().Plus(after)
		if status == 420 {
			c.budget.blockAll(until)
		} else {
			c.budget.blockGroup(group, until)
		}
		return Response{}, &Error{Kind: KindRateLimited, Status: status, RetryAfter: after}
	case status >= 500:
		return Response{}, &Error{Kind: KindServer, Status: status}
	case status == http.StatusNotModified:
		c.lastOK.Store(int64(c.clk.Now()))
		return c.build(status, nil, h), nil
	case status >= 200 && status < 300:
		body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
		if err != nil {
			return Response{}, transportFailure(ctx, err)
		}
		if int64(len(body)) > c.maxBody {
			return Response{}, &Error{Kind: KindTooLarge}
		}
		c.lastOK.Store(int64(c.clk.Now()))
		return c.build(status, body, h), nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Response{}, &Error{Kind: KindUnauthorized, Status: status}
	default:
		return Response{}, &Error{Kind: KindClient, Status: status}
	}
}

// transportFailure classifies a failed round trip without copying the URL error, which names the
// request. A cancelled context stays visible to fault.IsCancellation.
func transportFailure(ctx context.Context, err error) *Error {
	e := &Error{Kind: KindTransport}
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		e.Kind = KindTimeout
	}
	if ctx.Err() != nil {
		e.cause = ctx.Err()
	}
	return e
}

func (c *Client) build(status int, body []byte, h http.Header) Response {
	r := Response{Status: status, Body: body, ETag: h.Get("ETag"), LastModified: h.Get("Last-Modified")}
	if t, err := http.ParseTime(h.Get("Expires")); err == nil {
		r.Expires = clock.FromTime(t)
	}
	r.Pages, r.HasPages = headerUint(h, "X-Pages")
	return r
}

// Paged is a multi-page result read as one consistent snapshot.
type Paged struct {
	// Pages are the response bodies in page order. Empty when NotModified.
	Pages [][]byte
	// LastModified is the snapshot's Last-Modified, equal on every page.
	LastModified string
	// ObservedAt is LastModified as an instant: when ESI generated the list. Zero when unreadable.
	ObservedAt clock.Millis
	// Expires is the first page's Expires.
	Expires clock.Millis
	// ETag is the first page's validator (public reads).
	ETag string
	// ETags are the validators of every page, in page order (public reads); the stored ones when
	// NotModified.
	ETags []string
	// NotModified: every stored page answered 304 to its conditional request and the page count is
	// unchanged; no body was read. Expires is then the earliest of the pages' windows.
	NotModified bool
}

func pagesOf(r Response) int {
	if r.HasPages {
		return r.Pages
	}
	return 1
}

// GetAllPages reads every page of an authenticated route. pathFor(n) is the path of page n. It
// succeeds only when every page was read and all of them share the same Last-Modified and X-Pages;
// otherwise it returns an error and no pages, so a caller can never commit a half-read or mixed
// snapshot.
func (c *Client) GetAllPages(ctx context.Context, pathFor func(page int) string, group string, token secret.Secret) (Paged, error) {
	return c.readPages(MaxPages, pathFor, nil, func(path, _ string) (Response, error) {
		return c.GetAuthed(ctx, path, group, token)
	})
}

// GetAllPagesPublic is GetAllPages for a public route, at most maxPages pages (a larger X-Pages is
// a protocol error). ifNoneMatch is the ETag of every page of the stored read, in page order (nil
// when there is none): each stored page is requested conditionally. The result is NotModified only
// when every stored page answered 304 and the page count is proven unchanged (a 304 repeats
// X-Pages and it equals the stored count). Anything else (a page that answered 200, a changed or
// unproven page count, a stored page without an ETag) reads the whole market again, every page
// unconditionally, and returns it as one consistent snapshot; a failure on any page is an error
// and returns no pages, so a 304 on one page can never hide a change on another.
func (c *Client) GetAllPagesPublic(ctx context.Context, pathFor func(page int) string, group string, ifNoneMatch []string, maxPages int) (Paged, error) {
	return c.readPages(min(maxPages, MaxPages), pathFor, ifNoneMatch, func(path, validator string) (Response, error) {
		return c.Get(ctx, path, group, validator)
	})
}

func (c *Client) readPages(maxPages int, pathFor func(int) string, prev []string, get func(path, validator string) (Response, error)) (Paged, error) {
	seed, confirmed, err := confirmStored(pathFor, prev, get)
	if err != nil {
		return Paged{}, err
	}
	if confirmed != nil {
		return *confirmed, nil
	}
	first, ok := seed[1]
	if !ok {
		if first, err = get(pathFor(1), ""); err != nil {
			return Paged{}, err
		}
	}
	pages := pagesOf(first)
	if pages < 1 || pages > maxPages {
		return Paged{}, fail(KindProtocol, "unexpected number of pages")
	}
	out := Paged{Pages: [][]byte{first.Body}, LastModified: first.LastModified, Expires: first.Expires, ETag: first.ETag, ETags: []string{first.ETag}}
	for p := 2; p <= pages; p++ {
		next, ok := seed[p]
		if !ok {
			var err error
			if next, err = get(pathFor(p), ""); err != nil {
				return Paged{}, err
			}
		}
		if next.LastModified != first.LastModified {
			return Paged{}, fail(KindInconsistent, "Last-Modified changed between pages")
		}
		if pagesOf(next) != pages {
			return Paged{}, fail(KindInconsistent, "X-Pages changed between pages")
		}
		out.Pages = append(out.Pages, next.Body)
		out.ETags = append(out.ETags, next.ETag)
	}
	if t, err := http.ParseTime(first.LastModified); err == nil {
		out.ObservedAt = clock.FromTime(t)
	}
	return out, nil
}

// confirmStored asks for every stored page conditionally. It returns a NotModified result only when
// all of them answered 304 and the page count is proven equal. Otherwise it returns nil and the
// 200 answers it already holds (reusable bodies, by page), and the caller reads the rest.
func confirmStored(pathFor func(int) string, prev []string, get func(path, validator string) (Response, error)) (map[int]Response, *Paged, error) {
	if len(prev) == 0 {
		return nil, nil, nil
	}
	n := len(prev)
	var expires clock.Millis
	for p := 1; p <= n; p++ {
		if prev[p-1] == "" {
			return nil, nil, nil // no validator: this page cannot be confirmed
		}
		r, err := get(pathFor(p), prev[p-1])
		if err != nil {
			return nil, nil, err
		}
		if r.Status != http.StatusNotModified {
			return map[int]Response{p: r}, nil, nil
		}
		// A 304 must repeat X-Pages and it must equal the stored count: without it nothing proves
		// the market did not grow or shrink, and page 1 confirms nothing about page n+1.
		if !r.HasPages || r.Pages != n {
			return nil, nil, nil
		}
		if r.Expires != 0 && (expires == 0 || r.Expires < expires) {
			expires = r.Expires
		}
	}
	return nil, &Paged{NotModified: true, Expires: expires, ETag: prev[0], ETags: append([]string(nil), prev...)}, nil
}
