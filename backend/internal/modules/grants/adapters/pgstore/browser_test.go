package pgstore_test

import (
	"net/http"
	"net/url"
	"testing"
)

func stateOf(t *testing.T, authorize string) string {
	t.Helper()
	u, err := url.Parse(authorize)
	if err != nil || u.Query().Get("state") == "" {
		t.Fatalf("no state in %q", authorize)
	}
	return u.Query().Get("state")
}

// codeFor plays the browser at the fake SSO: it opens the authorization URL and returns the code of
// the redirect back to the application.
func codeFor(t *testing.T, authorize string) string {
	t.Helper()
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Get(authorize)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("no code in redirect %v %v", loc, err)
	}
	return loc.Query().Get("code")
}
