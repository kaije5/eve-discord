package app

import (
	"net/url"
	"testing"
)

func TestTheDashboardLinkUsesOnlyTheOriginOfThePublicAddress(t *testing.T) {
	for public, want := range map[string]string{
		"https://eve.example":                "https://eve.example/app/",
		"https://eve.example/some/prefix/":   "https://eve.example/app/",
		"http://localhost:10000/":            "http://localhost:10000/app/",
		"https://eve.example/x?y=1#frag":     "https://eve.example/app/",
		"https://user:pw@eve.example:8443/p": "https://eve.example:8443/app/",
	} {
		u, err := url.Parse(public)
		if err != nil {
			t.Fatal(err)
		}
		if got := dashboardLink(u); got != want {
			t.Errorf("%s -> %s, want %s", public, got, want)
		}
	}
}
