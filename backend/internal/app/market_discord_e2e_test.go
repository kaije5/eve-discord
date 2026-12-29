package app_test

// The market-alert Discord surface (G06.2) through the real application: signed interactions with
// options and autocompletes, the private message with its buttons, and the buttons' answers. ESI
// and Discord are controlled servers, the clock is manual.

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// dWorld signs interactions with the application's manual clock, which is not the wall clock.
type dWorld struct {
	world
	clk *clock.Manual
}

// interact sends a signed interaction as Discord would and returns the decoded reply and its text.
func (w dWorld) interact(t *testing.T, payload string) (status int, reply map[string]any, text string) {
	t.Helper()
	ts := strconv.FormatInt(int64(w.clk.Now())/1000, 10)
	req, _ := http.NewRequest("POST", w.url(app.DiscordPath), strings.NewReader(payload))
	req.Header.Set("X-Signature-Timestamp", ts)
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(w.priv, []byte(ts+payload))))
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := body(t, resp)
	_ = json.Unmarshal([]byte(raw), &reply)
	var parts []string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			parts = append(parts, x)
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(x[k])
			}
		}
	}
	walk(reply)
	return resp.StatusCode, reply, strings.Join(parts, "\n")
}

func (w dWorld) press(t *testing.T, user, customID string) string {
	t.Helper()
	status, _, text := w.interact(t, `{"type":3,"data":{"custom_id":"`+customID+`"},"user":{"id":"`+user+`"}}`)
	if status != 200 {
		t.Fatalf("button: status %d", status)
	}
	return text
}

func discordWorld(t *testing.T) (*marketWorld, dWorld) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	w := newMarketWorld(t, "DISCORD__PUBLIC_KEY", hex.EncodeToString(pub))
	return w, dWorld{world: world{r: w.r, priv: priv}, clk: w.clk}
}

// opts writes the options of an interaction from (name, type, value) triples.
func opts(kv ...any) string {
	var parts []string
	for i := 0; i < len(kv); i += 3 {
		parts = append(parts, fmt.Sprintf(`{"name":%q,"type":%d,"value":%s}`, kv[i], kv[i+1], mustJSON(kv[i+2])))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

const (
	tString, tInt, tBool = 3, 4, 5
)

func (w dWorld) slash(t *testing.T, user, name, options string) (map[string]any, string) {
	t.Helper()
	status, reply, text := w.interact(t, `{"type":2,"data":{"name":"`+name+`","options":`+options+`},"user":{"id":"`+user+`"}}`)
	if status != 200 {
		t.Fatalf("/%s: status %d", name, status)
	}
	return reply, text
}

func (w dWorld) complete(t *testing.T, user, name, focused, typed string) []map[string]string {
	t.Helper()
	status, reply, _ := w.interact(t, `{"type":4,"data":{"name":"`+name+`","options":[{"name":"`+focused+`","type":3,"value":`+string(mustJSON(typed))+`,"focused":true}]},"user":{"id":"`+user+`"}}`)
	if status != 200 || reply["type"] != float64(8) {
		t.Fatalf("autocomplete: status %d reply %v", status, reply)
	}
	var out []map[string]string
	for _, c := range reply["data"].(map[string]any)["choices"].([]any) {
		m := c.(map[string]any)
		out = append(out, map[string]string{"name": m["name"].(string), "value": m["value"].(string)})
	}
	return out
}

func TestTheAlertCommandsAreRegisteredWithOptionsAndAutocomplete(t *testing.T) {
	w, _ := discordWorld(t)
	var cmds []struct {
		Name    string
		Options []struct {
			Name         string
			Type         int
			Required     bool
			Autocomplete bool
			Choices      []struct {
				Name  string
				Value int
			}
		}
	}
	w.waitFor(t, "the command registration", func() bool { w.dc.mu.Lock(); defer w.dc.mu.Unlock(); return w.dc.registered != "" })
	w.dc.mu.Lock()
	raw := w.dc.registered
	w.dc.mu.Unlock()
	if err := json.Unmarshal([]byte(raw), &cmds); err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, c := range cmds {
		byName[c.Name] = i
	}
	for _, name := range []string{"eve-market-price-alert", "eve-market-average-alert", "eve-list-alerts", "eve-pause-alert", "eve-resume-alert", "eve-delete-alert", "eve-login", "eve-help"} {
		if _, ok := byName[name]; !ok {
			t.Errorf("%s is not registered: %s", name, raw)
		}
	}
	price := cmds[byName["eve-market-price-alert"]]
	if len(price.Options) != 8 || price.Options[0].Name != "item" || !price.Options[0].Required || !price.Options[0].Autocomplete || price.Options[0].Type != tString ||
		price.Options[2].Type != tInt || len(price.Options[2].Choices) != 2 || price.Options[2].Choices[1].Name != "below" || price.Options[2].Choices[1].Value != 1 ||
		price.Options[7].Name != "repeat" || price.Options[7].Type != tBool {
		t.Fatalf("price alert options = %+v", price.Options)
	}
}

func TestAlertCommandsAutocompletesAndNotificationButtonsWorkEndToEnd(t *testing.T) {
	w, dw := discordWorld(t)
	w.user(t, 111, true)
	w.user(t, 222, true)

	// Suggestions come from the catalog; free text and unknown names offer nothing.
	if got := dw.complete(t, "111", "eve-market-price-alert", "item", "TRIT"); len(got) != 1 || got[0]["name"] != "Tritanium" || got[0]["value"] != "34" {
		t.Fatalf("item suggestions = %v", got)
	}
	if got := dw.complete(t, "111", "eve-market-price-alert", "region", "forge"); len(got) != 1 || got[0]["value"] != "10000002" {
		t.Fatalf("region suggestions = %v", got)
	}
	if got := dw.complete(t, "111", "eve-market-price-alert", "station", "jita"); len(got) != 1 || got[0]["value"] != "60003760" {
		t.Fatalf("station suggestions = %v", got)
	}
	if got := dw.complete(t, "111", "eve-market-price-alert", "item", "zzz"); len(got) != 0 {
		t.Fatalf("unknown item suggestions = %v", got)
	}
	if got := dw.complete(t, "111", "eve-pause-alert", "alert", ""); len(got) != 0 {
		t.Fatalf("a user without alerts is offered %v", got)
	}

	// A refused input is a plain private sentence and creates nothing.
	reply, text := dw.slash(t, "111", "eve-market-price-alert", opts("item", tString, "Tritanium", "price", tString, "100"))
	if text != "Pick the item from the suggestions while typing." || reply["data"].(map[string]any)["flags"] != float64(64) {
		t.Fatalf("bad item: %q %v", text, reply)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_alerts_alerts`); n != 0 {
		t.Fatalf("a refused command created %d alerts", n)
	}

	// Create. The best ask is 120.00, so the condition holds and the alert fires once.
	_, text = dw.slash(t, "111", "eve-market-price-alert", opts("item", tString, "34", "price", tString, "100", "direction", tInt, 0))
	for _, want := range []string{"Alert created", "**#1** Tritanium: sell price at or above 100.00 ISK (all orders in The Forge).", "Repeats:", "Notifications: on."} {
		if !strings.Contains(text, want) {
			t.Fatalf("created reply lacks %q: %s", want, text)
		}
	}
	if got := w.text(t, `SELECT region_id::text || '/' || type_id::text || '/' || scope || '/' || side || '/' || direction || '/' || price_threshold::text || '/' || repeat::text FROM market_alerts_alerts`); got != "10000002/34/region/sell/above/10000/1" {
		t.Fatalf("stored alert = %s", got)
	}
	w.waitFor(t, "the private message", func() bool { return len(w.dc.to("111")) == 1 })
	body := w.dc.to("111")[0].Body
	for _, want := range []string{"market:pause:1", "market:manage:1", "market:info:1", "Pause alert", "Manage alerts", "Market details"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the message lacks %q: %s", want, body)
		}
	}
	w.waitFor(t, "the notification to be recorded as sent", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'sent'`) == 1
	})
	ev := w.text(t, `SELECT event_id::text FROM market_alerts_events`)
	if ev != "1" {
		t.Fatalf("event = %s; the buttons above name event 1", ev)
	}

	// The list shows the alert with its market data and its last firing.
	_, text = dw.slash(t, "111", "eve-list-alerts", `[]`)
	for _, want := range []string{"Your alerts (1)", "**#1** Tritanium — sell price at or above 100.00 ISK", "Scope: all orders in The Forge", "Latest price: 120.00 ISK", "Last fired:", "(sent)", "Notifications: on."} {
		if !strings.Contains(text, want) {
			t.Fatalf("list lacks %q: %s", want, text)
		}
	}
	if _, text = dw.slash(t, "222", "eve-list-alerts", `[]`); !strings.Contains(text, "You have no alerts.") {
		t.Fatalf("another user's list: %s", text)
	}

	// Buttons are checked against the user who presses them, not the id they carry.
	if got := dw.press(t, "222", "market:pause:1"); got != "You have no alert with that number. Run /eve-list-alerts to see yours." {
		t.Fatalf("another user's press: %q", got)
	}
	if got := w.text(t, `SELECT status FROM market_alerts_alerts`); got != "active" {
		t.Fatalf("a stranger's press changed the alert: %s", got)
	}
	if got := dw.press(t, "111", "market:info:1"); !strings.Contains(got, "**#1** Tritanium") || !strings.Contains(got, "Latest price: 120.00 ISK") {
		t.Fatalf("info: %q", got)
	}
	if got := dw.press(t, "111", "market:manage:1"); !strings.Contains(got, "Use /eve-pause-alert with alert #1") {
		t.Fatalf("manage: %q", got)
	}
	if got := dw.press(t, "111", "market:pause:1"); got != "Paused alert #1. Use /eve-resume-alert to restart it." {
		t.Fatalf("pause: %q", got)
	}
	if got := w.text(t, `SELECT status FROM market_alerts_alerts`); got != "paused" {
		t.Fatalf("status after pause = %s", got)
	}
	if got := dw.press(t, "111", "market:pause:1"); got != "This alert has changed. Run /eve-list-alerts to review it." {
		t.Fatalf("a second pause: %q", got)
	}
	if got := dw.press(t, "111", "market:pause:999"); got != "You have no alert with that number. Run /eve-list-alerts to see yours." {
		t.Fatalf("unknown event: %q", got)
	}

	// Only the caller's own alerts are suggested; resume and delete go through the same checks.
	if got := dw.complete(t, "111", "eve-resume-alert", "alert", ""); len(got) != 1 || got[0]["name"] != "#1 Tritanium (paused)" || got[0]["value"] != "1" {
		t.Fatalf("alert suggestions = %v", got)
	}
	if got := dw.complete(t, "222", "eve-resume-alert", "alert", ""); len(got) != 0 {
		t.Fatalf("another user is offered %v", got)
	}
	if _, text = dw.slash(t, "222", "eve-delete-alert", opts("alert", tString, "#1")); text != "You have no alert with that number. Run /eve-list-alerts to see yours." {
		t.Fatalf("another user's delete: %q", text)
	}
	if _, text = dw.slash(t, "111", "eve-pause-alert", opts("alert", tString, "1")); text != "That alert is paused, so nothing changed." {
		t.Fatalf("pause of a paused alert: %q", text)
	}
	if _, text = dw.slash(t, "111", "eve-resume-alert", opts("alert", tString, "#1")); !strings.Contains(text, "Alert resumed") || !strings.Contains(text, "Alert #1 is resumed.") {
		t.Fatalf("resume: %q", text)
	}
	if _, text = dw.slash(t, "111", "eve-delete-alert", opts("alert", tString, "1")); !strings.Contains(text, "Alert #1 is deleted.") {
		t.Fatalf("delete: %q", text)
	}
	if got := w.text(t, `SELECT status FROM market_alerts_alerts`); got != "deleted" {
		t.Fatalf("status after delete = %s", got)
	}
	if got := dw.press(t, "111", "market:info:1"); got != "You have no alert with that number. Run /eve-list-alerts to see yours." {
		t.Fatalf("a deleted alert's button: %q", got)
	}
}

func TestAnAverageAlertAndTheLimitAreAnsweredLikeTheRustReference(t *testing.T) {
	w, dw := discordWorld(t)
	w.user(t, 111, false)
	_, text := dw.slash(t, "111", "eve-market-average-alert", opts("item", tString, "34", "percentage", tString, "15%", "direction", tInt, 1, "repeat", tBool, false, "scope", tInt, 1))
	for _, want := range []string{"Alert created", "sell price at least 15% below the 7-day regional average (NPC stations in The Forge).", "One-time:", "The average is regional", "/eve-test-notification"} {
		if !strings.Contains(text, want) {
			t.Fatalf("created reply lacks %q: %s", want, text)
		}
	}
	if got := w.text(t, `SELECT kind || '/' || direction || '/' || percent_threshold || '/' || window_days::text || '/' || scope || '/' || repeat::text FROM market_alerts_alerts`); got != "average/below/15/7/npc-stations/0" {
		t.Fatalf("stored alert = %s", got)
	}
	if _, text = dw.slash(t, "111", "eve-market-average-alert", opts("item", tString, "34", "percentage", tString, "10", "period", tInt, 3)); !strings.HasPrefix(text, "Choose one of the supported periods:") {
		t.Fatalf("unsupported period: %q", text)
	}
	if _, text = dw.slash(t, "111", "eve-market-price-alert", opts("item", tString, "99999", "price", tString, "1")); text != "Unknown item. Pick one from the suggestions." {
		t.Fatalf("unknown item: %q", text)
	}
	if _, text = dw.slash(t, "111", "eve-market-price-alert", opts("item", tString, "34", "price", tString, "1", "station", tString, "60003760", "region", tString, "10000043")); text != "Unknown region. Pick one from the suggestions." {
		t.Fatalf("unknown region: %q", text)
	}
}
