package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The consent callback hands the browser's session to the grants module, which finishes the consent
// for the workspace of that session and nothing else. These cases close the G08 rows of the Rust
// grant callback tests (modules/accounts/src/http/grants_web_tests.rs).
func TestAConsentFinishesOnlyInTheBrowserThatStartedItAndTheRefusalHidesTheState(t *testing.T) {
	w := newColWorld(t, true)
	a := w.browserSignIn(t, pilot(colA, "Alpha"))
	_, ma := w.me(t, a)
	b := w.browserSignIn(t, pilot(90000002, "Bravo"))

	start := func() (callback string) {
		resp := w.post(t, "/api/v1/grants", fmt.Sprintf(`{"character_id":"%d","features":["colonies"]}`, colA), ma.CSRF, a)
		raw := body(t, resp)
		var started struct {
			URL string `json:"authorize_url"`
		}
		if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &started) != nil || started.URL == "" {
			t.Fatalf("consent start: %d %s", resp.StatusCode, raw)
		}
		return w.atSSO(t, started.URL, pilot(colA, "Alpha"))
	}
	grants := func() int {
		return w.count(t, `SELECT COUNT(*) FROM grants_grants WHERE character_id = $1`, int64(colA))
	}

	for name, cookie := range map[string]*http.Cookie{
		"no cookie":                        nil,
		"a cookie that is not a session":   {Name: "eve_session", Value: "not-a-real-session"},
		"the session of another workspace": b,
	} {
		back := start()
		var resp *http.Response
		if cookie == nil {
			resp = w.do(t, "GET", back, nil)
		} else {
			resp = w.do(t, "GET", back, nil, cookie)
		}
		text := body(t, resp)
		if resp.StatusCode != 400 || !strings.Contains(text, "same browser") {
			t.Fatalf("%s: %d %q", name, resp.StatusCode, text)
		}
		if state := stateOfCallback(back); state != "" && strings.Contains(text, state) {
			t.Fatalf("%s: the page shows the state", name)
		}
		if n := grants(); n != 0 {
			t.Fatalf("%s: %d grants were stored for a browser that did not start the consent", name, n)
		}
	}
	// The browser that started it finishes it.
	done := w.do(t, "GET", start(), nil, a)
	done.Body.Close()
	if done.StatusCode >= 400 || grants() != 1 {
		t.Fatalf("the starting browser could not finish: %d, %d grants", done.StatusCode, grants())
	}
}

func stateOfCallback(path string) string {
	_, rest, ok := strings.Cut(path, "state=")
	if !ok {
		return ""
	}
	s, _, _ := strings.Cut(rest, "&")
	return s
}
