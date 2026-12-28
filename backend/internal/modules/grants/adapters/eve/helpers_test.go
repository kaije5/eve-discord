package eve_test

import (
	"net/http"
	"net/url"
	"testing"
)

// follow plays the browser: it opens the authorization URL at the fake SSO and returns the code the
// redirect to the registered address carries.
func follow(t *testing.T, authorize string) string {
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
