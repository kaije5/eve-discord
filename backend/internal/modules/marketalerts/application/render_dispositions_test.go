package application_test

import (
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

func crossing(h int64) application.Crossing {
	return application.Crossing{Alert: 42, Triggered: true, Price: price(h), ObservedAt: 1_700_000_000_000}
}

// An absolute alert on a location's buy orders says what the price was, when it was seen, and that a
// buy price counts only the orders placed there; it never mentions an average.
func TestAnAbsoluteNotificationUsesTheObservationTimeAndWarnsAboutLocationBuys(t *testing.T) {
	sp := application.Spec{Market: forge, Scope: market.Location(60003760), Side: market.Buy, Threshold: absolute(130_000, domain.Below)}
	dm := application.Notification(crossing(120_001), sp, "Tritanium", "The Forge", "Jita IV")
	if !strings.Contains(dm.Title, "Tritanium") {
		t.Fatalf("title %q", dm.Title)
	}
	for _, part := range []string{"#42", "Jita IV (The Forge)", "buy price at or below 1,300.00 ISK", "1,200.01 ISK", "<t:1700000000:F>", "<t:1700000000:R>", "Buy price counts only orders placed at this location"} {
		if !strings.Contains(dm.Body, part) {
			t.Errorf("%q missing in\n%s", part, dm.Body)
		}
	}
	if strings.Contains(dm.Body, "average") {
		t.Fatalf("an absolute alert mentions an average:\n%s", dm.Body)
	}
}

func TestAPercentageNotificationShowsTheSignedDeviationAndTheRegionalBaseline(t *testing.T) {
	sp := pctSpec(t, market.Region(), market.Sell) // 15% below the 7-day average
	up := crossing(115_000)
	base := price(100_000)
	up.Baseline, up.Deviation = &base, "15"
	got := application.Notification(up, sp, "Tritanium", "The Forge", "").Body
	for _, part := range []string{"7-day regional average: 1,000.00 ISK", "Deviation: +15%"} {
		if !strings.Contains(got, part) {
			t.Errorf("%q missing in\n%s", part, got)
		}
	}
	down := crossing(85_000)
	down.Baseline, down.Deviation = &base, "-15"
	if got := application.Notification(down, sp, "Tritanium", "The Forge", "").Body; !strings.Contains(got, "Deviation: -15%") || strings.Contains(got, "+-") {
		t.Fatalf("a negative deviation is shown with its own sign:\n%s", got)
	}
}

// Catalog names cannot push the message past Discord's limits or hide the rule that fired.
func TestANotificationLimitsLongUnicodeCatalogNamesWithoutLosingTheRule(t *testing.T) {
	sp := pctSpec(t, market.Region(), market.Buy)
	c := crossing(120_000)
	base := price(150_000)
	c.Baseline, c.Deviation = &base, "-20"
	long := strings.Repeat("🚀", 5000)
	dm := application.Notification(c, sp, long, long, "")
	if n := len(utf16.Encode([]rune(dm.Title))); n > 256 {
		t.Fatalf("title is %d UTF-16 units", n)
	}
	if n := len(utf16.Encode([]rune(dm.Body))); n > 4096 {
		t.Fatalf("body is %d UTF-16 units", n)
	}
	for _, part := range []string{"all orders in", "-20%", "15% below"} {
		if !strings.Contains(dm.Body, part) {
			t.Errorf("%q lost in a long-name message", part)
		}
	}
}

// The list shows the same location-buy disclosure as the confirmation.
func TestALocationBuyAlertInTheListCarriesTheLowerBoundNote(t *testing.T) {
	r := newRig(t)
	svc := consoleSvc(r, &fakeActions{})
	buy := application.Spec{Market: forge, Scope: market.Location(60003760), Side: market.Buy, Threshold: absolute(100, domain.Above), Repeat: true}
	r.create(alice, buy)
	sums, err := svc.Summaries(t.Context(), alice)
	if err != nil || len(sums) != 1 {
		t.Fatalf("%v %v", sums, err)
	}
	list := application.ListPage(sums, 1, application.Allowed, t0)
	if !strings.Contains(strings.Join(list.Lines, "\n"), "Buy price counts only orders placed at this location") {
		t.Fatalf("list lacks the note:\n%v", list.Lines)
	}
}
