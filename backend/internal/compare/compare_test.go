package compare_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/compare"
	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/httpwire"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/adapters/memory"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// toy is a small Go target: the Today service from G01 behind the frozen wire shapes, one source
// that reads a recorded ESI answer, and a direct message once an item is due within 15 minutes.
// It exists to prove the runner; it is not the production HTTP layer. The skew field turns it
// into a deliberately wrong target so the runner's detection can be checked.
type toy struct {
	t       *testing.T
	skew    string
	snoozes *memory.Snoozes
	told    map[string]bool
	randIDs bool
	wsOf    map[string]string
}

func newToy(t *testing.T, skew string) *toy {
	return &toy{t: t, skew: skew, snoozes: memory.NewSnoozes(), told: map[string]bool{}, wsOf: map[string]string{}}
}

type esiSource struct {
	env   *compare.Env
	alias string
	toy   *toy
}

func (s esiSource) Module() string { return "colonies" }

func (s esiSource) Items(ctx context.Context, _ actor.Actor) ([]attention.Item, error) {
	var out []attention.Item
	for _, ch := range s.env.Characters[s.alias] {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
			s.env.ESIURL(fmt.Sprintf("/latest/characters/%d/planets/", ch), nil), nil)
		if s.toy.skew == "noua" {
			req.Header["User-Agent"] = []string{""} // Go would otherwise add its own
		} else {
			req.Header.Set("User-Agent", "eve-companion-compare")
		}
		req.Header.Set("X-Compatibility-Date", "2025-09-30")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, attention.ErrUnavailable
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var planets []struct {
			ID      uint64 `json:"planet_id"`
			Expires int64  `json:"extractor_expires_unix_ms"`
		}
		if err := json.Unmarshal(body, &planets); err != nil {
			return nil, attention.ErrUnavailable
		}
		for _, p := range planets {
			due := clock.Millis(p.Expires)
			detail := "Restart it."
			out = append(out, attention.Item{
				Key: fmt.Sprintf("colonies:extractor:%d:%d", ch, p.ID), Source: "colonies", Band: attention.NeedsNow,
				Due: &due, Title: "An extractor stops soon", Detail: &detail, Link: "/app/colonies",
				Evidence: fmt.Sprintf("expiry=%d", p.Expires),
			})
			if p.Expires-int64(s.env.Clock.Now()) <= 15*60*1000 && !s.toy.told[s.alias] {
				s.toy.told[s.alias] = true
				if s.toy.skew != "nodm" {
					s.env.Discord.DirectMessage(s.alias, "An extractor stops soon")
				}
				if s.toy.skew == "twodms" {
					s.env.Discord.DirectMessage(s.alias, "An extractor stops soon")
				}
			}
		}
	}
	return out, nil
}

func (g *toy) workspaceID(env *compare.Env, alias string) string {
	if !g.randIDs {
		return env.Workspaces[alias]
	}
	if id, ok := g.wsOf[alias]; ok {
		return id
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	g.wsOf[alias] = hex.EncodeToString(b)
	return g.wsOf[alias]
}

func (g *toy) Do(ctx context.Context, env *compare.Env, req compare.Request) (compare.Response, error) {
	alias := req.As
	if g.skew == "leak" && alias == "pilot-b" {
		alias = "pilot-a"
	}
	a := actors.For(g.t, env.Workspaces[alias])
	svc := application.New([]application.Source{esiSource{env, alias, g}}, g.snoozes, env.Clock)
	switch {
	case req.Method == "GET" && req.Path == "/api/v1/me":
		b, _ := json.Marshal(map[string]any{"workspace": map[string]any{"id": g.workspaceID(env, req.As)}})
		return compare.Response{Status: 200, Body: b}, nil
	case req.Method == "GET" && req.Path == "/api/v1/today":
		v, err := svc.Overview(ctx, a)
		if err != nil {
			st, b := httpwire.EncodeError(err)
			return compare.Response{Status: st, Body: b}, nil
		}
		b, err := httpwire.EncodeView(v)
		if err != nil {
			return compare.Response{}, err
		}
		return compare.Response{Status: 200, Body: g.skewBody(b)}, nil
	case strings.HasPrefix(req.Path, "/api/v1/today/snoozes/"):
		key, _ := url.PathUnescape(strings.TrimPrefix(req.Path, "/api/v1/today/snoozes/"))
		var err error
		if req.Method == "PUT" {
			err = svc.Snooze(ctx, a, key)
		} else {
			err = svc.Unsnooze(ctx, a, key)
		}
		if err != nil {
			st, b := httpwire.EncodeError(err)
			return compare.Response{Status: st, Body: b}, nil
		}
		if g.skew == "status" {
			return compare.Response{Status: 204}, nil
		}
		return compare.Response{Status: 200, Body: []byte(`{}`)}, nil
	}
	return compare.Response{Status: 404, Body: []byte(`{"error":"not_found"}`)}, nil
}

func (g *toy) skewBody(b []byte) []byte {
	if g.skew != "unit" && g.skew != "dropfield" {
		return b
	}
	var v map[string]any
	_ = json.Unmarshal(b, &v)
	for _, list := range []string{"items", "snoozed"} {
		for _, it := range v[list].([]any) {
			m := it.(map[string]any)
			switch g.skew {
			case "unit":
				var n int64
				fmt.Sscan(m["due_unix_ms"].(string), &n)
				m["due_unix_ms"] = n
			case "dropfield":
				delete(m, "detail")
			}
		}
	}
	out, _ := json.Marshal(v)
	return out
}

func (g *toy) Facts(ctx context.Context, env *compare.Env) (map[string]any, error) {
	facts := map[string]any{}
	for alias, id := range env.Workspaces {
		a := actors.For(g.t, id)
		rows, err := g.snoozes.List(ctx, a)
		if err != nil {
			return nil, err
		}
		keys := []any{}
		for k := range rows {
			keys = append(keys, k)
		}
		facts["snoozed:"+alias] = keys
	}
	return facts, nil
}

func scenario(t *testing.T) compare.Scenario {
	t.Helper()
	var sc compare.Scenario
	cases.Load(t, "cases/compare/today-flow.json", &struct {
		*compare.Scenario
		Notes string `json:"notes"`
	}{&sc, ""})
	return sc
}

func run(t *testing.T, tg compare.Target) compare.Result {
	t.Helper()
	res, err := compare.Run(context.Background(), scenario(t), tg)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestTheSameBehaviourComparesEqualEvenWithDifferentIdentifiers(t *testing.T) {
	a := run(t, newToy(t, ""))
	b := newToy(t, "")
	b.randIDs = true // this target chooses its own workspace ids
	got := run(t, b)
	if d := compare.Diff(a, got); len(d) != 0 {
		t.Fatalf("a correct target differs only in generated identifiers:\n%s", strings.Join(d, "\n"))
	}
	// The scenario really exercised the world: one ESI call per read, one message, a snooze.
	var esi, dm int
	for _, e := range a.Effects {
		switch e.Kind {
		case "esi":
			esi++
			if !strings.Contains(e.Detail, "user_agent=true") || !strings.Contains(e.Detail, `compat_date="2025-09-30"`) {
				t.Errorf("an ESI call lacks the required headers: %s", e.Detail)
			}
		case "discord":
			dm++
		}
	}
	if esi != 5 || dm != 1 {
		t.Fatalf("effects: esi=%d dm=%d\n%v", esi, dm, a.Effects)
	}
	if len(a.Steps) != 6 || a.Steps[0].Body.(map[string]any)["workspace"].(map[string]any)["id"] != "<ws:pilot-a>" {
		t.Fatalf("steps: %+v", a.Steps)
	}
}

func TestEverySkewedTargetIsCaught(t *testing.T) {
	good := run(t, newToy(t, ""))
	for skew, want := range map[string]string{
		"unit":      "body differs",
		"dropfield": "body differs",
		"status":    "status 200 vs 204",
		"nodm":      "external effects differ",
		"twodms":    "external effects differ",
		"noua":      "external effects differ",
		"leak":      "body differs",
	} {
		t.Run(skew, func(t *testing.T) {
			d := compare.Diff(good, run(t, newToy(t, skew)))
			if len(d) == 0 {
				t.Fatalf("the skew %q went unnoticed", skew)
			}
			if !strings.Contains(strings.Join(d, "\n"), want) {
				t.Fatalf("skew %q: want a report containing %q, got\n%s", skew, want, strings.Join(d, "\n"))
			}
		})
	}
}

func TestUnknownWorkspaceInAScenarioIsAnError(t *testing.T) {
	sc := scenario(t)
	sc.Steps[0].Request.As = "nobody"
	if _, err := compare.Run(context.Background(), sc, newToy(t, "")); err == nil {
		t.Fatal("a step as an unseeded workspace was accepted")
	}
}

// Fixtures are synthetic by rule. This scan fails on anything shaped like a credential or a
// dump, anywhere under contracts/.
func TestFixturesHoldNoSecretsOrRealData(t *testing.T) {
	patterns := map[string]*regexp.Regexp{
		"JWT":               regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
		"bearer token":      regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/-]{16,}`),
		"private key":       regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),
		"Discord bot token": regexp.MustCompile(`[MNO][A-Za-z\d]{23,25}\.[\w-]{6}\.[\w-]{27,}`),
		"secret assignment": regexp.MustCompile(`(?i)"?(client_secret|refresh_token|access_token|bot_token|encryption_key)"?\s*[:=]\s*"[^"<]{8,}"`),
		"postgres url":      regexp.MustCompile(`postgres(ql)?://[^\s"]+:[^\s"@]+@`),
		"email address":     regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[a-z]{2,}`),
	}
	var scanned int
	root := cases.Root(t)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.Contains(p, "/rust-reference/") || strings.HasSuffix(p, ".rs") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		scanned++
		for name, re := range patterns {
			if m := re.FindString(string(b)); m != "" {
				// Do not print the match: if it is a real secret the log must not repeat it.
				t.Errorf("%s: looks like a %s", p, name)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 30 {
		t.Fatalf("scanned only %d files", scanned)
	}
	// Negative control: the patterns do match what they claim to.
	if !patterns["bearer token"].MatchString("Authorization: Bearer abcdefghijklmnop1234") ||
		!patterns["secret assignment"].MatchString(`"refresh_token": "abcdefghijk"`) ||
		!patterns["email address"].MatchString("someone@example.com") {
		t.Fatal("the secret patterns do not match their own examples")
	}
}

func TestABindThatPointsAtNothingIsAnError(t *testing.T) {
	sc := scenario(t)
	sc.Steps[0].Binds = map[string]string{"/workspace/missing": "pilot-a"}
	if _, err := compare.Run(context.Background(), sc, newToy(t, "")); err == nil {
		t.Fatal("a bind to an absent field was accepted")
	}
	sc = scenario(t)
	sc.Steps[0].Binds = map[string]string{"/workspace/id": "nobody"}
	if _, err := compare.Run(context.Background(), sc, newToy(t, "")); err == nil {
		t.Fatal("a bind to an unseeded workspace was accepted")
	}
}

// Two generated ids in one object must get the same aliases in every run, whatever order the
// runtime visits the fields in.
func TestAliasesDoNotDependOnMapOrder(t *testing.T) {
	sc := compare.Scenario{
		Seed:  compare.Seed{ClockUnixMs: 1, Workspaces: []compare.SeedWorkspace{{Alias: "pilot-a"}}},
		Steps: []compare.Step{{Name: "ids", Request: compare.Request{Method: "GET", Path: "/x", As: "pilot-a"}}},
	}
	body := func(a, b, c, d string) []byte {
		return []byte(fmt.Sprintf(`{"left":%q,"right":%q,"inner":{"x":%q,"y":%q}}`, a, b, c, d))
	}
	ids := []string{strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32), strings.Repeat("d", 32)}
	first, err := compare.Run(context.Background(), sc, fixedTarget{body(ids[0], ids[1], ids[2], ids[3])})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		// Same shape, other ids: a correct pair of runs must be equal every time.
		other := []string{strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32), strings.Repeat("4", 32)}
		got, err := compare.Run(context.Background(), sc, fixedTarget{body(other[0], other[1], other[2], other[3])})
		if err != nil {
			t.Fatal(err)
		}
		if d := compare.Diff(first, got); len(d) != 0 {
			t.Fatalf("run %d: %v", i, d)
		}
	}
}

type fixedTarget struct{ body []byte }

func (f fixedTarget) Do(context.Context, *compare.Env, compare.Request) (compare.Response, error) {
	return compare.Response{Status: 200, Body: f.body}, nil
}
func (fixedTarget) Facts(context.Context, *compare.Env) (map[string]any, error) {
	return map[string]any{}, nil
}
