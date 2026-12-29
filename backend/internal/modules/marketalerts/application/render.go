package application

import (
	"fmt"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// FormatISK writes an ISK amount with thousands separators and two decimals.
func FormatISK(p money.Price) string {
	whole, cents, _ := strings.Cut(p.String(), ".")
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String() + "." + cents + " ISK"
}

// label bounds a catalog label: a Unicode scalar takes at most two UTF-16 units.
func label(name string) string {
	r := []rune(name)
	if len(r) <= 110 {
		return name
	}
	return string(r[:110]) + "…"
}

func sideText(s market.Side) string {
	if s == market.Buy {
		return "buy"
	}
	return "sell"
}

// ThresholdText says what an alert waits for.
func ThresholdText(t domain.Threshold, side market.Side) string {
	dir := "at or above"
	word := "above"
	if t.Direction() == domain.Below {
		dir, word = "at or below", "below"
	}
	if t.IsAbsolute() {
		return fmt.Sprintf("%s price %s %s", sideText(side), dir, FormatISK(t.Amount()))
	}
	days, _ := t.WindowDays()
	return fmt.Sprintf("%s price at least %s%% %s the %d-day regional average", sideText(side), t.Percent(), word, days)
}

// ScopeText says which orders an alert looks at.
func ScopeText(scope market.Scope, region, location string) string {
	switch scope.Kind() {
	case "npc-stations":
		return "NPC stations in " + region
	case "location":
		if location != "" {
			return location + " (" + region + ")"
		}
		id, _ := scope.LocationID()
		return fmt.Sprintf("structure %d (%s)", id, region)
	}
	return "all orders in " + region
}

// locationBuyNote: buy orders elsewhere whose range reaches a location are not counted, so a
// location buy price is a lower bound and every message says so.
const locationBuyNote = "Buy price counts only orders placed at this location; buy orders elsewhere that reach it are not included, so the real best buy price may be higher."

// Notification renders the original crossing, even if the market has changed since evaluation.
func Notification(c Crossing, spec Spec, item, region, location string) notify.DirectMessage {
	observed := int64(c.ObservedAt) / 1000
	if int64(c.ObservedAt)%1000 != 0 && c.ObservedAt < 0 {
		observed--
	}
	lines := []string{
		fmt.Sprintf("Alert #%d · %s", c.Alert, ScopeText(spec.Scope, label(region), label(location))),
		fmt.Sprintf("Observed %s price: **%s**", sideText(spec.Side), FormatISK(c.Price)),
		"Threshold: " + ThresholdText(spec.Threshold, spec.Side),
	}
	if days, windowed := spec.Threshold.WindowDays(); windowed {
		if c.Baseline != nil {
			lines = append(lines, fmt.Sprintf("%d-day regional average: %s", days, FormatISK(*c.Baseline)))
		}
		if c.Deviation != "" {
			sign := "+"
			if strings.HasPrefix(c.Deviation, "-") {
				sign = ""
			}
			lines = append(lines, fmt.Sprintf("Deviation: %s%s%%", sign, c.Deviation))
		}
	}
	lines = append(lines, fmt.Sprintf("Observed <t:%d:F> (<t:%d:R>)", observed, observed))
	if _, isLocation := spec.Scope.LocationID(); isLocation && spec.Side == market.Buy {
		lines = append(lines, locationBuyNote)
	}
	return notify.DirectMessage{Title: "Market alert — " + label(item), Body: strings.Join(lines, "\n")}
}

// ---- replies of the Discord commands

// Reply is a titled message made of paragraphs.
type Reply struct {
	Title string
	Lines []string
}

// PageSize is the most alerts one page of /eve-list-alerts shows; long entries fill a page sooner.
const PageSize = 8

// PermissionText says whether notifications reach the user.
func PermissionText(p Permission) string {
	switch p {
	case Allowed:
		return "Notifications: on."
	case NoConsent:
		return "Notifications: off. Alerts are recorded but not sent until you run /eve-test-notification; alerts that fired before that are never sent later."
	}
	return "Notifications: stopped because Discord refused the last message. Run /eve-test-notification to turn them back on."
}

// Ago says how long before now a time was.
func Ago(now, then clock.Millis) string {
	secs := max(int64(now)-int64(then), 0) / 1000
	switch {
	case secs < 60:
		return "just now"
	case secs < 3600:
		return fmt.Sprintf("%d min ago", secs/60)
	case secs < 86_400:
		return fmt.Sprintf("%d h ago", secs/3600)
	}
	return fmt.Sprintf("%d d ago", secs/86_400)
}

func locationBuy(spec Spec) bool {
	_, isLocation := spec.Scope.LocationID()
	return isLocation && spec.Side == market.Buy
}

// Created is the confirmation of a new alert.
func Created(alertID AlertID, item string, spec Spec, scope string, p Permission) Reply {
	repeats := "One-time: completes after it fires once."
	if spec.Repeat {
		repeats = "Repeats: notifies each time the condition is newly reached, at most once per cooldown."
	}
	lines := []string{fmt.Sprintf("**#%d** %s: %s (%s).", alertID, item, ThresholdText(spec.Threshold, spec.Side), scope), repeats}
	if _, windowed := spec.Threshold.WindowDays(); windowed && spec.Scope.Kind() != "region" {
		lines = append(lines, "The average is regional; it is not limited to this scope.")
	}
	if locationBuy(spec) {
		lines = append(lines, locationBuyNote)
	}
	lines = append(lines, "If the condition already holds, it fires once as soon as fresh market data is available.", PermissionText(p))
	return Reply{Title: "Alert created", Lines: lines}
}

func statusText(s Status, phase domain.Phase) string {
	evaluation := "armed"
	switch phase {
	case domain.Unknown:
		evaluation = "not evaluated yet"
	case domain.Met:
		evaluation = "triggered (condition holds)"
	case domain.Waiting:
		evaluation = "waiting to re-arm"
	}
	return s.String() + ", " + evaluation
}

func deliveryText(state string) string {
	switch state {
	case "pending":
		return "queued for delivery"
	case "sent":
		return "sent"
	case "failed":
		return "delivery failed"
	case "cancelled":
		return "cancelled"
	case "sending", "blocking":
		return "delivery in progress or unconfirmed"
	case "suppressed_cooldown":
		return "not sent (cooldown)"
	case "suppressed_no_consent":
		return "not sent (notifications off)"
	case "suppressed_blocked":
		return "not sent (delivery blocked)"
	}
	return state
}

// Entry is one alert as /eve-list-alerts and the Market details button show it.
func Entry(s Summary, now clock.Millis) string {
	a := s.Alert
	scope := ScopeText(a.Spec.Scope, s.Region, s.Location)
	parts := []string{fmt.Sprintf("**#%d** %s — %s\nScope: %s. Status: %s.", a.ID, s.Item, ThresholdText(a.Spec.Threshold, a.Spec.Side), scope, statusText(a.Status, a.State.Phase))}
	age := "unknown age"
	if s.Price.ObservedAt != nil {
		age = Ago(now, *s.Price.ObservedAt)
	}
	switch {
	case s.Price.Freshness.Kind == market.Unavailable:
		parts = append(parts, "Latest price: no market data yet.")
	case s.Price.Price == nil:
		parts = append(parts, "Latest price: no matching orders.")
	case s.Price.Freshness.Kind == market.Fresh:
		parts = append(parts, fmt.Sprintf("Latest price: %s (%s).", FormatISK(*s.Price.Price), age))
	default:
		parts = append(parts, fmt.Sprintf("Latest price: %s (stale, %s; alerts wait for fresh data).", FormatISK(*s.Price.Price), age))
	}
	if locationBuy(a.Spec) {
		parts = append(parts, locationBuyNote)
	}
	if _, windowed := a.Spec.Threshold.WindowDays(); windowed {
		switch {
		case s.Baseline == nil:
			parts = append(parts, "Regional average: not available yet.")
		case s.Deviation != "":
			parts = append(parts, fmt.Sprintf("Regional average: %s over %d days; deviation %s%%.", FormatISK(s.Baseline.Average), s.Baseline.DaysUsed, s.Deviation))
		default:
			parts = append(parts, fmt.Sprintf("Regional average: %s over %d days.", FormatISK(s.Baseline.Average), s.Baseline.DaysUsed))
		}
	}
	if s.Last == nil {
		parts = append(parts, "Last fired: never.")
	} else {
		parts = append(parts, fmt.Sprintf("Last fired: %s (%s).", Ago(now, s.Last.At), deliveryText(s.Last.Delivery)))
	}
	return strings.Join(parts, "\n")
}

// discordLimit is the most UTF-16 units of an embed description.
const discordLimit = 4096

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}

// ListPage is one page of the list. page is 1-based and clamped to the pages that exist.
func ListPage(all []Summary, page int, p Permission, now clock.Millis) Reply {
	permission := PermissionText(p)
	if len(all) == 0 {
		return Reply{Title: "Your alerts", Lines: []string{"You have no alerts. Create one with /eve-market-price-alert or /eve-market-average-alert.", permission}}
	}
	// Reserve both separators and the longest page footer before packing entries.
	footer := fmt.Sprintf("Page %d of %d. Use the page option to see more.", len(all), len(all))
	budget := discordLimit - utf16Len(permission) - len(footer) - 4
	groups := [][]string{{}}
	used := 0
	for _, s := range all {
		line := Entry(s, now)
		if utf16Len(line) > budget {
			// Even a malformed catalog name must not make the whole page unsendable.
			line = string([]rune(line)[:(budget-1)/2]) + "…"
		}
		size := utf16Len(line)
		last := len(groups) - 1
		if len(groups[last]) == PageSize || used+size > budget {
			groups = append(groups, nil)
			used = 0
			last++
		}
		groups[last] = append(groups[last], line)
		used += size + 2
	}
	pages := len(groups)
	page = min(max(page, 1), pages)
	lines := append(groups[page-1], permission)
	if pages > 1 {
		lines = append(lines, fmt.Sprintf("Page %d of %d. Use the page option to see more.", page, pages))
	}
	return Reply{Title: fmt.Sprintf("Your alerts (%d)", len(all)), Lines: lines}
}

// Changed confirms a pause, resume or delete.
func Changed(alertID AlertID, what string) Reply {
	return Reply{Title: "Alert " + what, Lines: []string{fmt.Sprintf("Alert #%d is %s.", alertID, what)}}
}
