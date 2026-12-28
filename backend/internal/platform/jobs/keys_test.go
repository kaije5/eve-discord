package jobs_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

func TestKeysAreNamespacedAndMatchTheRustLayout(t *testing.T) {
	k, err := jobs.NewKeys("eve")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		k.Stream(jobs.MarketOrders):  "eve:jobs:market:orders",
		k.Stream(jobs.Notifications): "eve:jobs:notifications",
		k.DeadLetter():               "eve:jobs:dead-letter",
		k.Delayed():                  "eve:jobs:delayed",
		k.Lease("job:abc"):           "eve:lock:job:abc",
		k.Epoch():                    "eve:epoch",
		k.StreamPrefix():             "eve:",
	}
	for got, exp := range want {
		if got != exp {
			t.Errorf("%q, want %q", got, exp)
		}
	}
}

func TestAnEmptyNamespaceIsRefused(t *testing.T) {
	for _, ns := range []string{"", "   "} {
		if _, err := jobs.NewKeys(ns); err == nil {
			t.Errorf("namespace %q accepted", ns)
		}
	}
}
