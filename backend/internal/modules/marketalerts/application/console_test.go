package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// fakeActions is the store side of the notification buttons.
type fakeActions struct {
	sent     map[int64]application.AlertID // sent events and their alerts
	owners   map[int64]id.DiscordUser
	latest   map[application.AlertID]int64
	disabled map[int64]bool
	trigger  *application.Trigger
}

func (f *fakeActions) LastTrigger(context.Context, application.AlertID) (*application.Trigger, error) {
	return f.trigger, nil
}
func (f *fakeActions) SentAlert(_ context.Context, o id.DiscordUser, e int64) (application.AlertID, bool, error) {
	a, ok := f.sent[e]
	return a, ok && f.owners[e] == o, nil
}
func (f *fakeActions) PauseAllowed(_ context.Context, a application.AlertID, e int64) (bool, error) {
	return f.sent[e] == a && f.latest[a] == e && !f.disabled[e], nil
}

func consoleSvc(r *rig, f *fakeActions) *application.Service {
	return application.NewService(application.ServiceDeps{Store: r.store, Demand: r.demand, Sync: r.sync, Catalog: catalog{}, Clock: r.clk, IDs: &seq{},
		Prices: r.prices, Policy: r.policy, Actions: f}, application.Settings{Cooldown: time.Hour, MaxPerUser: 3, PeriodsDays: []uint32{7, 30}, DefaultRegion: 10000002})
}

func pctSpec(t *testing.T, scope market.Scope, side market.Side) application.Spec {
	t.Helper()
	pc, err := domain.ParsePercent("15")
	if err != nil {
		t.Fatal(err)
	}
	th, err := domain.PercentageThreshold(pc, domain.Below, 7)
	if err != nil {
		t.Fatal(err)
	}
	return application.Spec{Market: forge, Scope: scope, Side: side, Threshold: th, Repeat: true}
}

func TestAListEntryShowsEveryFieldTheRustReferenceShows(t *testing.T) {
	r := newRig(t)
	f := &fakeActions{trigger: &application.Trigger{At: t0 - 2*3600*1000, Delivery: "suppressed_no_consent"}}
	svc := consoleSvc(r, f)
	r.prices.obs = market.Observation{Price: pptr(450), ObservedAt: ptr(t0 - 2*3600*1000), Freshness: market.Freshness{Kind: market.Stale, Age: 2 * time.Hour}}
	r.prices.baseline = &market.Baseline{Average: price(400), WindowDays: 7, DaysUsed: 7}
	r.create(alice, pctSpec(t, market.Location(60003760), market.Sell))

	sums, err := svc.Summaries(context.Background(), alice)
	if err != nil || len(sums) != 1 {
		t.Fatalf("summaries = %v %v", sums, err)
	}
	reply := application.ListPage(sums, 1, application.NoConsent, svc.Now())
	text := strings.Join(reply.Lines, "\n")
	for _, want := range []string{"#1", "Tritanium", "Jita IV - Moon 4 (The Forge)", "15% below the 7-day regional average", "not evaluated yet",
		"4.50 ISK", "stale, 2 h ago", "Regional average: 4.00 ISK over 7 days; deviation 12.5%.", "Last fired: 2 h ago (not sent (notifications off))", "Notifications: off"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if reply.Title != "Your alerts (1)" {
		t.Errorf("title = %q", reply.Title)
	}
}

func ptr(m clock.Millis) *clock.Millis { return &m }

func TestEntryStatesWhatIsMissing(t *testing.T) {
	r := newRig(t)
	svc := consoleSvc(r, &fakeActions{})
	r.create(alice, pctSpec(t, market.Region(), market.Sell))
	for _, c := range []struct {
		obs  market.Observation
		want string
	}{
		{market.Observation{Freshness: market.Freshness{Kind: market.Unavailable}}, "Latest price: no market data yet."},
		{market.Observation{Freshness: market.Freshness{Kind: market.Fresh}}, "Latest price: no matching orders."},
		{fresh(450, t0-5000), "Latest price: 4.50 ISK (just now)."},
	} {
		r.prices.obs = c.obs
		sums, err := svc.Summaries(context.Background(), alice)
		if err != nil {
			t.Fatal(err)
		}
		got := application.Entry(sums[0], t0)
		if !strings.Contains(got, c.want) || !strings.Contains(got, "Regional average: not available yet.") || !strings.Contains(got, "Last fired: never.") {
			t.Errorf("%q not in\n%s", c.want, got)
		}
	}
}

func TestPagesAreBoundedAndClamped(t *testing.T) {
	r := newRig(t)
	svc := consoleSvc(r, &fakeActions{})
	r.store.limit = false
	var all []application.Summary
	base, err := svc.Summaries(context.Background(), alice)
	if err != nil || len(base) != 0 {
		t.Fatal(err)
	}
	empty := application.ListPage(nil, 1, application.Allowed, t0)
	if !strings.Contains(empty.Lines[0], "no alerts") || empty.Title != "Your alerts" {
		t.Fatalf("empty = %+v", empty)
	}
	r.create(alice, spec(100, true))
	one, _ := svc.Summaries(context.Background(), alice)
	for i := 1; i <= 20; i++ {
		s := one[0]
		s.Alert.ID = application.AlertID(i)
		all = append(all, s)
	}
	first := application.ListPage(all, 1, application.Allowed, t0)
	if !contains(first.Lines, "Page 1 of 3. Use the page option to see more.") {
		t.Fatalf("first page lines: %v", first.Lines[len(first.Lines)-2:])
	}
	last := application.ListPage(all, 99, application.Allowed, t0)
	if !contains(last.Lines, "Page 3 of 3. Use the page option to see more.") || !strings.Contains(last.Lines[0], "**#17**") {
		t.Fatalf("clamped page: %v", last.Lines)
	}
	// Long names still fit one embed description.
	for i := range all {
		all[i].Item = strings.Repeat("🚀", 400)
		all[i].Location = strings.Repeat("x", 400)
	}
	for page := 1; page <= 20; page++ {
		got := strings.Join(application.ListPage(all, page, application.NoConsent, t0).Lines, "\n\n")
		n := 0
		for _, c := range got {
			n++
			if c > 0xFFFF {
				n++
			}
		}
		if n > 4096 {
			t.Fatalf("page %d is %d UTF-16 units", page, n)
		}
	}
}

func contains(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func TestACreatedReplyDisclosesTheRegionalBaselineLocationBuysAndConsent(t *testing.T) {
	sp := pctSpec(t, market.NPCStations(), market.Sell)
	text := strings.Join(application.Created(5, "Tritanium", sp, "NPC stations in The Forge", application.NoConsent).Lines, "\n")
	for _, want := range []string{"**#5** Tritanium:", "The average is regional", "/eve-test-notification", "Repeats:", "fires once as soon as fresh market data"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(text, "Buy price counts only") {
		t.Error("a non-location alert must not carry the location-buy note")
	}
	buy := application.Spec{Market: forge, Scope: market.Location(60003760), Side: market.Buy, Threshold: absolute(100, domain.Above)}
	text = strings.Join(application.Created(1, "Tritanium", buy, "Jita IV - Moon 4 (The Forge)", application.Allowed).Lines, "\n")
	if !strings.Contains(text, "Buy price counts only orders placed at this location") || !strings.Contains(text, "One-time:") || !strings.Contains(text, "Notifications: on.") {
		t.Fatalf("text = %s", text)
	}
	if got := application.Changed(3, "paused"); got.Title != "Alert paused" || got.Lines[0] != "Alert #3 is paused." {
		t.Fatalf("changed = %+v", got)
	}
}

func TestNotificationButtonsOfferPauseOnlyToARepeatingAlert(t *testing.T) {
	ids := func(repeat bool) []string {
		var out []string
		for _, a := range application.Actions(42, repeat) {
			out = append(out, a.ID+"="+a.Label)
		}
		return out
	}
	if got := strings.Join(ids(true), ","); got != "market:pause:42=Pause alert,market:manage:42=Manage alerts,market:info:42=Market details" {
		t.Fatalf("repeating: %s", got)
	}
	if got := strings.Join(ids(false), ","); got != "market:manage:42=Manage alerts,market:info:42=Market details" {
		t.Fatalf("one-time: %s", got)
	}
}

func TestANotificationButtonActsOnlyForTheUserItWasSentTo(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	a := r.create(alice, spec(100, true))
	f := &fakeActions{sent: map[int64]application.AlertID{7: a}, owners: map[int64]id.DiscordUser{7: alice}, latest: map[application.AlertID]int64{a: 7}, disabled: map[int64]bool{}}
	svc := consoleSvc(r, f)
	r.prices.obs = fresh(100, t0)

	for _, c := range []struct {
		name string
		user id.DiscordUser
		id   string
	}{
		{"another user", bob, "market:pause:7"},
		{"unknown event", alice, "market:pause:8"},
		{"not a number", alice, "market:pause:x"},
		{"no verb", alice, "market:7"},
		{"unknown verb", alice, "market:erase:7"},
		{"wrong prefix", alice, "trip:pause:7"},
	} {
		if _, err := svc.NotificationAction(ctx, c.user, c.id); !errors.Is(err, application.ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", c.name, err)
		}
	}
	if r.alert(a).Status != application.Active {
		t.Fatal("a refused press changed the alert")
	}

	text, err := svc.NotificationAction(ctx, alice, "market:manage:7")
	if err != nil || text != "Alert #1 · Tritanium (active)\nUse /eve-pause-alert with alert #1 or /eve-list-alerts to review all alerts." {
		t.Fatalf("manage = %q %v", text, err)
	}
	if text, err = svc.NotificationAction(ctx, alice, "market:info:7"); err != nil || !strings.Contains(text, "**#1** Tritanium") || !strings.Contains(text, "Latest price: 1.00 ISK") {
		t.Fatalf("info = %q %v", text, err)
	}
	if text, err = svc.NotificationAction(ctx, alice, "market:pause:7"); err != nil || text != "Paused alert #1. Use /eve-resume-alert to restart it." {
		t.Fatalf("pause = %q %v", text, err)
	}
	if r.alert(a).Status != application.Paused {
		t.Fatal("the pause button did not pause")
	}
	// Pressed again, the alert is already paused.
	var se *application.StateError
	if _, err = svc.NotificationAction(ctx, alice, "market:pause:7"); !errors.As(err, &se) || se.Status != application.Paused {
		t.Fatalf("a second pause: %v", err)
	}
	if text, err = svc.NotificationAction(ctx, alice, "market:manage:7"); err != nil || !strings.Contains(text, "(paused)\nUse /eve-resume-alert") {
		t.Fatalf("manage of a paused alert = %q %v", text, err)
	}
}

func TestAPauseButtonOfAnOlderNotificationIsRefused(t *testing.T) {
	r := newRig(t)
	a := r.create(alice, spec(100, true))
	f := &fakeActions{sent: map[int64]application.AlertID{7: a, 9: a}, owners: map[int64]id.DiscordUser{7: alice, 9: alice}, latest: map[application.AlertID]int64{a: 9}, disabled: map[int64]bool{}}
	svc := consoleSvc(r, f)
	_, err := svc.NotificationAction(context.Background(), alice, "market:pause:7")
	if fault.CategoryOf(err) != fault.Validation || !strings.Contains(err.Error(), "This alert has changed. Run /eve-list-alerts to review it.") {
		t.Fatalf("err = %v", err)
	}
	f.disabled[9] = true
	if _, err = svc.NotificationAction(context.Background(), alice, "market:pause:9"); fault.CategoryOf(err) != fault.Validation {
		t.Fatalf("a button that was switched off: %v", err)
	}
	if r.alert(a).Status != application.Active {
		t.Fatal("a refused pause changed the alert")
	}
}

func TestChoicesAreTheCallersOwnAlertsOnly(t *testing.T) {
	r := newRig(t)
	svc := consoleSvc(r, &fakeActions{})
	r.create(alice, spec(100, true))
	r.create(bob, spec(100, true))
	got, err := svc.Choices(context.Background(), alice)
	if err != nil || len(got) != 1 || got[0].Label != "#1 Tritanium (active)" || got[0].ID != 1 {
		t.Fatalf("choices = %+v %v", got, err)
	}
	if _, err := svc.Summary(context.Background(), alice, 2); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("another user's alert: %v", err)
	}
	if svc.DefaultRegion() != 10000002 || svc.DefaultPeriod() != 7 {
		t.Fatalf("defaults = %d %d", svc.DefaultRegion(), svc.DefaultPeriod())
	}
}
