package discord_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

type routerFunc func(ctx context.Context, in discord.Interaction) discord.Reply

func (f routerFunc) Handle(ctx context.Context, in discord.Interaction) discord.Reply {
	return f(ctx, in)
}

type signer struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	clk  *clock.Manual
}

func newSigner(t *testing.T) signer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signer{pub: pub, priv: priv, clk: clock.NewManual(t0)}
}

func (s signer) post(h http.Handler, body string, mutate func(r *http.Request)) *httptest.ResponseRecorder {
	ts := strconv.FormatInt(int64(s.clk.Now())/1000, 10)
	r := httptest.NewRequest(http.MethodPost, "/discord/interactions", strings.NewReader(body))
	r.Header.Set("X-Signature-Timestamp", ts)
	r.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(s.priv, []byte(ts+body))))
	if mutate != nil {
		mutate(r)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func command(name, user string) string {
	return `{"type":2,"id":"1","application_id":"100","data":{"name":"` + name + `"},"user":{"id":"` + user + `"},"authorizing_integration_owners":{"1":"` + user + `"},"context":1}`
}

func TestAPingIsAnsweredOnlyWhenTheSignatureIsValid(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply {
		t.Fatal("router reached")
		return discord.Reply{}
	}), s.clk)
	rec := s.post(h, `{"type":1}`, nil)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"type":1}` {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestRequestsWithoutAValidSignatureNeverReachTheRouter(t *testing.T) {
	s := newSigner(t)
	other := newSigner(t)
	called := false
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply { called = true; return discord.Reply{} }), s.clk)
	body := command("eve-login", "42")
	for name, mutate := range map[string]func(r *http.Request){
		"missing signature":    func(r *http.Request) { r.Header.Del("X-Signature-Ed25519") },
		"missing timestamp":    func(r *http.Request) { r.Header.Del("X-Signature-Timestamp") },
		"signature not hex":    func(r *http.Request) { r.Header.Set("X-Signature-Ed25519", "zz") },
		"short signature":      func(r *http.Request) { r.Header.Set("X-Signature-Ed25519", "abcd") },
		"timestamp not number": func(r *http.Request) { r.Header.Set("X-Signature-Timestamp", "yesterday") },
		"signed by another key": func(r *http.Request) {
			ts := r.Header.Get("X-Signature-Timestamp")
			r.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(other.priv, []byte(ts+body))))
		},
		"body changed after signing": func(r *http.Request) { r.Body = http.NoBody; r.ContentLength = 0 },
		"stale timestamp": func(r *http.Request) {
			old := strconv.FormatInt(int64(s.clk.Now())/1000-3600, 10)
			r.Header.Set("X-Signature-Timestamp", old)
			r.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(s.priv, []byte(old+body))))
		},
		"future timestamp": func(r *http.Request) {
			future := strconv.FormatInt(int64(s.clk.Now())/1000+3600, 10)
			r.Header.Set("X-Signature-Timestamp", future)
			r.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(s.priv, []byte(future+body))))
		},
	} {
		rec := s.post(h, body, mutate)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", name, rec.Code)
		}
	}
	if called {
		t.Fatal("an unsigned request reached the router")
	}
}

func TestOnlyPostIsAcceptedAndBodiesAreBounded(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply { return discord.Reply{} }), s.clk)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/discord/interactions", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("%d", rec.Code)
	}
	huge := `{"type":2,"pad":"` + strings.Repeat("x", 200_000) + `"}`
	if rec := s.post(h, huge, nil); rec.Code != http.StatusRequestEntityTooLarge && rec.Code != http.StatusBadRequest {
		t.Fatalf("%d", rec.Code)
	}
}

func TestACommandReachesTheRouterWithTheCallerFromTheSignedPayload(t *testing.T) {
	s := newSigner(t)
	var got discord.Interaction
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(_ context.Context, in discord.Interaction) discord.Reply {
		got = in
		return discord.Reply{Title: "Hello", Lines: []string{"first", "second"}}
	}), s.clk)
	rec := s.post(h, command("eve-login", "123456789012345678"), nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got.Kind != discord.KindCommand || got.Command != "eve-login" || got.User.Get() != 123456789012345678 {
		t.Fatalf("%+v", got)
	}
	var out struct {
		Type int `json:"type"`
		Data struct {
			Flags           int `json:"flags"`
			AllowedMentions struct {
				Parse []string `json:"parse"`
			} `json:"allowed_mentions"`
			Embeds []struct{ Title, Description string } `json:"embeds"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Type != 4 || out.Data.Flags != 64 || out.Data.AllowedMentions.Parse == nil || len(out.Data.AllowedMentions.Parse) != 0 {
		t.Fatalf("reply is not private and mention-free: %s", rec.Body)
	}
	if len(out.Data.Embeds) != 1 || out.Data.Embeds[0].Title != "Hello" || out.Data.Embeds[0].Description != "first\n\nsecond" {
		t.Fatalf("%s", rec.Body)
	}
}

func TestTheCallerIsTheMemberUserInAGuildAndNeverTheAuthorOfTheMessage(t *testing.T) {
	s := newSigner(t)
	var got discord.Interaction
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(_ context.Context, in discord.Interaction) discord.Reply {
		got = in
		return discord.Reply{Title: "x"}
	}), s.clk)
	// A button pressed in a guild: the presser is member.user; the message belongs to the app.
	body := `{"type":3,"data":{"custom_id":"acct:logout_yes:42:abc"},"member":{"user":{"id":"77"}},"message":{"author":{"id":"42"},"interaction_metadata":{"user":{"id":"42"}}}}`
	if rec := s.post(h, body, nil); rec.Code != 200 {
		t.Fatalf("%d", rec.Code)
	}
	if got.Kind != discord.KindComponent || got.User.Get() != 77 || got.CustomID != "acct:logout_yes:42:abc" {
		t.Fatalf("%+v", got)
	}
}

func TestInteractionsWithoutACallerOrWithAnUnknownTypeAreBadRequests(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply {
		t.Fatal("router reached")
		return discord.Reply{}
	}), s.clk)
	for name, body := range map[string]string{
		"no user":         `{"type":2,"data":{"name":"eve-login"}}`,
		"user not number": `{"type":2,"data":{"name":"eve-login"},"user":{"id":"abc"}}`,
		"user id zero":    `{"type":2,"data":{"name":"eve-login"},"user":{"id":"0"}}`,
		"unknown type":    `{"type":9,"user":{"id":"1"}}`,
		"not json":        `nope`,
		"empty command":   `{"type":2,"data":{"name":""},"user":{"id":"1"}}`,
	} {
		if rec := s.post(h, body, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", name, rec.Code)
		}
	}
}

func TestAReplyCanUpdateTheMessageAndOffersButtonsWithoutPingingAnyone(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply {
		return discord.Reply{Title: "Sure?", Lines: []string{"@everyone"}, Update: true,
			Buttons: []discord.Button{{CustomID: "acct:logout_yes:42:n", Label: "Unlink", Danger: true}, {CustomID: "acct:logout_no:42:n", Label: "Cancel"}}}
	}), s.clk)
	rec := s.post(h, `{"type":3,"data":{"custom_id":"x"},"user":{"id":"42"}}`, nil)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	data, _ := out["data"].(map[string]any)
	if out["type"] != float64(7) {
		t.Fatalf("an update must answer type 7: %s", rec.Body)
	}
	rows, _ := data["components"].([]any)
	row, _ := rows[0].(map[string]any)
	buttons, _ := row["components"].([]any)
	first, _ := buttons[0].(map[string]any)
	second, _ := buttons[1].(map[string]any)
	if len(buttons) != 2 || first["style"] != float64(4) || second["style"] != float64(1) || first["custom_id"] != "acct:logout_yes:42:n" {
		t.Fatalf("%s", rec.Body)
	}
	am, _ := data["allowed_mentions"].(map[string]any)
	if p, ok := am["parse"].([]any); !ok || len(p) != 0 {
		t.Fatalf("a reply that names @everyone must not ping: %s", rec.Body)
	}
}

func TestAReplyWithoutButtonsClearsThemWhenItUpdates(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply {
		return discord.Reply{Title: "Done", Update: true}
	}), s.clk)
	rec := s.post(h, `{"type":3,"data":{"custom_id":"x"},"user":{"id":"42"}}`, nil)
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"components":[]`)) {
		t.Fatalf("buttons stay clickable after the answer: %s", rec.Body)
	}
}

func TestTheRouterRunsWithTheRequestContextAndAPanicIsContained(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply { panic("boom") }), s.clk)
	rec := s.post(h, command("eve-login", "42"), nil)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

var _ = time.Second

func TestButtonsAreSplitIntoRowsOfFiveAndCappedAtTwentyFive(t *testing.T) {
	s := newSigner(t)
	var buttons []discord.Button
	for i := 0; i < 30; i++ {
		buttons = append(buttons, discord.Button{CustomID: fmt.Sprintf("trip:c:%d", i), Label: "b"})
	}
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply {
		return discord.Reply{Title: "Trips", Buttons: buttons}
	}), s.clk)
	rec := s.post(h, `{"type":2,"data":{"name":"eve-trips"},"user":{"id":"42"}}`, nil)
	var out struct {
		Data struct {
			Components []struct {
				Components []map[string]any `json:"components"`
			} `json:"components"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	rows := out.Data.Components
	if len(rows) != 5 {
		t.Fatalf("%d rows, want 5: %s", len(rows), rec.Body)
	}
	for i, row := range rows {
		if len(row.Components) != 5 {
			t.Fatalf("row %d has %d buttons", i, len(row.Components))
		}
	}
	if last := rows[4].Components[4]["custom_id"]; last != "trip:c:24" {
		t.Fatalf("the 25th button is %v", last)
	}
}

// ---- command options, autocomplete and plain replies (G06.2: the market-alert commands)

func TestCommandOptionsReachTheRouterAsText(t *testing.T) {
	s := newSigner(t)
	var got discord.Interaction
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(_ context.Context, in discord.Interaction) discord.Reply {
		got = in
		return discord.Reply{Title: "ok"}
	}), s.clk)
	body := `{"type":2,"data":{"name":"eve-market-price-alert","options":[` +
		`{"name":"item","type":3,"value":"34"},{"name":"price","type":3,"value":"4.50"},` +
		`{"name":"direction","type":4,"value":1},{"name":"repeat","type":5,"value":false}]},"user":{"id":"42"}}`
	if rec := s.post(h, body, nil); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	want := map[string]string{"item": "34", "price": "4.50", "direction": "1", "repeat": "false"}
	if got.Kind != discord.KindCommand || got.Command != "eve-market-price-alert" || len(got.Options) != len(want) {
		t.Fatalf("%+v", got)
	}
	for k, v := range want {
		if got.Options[k] != v {
			t.Errorf("option %s = %q, want %q", k, got.Options[k], v)
		}
	}
}

type completer struct {
	routerFunc
	seen    *discord.Interaction
	choices []discord.Choice
}

func (c completer) Autocomplete(_ context.Context, in discord.Interaction) []discord.Choice {
	*c.seen = in
	return c.choices
}

func TestAnAutocompleteIsAnsweredWithAtMost25ChoicesAndNeverAMessage(t *testing.T) {
	s := newSigner(t)
	var seen discord.Interaction
	many := make([]discord.Choice, 40)
	for i := range many {
		many[i] = discord.Choice{Name: strings.Repeat("n", 150), Value: strconv.Itoa(i)}
	}
	h := discord.NewInteractionHandler(s.pub, completer{routerFunc(func(context.Context, discord.Interaction) discord.Reply {
		t.Fatal("an autocomplete reached Handle")
		return discord.Reply{}
	}), &seen, many}, s.clk)
	body := `{"type":4,"data":{"name":"eve-market-price-alert","options":[{"name":"item","type":3,"value":"trit","focused":true}]},"user":{"id":"42"}}`
	rec := s.post(h, body, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if seen.Kind != discord.KindAutocomplete || seen.Command != "eve-market-price-alert" || seen.Focused != "item" || seen.Options["item"] != "trit" {
		t.Fatalf("%+v", seen)
	}
	var out struct {
		Type int `json:"type"`
		Data struct {
			Choices []struct{ Name, Value string } `json:"choices"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Type != 8 || len(out.Data.Choices) != 25 {
		t.Fatalf("%v %s", err, rec.Body)
	}
	if n := len([]rune(out.Data.Choices[0].Name)); n != 100 {
		t.Fatalf("a choice name has %d characters, Discord allows 100", n)
	}
}

func TestAnAutocompleteWithoutAHandlerOffersNothing(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply { t.Fatal("reached"); return discord.Reply{} }), s.clk)
	rec := s.post(h, `{"type":4,"data":{"name":"x","options":[{"name":"item","type":3,"value":"t","focused":true}]},"user":{"id":"42"}}`, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"choices":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestAPlainReplyIsContentOnlyAndPrivate(t *testing.T) {
	s := newSigner(t)
	h := discord.NewInteractionHandler(s.pub, routerFunc(func(context.Context, discord.Interaction) discord.Reply {
		return discord.Reply{Content: "Pick the item from the suggestions while typing. @everyone"}
	}), s.clk)
	rec := s.post(h, command("eve-market-price-alert", "42"), nil)
	var out struct {
		Type int `json:"type"`
		Data struct {
			Content         string
			Embeds          []any
			Flags           int
			AllowedMentions struct{ Parse []string } `json:"allowed_mentions"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Type != 4 || out.Data.Flags != 64 || len(out.Data.Embeds) != 0 ||
		!strings.HasPrefix(out.Data.Content, "Pick the item") || len(out.Data.AllowedMentions.Parse) != 0 {
		t.Fatalf("%v %s", err, rec.Body)
	}
}
