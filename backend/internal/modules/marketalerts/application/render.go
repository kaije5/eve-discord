package application

import (
	"fmt"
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
