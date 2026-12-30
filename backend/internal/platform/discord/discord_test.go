package discord_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

const t0 = clock.Millis(1_800_000_000_000)

type recorded struct {
	Method, Path, Auth, Agent string
	Body                      map[string]any
}

type rig struct {
	srv *httptest.Server
	c   *discord.Client
	clk *clock.Manual
	mu  sync.Mutex
	got []recorded
}

// newRig starts a fake Discord. handle answers each request; it can use the recorded body.
func newRig(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, rec recorded)) *rig {
	t.Helper()
	r := &rig{clk: clock.NewManual(t0)}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		rec := recorded{Method: req.Method, Path: req.URL.Path, Auth: req.Header.Get("Authorization"), Agent: req.Header.Get("User-Agent")}
		_ = json.Unmarshal(raw, &rec.Body)
		r.mu.Lock()
		r.got = append(r.got, rec)
		r.mu.Unlock()
		handle(w, req, rec)
	}))
	t.Cleanup(r.srv.Close)
	base, _ := url.Parse(r.srv.URL + "/api/v10")
	c, err := discord.NewClient(discord.Config{BaseURL: base, Token: secret.New("bot-secret-token"), UserAgent: "DiscordBot (https://example.test, 1.0)", Timeout: 2 * time.Second}, r.clk)
	if err != nil {
		t.Fatal(err)
	}
	r.c = c
	return r
}

func (r *rig) requests() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorded(nil), r.got...)
}

func respond(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// happy answers a DM channel creation and a message creation.
func happy(w http.ResponseWriter, _ *http.Request, rec recorded) {
	if strings.HasSuffix(rec.Path, "/users/@me/channels") {
		respond(w, 200, `{"id":"555"}`)
		return
	}
	respond(w, 200, `{"id":"999"}`)
}

var msg = notify.DirectMessage{Title: "Price alert", Body: "Tritanium is up", Nonce: "eve:alert:42:1",
	Actions: []notify.MessageAction{{ID: "alert:pause:42", Label: "Pause"}}}

func TestDirectMessagePayloadHasStableNonceEnforcedNoMentionsAndButtons(t *testing.T) {
	r := newRig(t, happy)
	if err := r.c.SendDirect(context.Background(), id.NewDiscordUser(123456789012345678), msg); err != nil {
		t.Fatal(err)
	}
	reqs := r.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	ch, m := reqs[0], reqs[1]
	if ch.Method != "POST" || ch.Path != "/api/v10/users/@me/channels" || ch.Body["recipient_id"] != "123456789012345678" {
		t.Fatalf("channel request %+v", ch)
	}
	if m.Method != "POST" || m.Path != "/api/v10/channels/555/messages" {
		t.Fatalf("message request %+v", m)
	}
	if m.Body["nonce"] != "eve:alert:42:1" || m.Body["enforce_nonce"] != true {
		t.Fatalf("the message is not idempotent: %v", m.Body)
	}
	mentions, _ := m.Body["allowed_mentions"].(map[string]any)
	if parse, ok := mentions["parse"].([]any); !ok || len(parse) != 0 {
		t.Fatalf("mentions are not disabled: %v", m.Body["allowed_mentions"])
	}
	embeds, _ := m.Body["embeds"].([]any)
	first, _ := embeds[0].(map[string]any)
	if len(embeds) != 1 || first["title"] != "Price alert" || first["description"] != "Tritanium is up" {
		t.Fatalf("embeds %v", m.Body["embeds"])
	}
	rows, _ := m.Body["components"].([]any)
	row, _ := rows[0].(map[string]any)
	buttons, _ := row["components"].([]any)
	btn, _ := buttons[0].(map[string]any)
	if row["type"] != float64(1) || btn["type"] != float64(2) || btn["custom_id"] != "alert:pause:42" || btn["label"] != "Pause" {
		t.Fatalf("components %v", m.Body["components"])
	}
	for _, q := range reqs {
		if q.Auth != "Bot bot-secret-token" || q.Agent != "DiscordBot (https://example.test, 1.0)" {
			t.Fatalf("headers %+v", q)
		}
	}
}

func TestAMessageWithoutANonceDoesNotEnforceOne(t *testing.T) {
	r := newRig(t, happy)
	plain := notify.DirectMessage{Title: "t", Body: "b"}
	if err := r.c.SendDirect(context.Background(), id.NewDiscordUser(1), plain); err != nil {
		t.Fatal(err)
	}
	body := r.requests()[1].Body
	if _, ok := body["nonce"]; ok || body["enforce_nonce"] == true {
		t.Fatalf("%v", body)
	}
	if _, ok := body["components"]; ok {
		t.Fatalf("empty component rows are refused by Discord: %v", body)
	}
}

func TestInvalidMessagesNeverReachDiscord(t *testing.T) {
	r := newRig(t, happy)
	tooManyButtons := notify.DirectMessage{Title: "t", Body: "b"}
	for i := 0; i < 6; i++ {
		tooManyButtons.Actions = append(tooManyButtons.Actions, notify.MessageAction{ID: "a", Label: "x"})
	}
	for name, m := range map[string]notify.DirectMessage{
		"nonce over 25 characters": {Title: "t", Body: "b", Nonce: strings.Repeat("n", 26)},
		"six buttons":              tooManyButtons,
		"no title and no body":     {},
		"body over 4096":           {Title: "t", Body: strings.Repeat("x", 4097)},
		"custom id over 100":       {Title: "t", Body: "b", Actions: []notify.MessageAction{{ID: strings.Repeat("c", 101), Label: "x"}}},
	} {
		err := r.c.SendDirect(context.Background(), id.NewDiscordUser(1), m)
		var f *notify.Failure
		if !errors.As(err, &f) || f.Kind != notify.KindPermanent {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(r.requests()) != 0 {
		t.Fatal("an invalid message was sent")
	}
}

func TestFailuresAreClassifiedAndPermanentOnesAreNeverRetried(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		kind   notify.FailureKind
	}{
		{"app uninstalled", 403, `{"code":50278,"message":"x"}`, notify.KindAppUninstalled},
		{"blocked", 403, `{"code":50007,"message":"Cannot send messages to this user"}`, notify.KindBlocked},
		{"the permanent code decides even on another status", 500, `{"code":50278}`, notify.KindAppUninstalled},
		{"unauthorized", 401, `{"code":0}`, notify.KindPermanent},
		{"forbidden", 403, `{"code":50013}`, notify.KindPermanent},
		{"not found", 404, `{"code":10003}`, notify.KindPermanent},
		{"bad request", 400, `{"code":50035}`, notify.KindPermanent},
		{"server error", 502, `<html>bad gateway</html>`, notify.KindTransient},
		{"unavailable", 503, ``, notify.KindTransient},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, func(w http.ResponseWriter, _ *http.Request, rec recorded) {
				if strings.HasSuffix(rec.Path, "/users/@me/channels") {
					respond(w, 200, `{"id":"555"}`)
					return
				}
				respond(w, c.status, c.body)
			})
			err := r.c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
			var f *notify.Failure
			if !errors.As(err, &f) || f.Kind != c.kind {
				t.Fatalf("%v", err)
			}
			if n := len(r.requests()); n != 2 {
				t.Fatalf("%d requests: the client must not retry", n)
			}
			for _, leak := range []string{"Cannot send", "bad gateway", "bot-secret-token", "555"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("failure text leaks %q: %v", leak, err)
				}
			}
		})
	}
}

func TestAFailedChannelCreationIsClassifiedToo(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request, _ recorded) { respond(w, 403, `{"code":50007}`) })
	err := r.c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
	var f *notify.Failure
	if !errors.As(err, &f) || f.Kind != notify.KindBlocked || len(r.requests()) != 1 {
		t.Fatalf("%v %d", err, len(r.requests()))
	}
}

func TestRateLimitsKeepRetryAfterAndBlockFurtherSendsLocally(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request, rec recorded) {
		if strings.HasSuffix(rec.Path, "/users/@me/channels") {
			respond(w, 200, `{"id":"555"}`)
			return
		}
		w.Header().Set("Retry-After", "12")
		respond(w, 429, `{"message":"You are being rate limited.","retry_after":12.0,"global":false}`)
	})
	err := r.c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
	var f *notify.Failure
	if !errors.As(err, &f) || f.Kind != notify.KindRateLimited || f.RetryAfter != 12*time.Second {
		t.Fatalf("%v", err)
	}
	before := len(r.requests())
	err = r.c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
	if !errors.As(err, &f) || f.Kind != notify.KindRateLimited || f.RetryAfter <= 0 || f.RetryAfter > 12*time.Second {
		t.Fatalf("%v", err)
	}
	if len(r.requests()) != before {
		t.Fatal("a send went out while the limit was still running")
	}
	r.clk.Advance(13 * time.Second)
	_ = r.c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
	if len(r.requests()) <= before {
		t.Fatal("the block did not end")
	}
}

func TestAGlobalRateLimitBlocksEveryRoute(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request, _ recorded) {
		w.Header().Set("Retry-After", "5")
		w.Header().Set("X-RateLimit-Global", "true")
		respond(w, 429, `{"retry_after":5.0,"global":true}`)
	})
	_ = r.c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
	n := len(r.requests())
	err := r.c.RegisterCommands(context.Background(), "100", "", []discord.Command{{Name: "ping", Description: "d"}})
	if err == nil || len(r.requests()) != n {
		t.Fatalf("%v: a global limit must stop every route", err)
	}
}

func TestALostResponseAfterTheMessageWasSentIsUnconfirmedNotRetryable(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request, rec recorded) {
		if strings.HasSuffix(rec.Path, "/users/@me/channels") {
			respond(w, 200, `{"id":"555"}`)
			return
		}
		conn, _, _ := w.(http.Hijacker).Hijack() // the connection dies after the request arrived
		_ = conn.Close()
	})
	err := r.c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
	var f *notify.Failure
	if !errors.As(err, &f) || f.Kind != notify.KindUnconfirmed || !f.IsAmbiguous() || f.IsPermanent() {
		t.Fatalf("%v", err)
	}
}

func TestATimeoutWhileWaitingForTheMessageIsUnconfirmed(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, req *http.Request, rec recorded) {
		if strings.HasSuffix(rec.Path, "/users/@me/channels") {
			respond(w, 200, `{"id":"555"}`)
			return
		}
		<-req.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := r.c.SendDirect(ctx, id.NewDiscordUser(1), msg)
	var f *notify.Failure
	if !errors.As(err, &f) || f.Kind != notify.KindUnconfirmed {
		t.Fatalf("%v", err)
	}
}

func TestAnUnreachableDiscordBeforeAnythingWasSentIsTransient(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens here any more
	base, _ := url.Parse("http://" + addr + "/api/v10")
	c, err := discord.NewClient(discord.Config{BaseURL: base, Token: secret.New("t"), UserAgent: "DiscordBot (https://example.test, 1.0)", Timeout: time.Second}, clock.NewManual(t0))
	if err != nil {
		t.Fatal(err)
	}
	err = c.SendDirect(context.Background(), id.NewDiscordUser(1), msg)
	var f *notify.Failure
	if !errors.As(err, &f) || f.Kind != notify.KindTransient {
		t.Fatalf("%v", err)
	}
}

func TestCommandRegistrationInstallsForUsersAndGuildsAndWorksInDMsGuildsAndPrivateChannels(t *testing.T) {
	var path string
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request, rec recorded) {
		path = rec.Path + "?" + rec.Method
		respond(w, 200, `[]`)
	})
	cmds := []discord.Command{{Name: "eve-login", Description: "Link your EVE character"}}
	if err := r.c.RegisterCommands(context.Background(), "100", "", cmds); err != nil {
		t.Fatal(err)
	}
	if path != "/api/v10/applications/100/commands?PUT" {
		t.Fatalf("global registration went to %q", path)
	}
	if err := r.c.RegisterCommands(context.Background(), "100", "200", cmds); err != nil {
		t.Fatal(err)
	}
	if path != "/api/v10/applications/100/guilds/200/commands?PUT" {
		t.Fatalf("development registration went to %q", path)
	}
	raw, err := json.Marshal(discord.WireCommands(cmds))
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	_ = json.Unmarshal(raw, &got)
	if got[0]["type"] != float64(1) || !sameNumbers(got[0]["integration_types"], 0, 1) || !sameNumbers(got[0]["contexts"], 0, 1, 2) {
		t.Fatalf("%s", raw)
	}
}

func sameNumbers(v any, want ...float64) bool {
	list, _ := v.([]any)
	if len(list) != len(want) {
		return false
	}
	for i, w := range want {
		if list[i] != w {
			return false
		}
	}
	return true
}

func TestRegistrationRejectsBadIdentifiersBeforeTheNetwork(t *testing.T) {
	r := newRig(t, happy)
	for _, app := range []string{"", "abc", "1/../2"} {
		if err := r.c.RegisterCommands(context.Background(), app, "", nil); err == nil {
			t.Fatalf("application id %q accepted", app)
		}
	}
	if err := r.c.RegisterCommands(context.Background(), "100", "x y", nil); err == nil {
		t.Fatal("guild id accepted")
	}
	if len(r.requests()) != 0 {
		t.Fatal("reached the network")
	}
}

func TestConfigIsValidated(t *testing.T) {
	base, _ := url.Parse("https://discord.example.test/api/v10")
	for name, cfg := range map[string]discord.Config{
		"no token":        {BaseURL: base, UserAgent: "a", Timeout: time.Second},
		"no agent":        {BaseURL: base, Token: secret.New("t"), Timeout: time.Second},
		"no timeout":      {BaseURL: base, Token: secret.New("t"), UserAgent: "a"},
		"no base":         {Token: secret.New("t"), UserAgent: "a", Timeout: time.Second},
		"token with CRLF": {BaseURL: base, Token: secret.New("t\r\nX: y"), UserAgent: "a", Timeout: time.Second},
		"agent with CRLF": {BaseURL: base, Token: secret.New("t"), UserAgent: "a\r\nX: y", Timeout: time.Second},
		"non-http scheme": {BaseURL: &url.URL{Scheme: "ftp", Host: "x"}, Token: secret.New("t"), UserAgent: "a", Timeout: time.Second},
	} {
		if _, err := discord.NewClient(cfg, clock.NewManual(t0)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

func TestRegistrationCarriesOptionsChoicesAndAutocomplete(t *testing.T) {
	min1, max32 := int64(1), int64(4294967295)
	raw, err := json.Marshal(discord.WireCommands([]discord.Command{{Name: "eve-list-alerts", Description: "Show your alerts with current prices",
		Options: []discord.Option{
			{Name: "item", Description: "Item to watch", Type: discord.OptionString, Required: true, Autocomplete: true},
			{Name: "direction", Description: "Above or below", Type: discord.OptionInteger, Choices: []discord.OptionChoice{{Name: "above", Value: 0}, {Name: "below", Value: 1}}},
			{Name: "repeat", Description: "Repeat", Type: discord.OptionBoolean},
			{Name: "page", Description: "Page", Type: discord.OptionInteger, MinValue: &min1, MaxValue: &max32},
		}}, {Name: "eve-help", Description: "Help"}}))
	if err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Name    string
		Options []map[string]any
	}
	if err := json.Unmarshal(raw, &got); err != nil || len(got) != 2 || len(got[0].Options) != 4 || got[1].Options != nil {
		t.Fatalf("%v %s", err, raw)
	}
	item, dir, repeat, page := got[0].Options[0], got[0].Options[1], got[0].Options[2], got[0].Options[3]
	if item["type"] != float64(3) || item["required"] != true || item["autocomplete"] != true {
		t.Errorf("item: %v", item)
	}
	choices, _ := dir["choices"].([]any)
	if dir["type"] != float64(4) || len(choices) != 2 || choices[1].(map[string]any)["value"] != float64(1) || dir["required"] != nil && dir["required"] != false {
		t.Errorf("direction: %v", dir)
	}
	if repeat["type"] != float64(5) || page["min_value"] != float64(1) || page["max_value"] != float64(4294967295) {
		t.Errorf("repeat %v page %v", repeat, page)
	}
}
