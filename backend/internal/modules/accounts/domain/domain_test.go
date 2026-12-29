package domain_test

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

func TestReturnTargetsStayInsideTheApp(t *testing.T) {
	ok := []string{"/app", "/app/", "/app/today", "/app/stock/manual"}
	for _, p := range ok {
		if got := domain.SafeReturnTarget(p); got != p {
			t.Errorf("%q became %q", p, got)
		}
	}
	bad := []string{"", "/", "/application", "//evil.example/app/", "/app//x", "https://evil.example/app/", "/app/../etc", "/app/./x",
		"/app/x?next=1", "/app/x#frag", "/app/%2e%2e/x", "/app/x\r\nSet-Cookie: a=b", "/app\\x", "/app/@x", "/app/ü", "/app/" + strings.Repeat("a", 200)}
	for _, p := range bad {
		if got := domain.SafeReturnTarget(p); got != domain.DefaultReturn {
			t.Errorf("%q was accepted as %q", p, got)
		}
	}
}

func TestClientAddressNeverTrustsAClientChosenHop(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	cases := []struct {
		name, peer, xff, want string
		trusted               []netip.Prefix
	}{
		{"untrusted peer ignores the header", "203.0.113.9", "198.51.100.1", "203.0.113.9", trusted},
		{"no header", "10.0.0.5", "", "10.0.0.5", trusted},
		{"nearest untrusted hop from the right", "10.0.0.5", "1.2.3.4, 198.51.100.1, 10.0.0.9", "198.51.100.1", trusted},
		{"a forged left entry is never used", "10.0.0.5", "9.9.9.9, 198.51.100.1", "198.51.100.1", trusted},
		{"garbage falls back to the peer", "10.0.0.5", "198.51.100.1, nonsense", "10.0.0.5", trusted},
		{"all hops trusted", "10.0.0.5", "10.0.0.7, 10.0.0.8", "10.0.0.5", trusted},
		{"no trusted proxies configured", "10.0.0.5", "198.51.100.1", "10.0.0.5", nil},
		{"mapped v4 is canonical", "::ffff:10.0.0.5", "198.51.100.1", "198.51.100.1", trusted},
	}
	for _, c := range cases {
		got := domain.ClientAddress(netip.MustParseAddr(c.peer), c.xff, c.trusted)
		if got != netip.MustParseAddr(c.want) {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

func TestRateLimitKeyGroupsAnIPv6Network(t *testing.T) {
	if got := domain.RateLimitKey(netip.MustParseAddr("203.0.113.9")); got != "203.0.113.9" {
		t.Fatal(got)
	}
	a := domain.RateLimitKey(netip.MustParseAddr("2001:db8:1:2::1"))
	b := domain.RateLimitKey(netip.MustParseAddr("2001:db8:1:2:ffff::9"))
	c := domain.RateLimitKey(netip.MustParseAddr("2001:db8:1:3::1"))
	if a != b || a == c || a != "2001:db8:1:2::/64" {
		t.Fatalf("keys: %s %s %s", a, b, c)
	}
}

func TestErrorsCarryCategoryAndASafeMessage(t *testing.T) {
	cases := []struct {
		err  *domain.Error
		cat  fault.Category
		code int // http status the callback page uses
	}{
		{domain.ErrRateLimited, fault.RateLimited, 429},
		{domain.ErrInvalidOrExpiredLogin, fault.Authentication, 400},
		{domain.ErrCharacterOwnedByAnotherUser, fault.Authorization, 409},
		{domain.ErrWorkspaceMergeRefused, fault.Authorization, 409},
		{domain.ErrNeedsDiscordConfirmation, fault.Authorization, 403},
		{domain.ErrUnauthenticated, fault.Authentication, 401},
		{domain.ErrConsentRequired, fault.Validation, 400},
		{domain.ErrNotFound, fault.MissingData, 404},
	}
	for _, c := range cases {
		if c.err.Category() != c.cat {
			t.Errorf("%v: category %v", c.err, c.err.Category())
		}
		if c.err.HTTPStatus() != c.code {
			t.Errorf("%v: status %d", c.err, c.err.HTTPStatus())
		}
		msg := c.err.UserMessage()
		if msg == "" || strings.Contains(msg, "sql") || strings.Contains(msg, "redis") {
			t.Errorf("%v: unsafe message %q", c.err, msg)
		}
	}
	tooSoon := domain.TestTooSoon(1500 * time.Millisecond)
	if !strings.Contains(tooSoon.UserMessage(), "2 seconds") || tooSoon.Category() != fault.RateLimited || tooSoon.HTTPStatus() != 429 {
		t.Fatalf("too soon: %q", tooSoon.UserMessage())
	}
	if domain.TestTooSoon(0).UserMessage() == "" || !strings.Contains(domain.TestTooSoon(0).UserMessage(), "1 seconds") {
		t.Fatal("a sub-second wait reads as one second")
	}
	id := domain.Identity(fault.Authentication)
	if id.HTTPStatus() != 400 || !strings.Contains(id.UserMessage(), "did not accept") {
		t.Fatalf("identity auth: %q", id.UserMessage())
	}
	id = domain.Identity(fault.TransientInfra)
	if id.HTTPStatus() != 502 || !strings.Contains(id.UserMessage(), "not available") {
		t.Fatalf("identity transient: %q", id.UserMessage())
	}
	store := domain.StoreFailure(errors.New("pq: connection refused at 10.1.2.3"))
	if store.HTTPStatus() != 500 || strings.Contains(store.UserMessage(), "10.1.2.3") || strings.Contains(store.UserMessage(), "refused") {
		t.Fatalf("store failure leaks: %q", store.UserMessage())
	}
	if store.Category() != fault.TransientInfra {
		t.Fatalf("store category = %v", store.Category())
	}
	if !errors.Is(domain.ErrNotFound, domain.ErrNotFound) || errors.Is(domain.ErrNotFound, domain.ErrUnauthenticated) {
		t.Fatal("sentinels must match only themselves")
	}
}

func TestDeliveryStateRoundTripsThroughItsColumns(t *testing.T) {
	cases := []domain.DeliveryState{
		domain.DeliveryUnknown(), domain.DeliveryOK(),
		domain.NeedsAttention(domain.CodeAppUninstalled), domain.NeedsAttention(domain.CodeBlocked), domain.NeedsAttention(domain.CodeOther),
	}
	for _, s := range cases {
		state, code := s.Columns()
		back, err := domain.DeliveryFromColumns(state, code)
		if err != nil || back != s {
			t.Errorf("%v -> (%q,%v) -> %v %v", s, state, code, back, err)
		}
	}
	for _, bad := range [][2]string{{"weird", ""}, {"needs_attention", ""}, {"needs_attention", "nope"}} {
		var code *string
		if bad[1] != "" {
			code = &bad[1]
		}
		if _, err := domain.DeliveryFromColumns(bad[0], code); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}
