package notify_test

import (
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
)

func TestFailureKindsKeepTheirMeaning(t *testing.T) {
	cases := []struct {
		f         *notify.Failure
		permanent bool
		ambiguous bool
	}{
		{notify.AppUninstalled(), true, false},
		{notify.Blocked(), true, false},
		{notify.Permanent("permission_denied"), true, false},
		{notify.RateLimited(7 * time.Second), false, false},
		{notify.Transient("discord error (503)"), false, false},
		{notify.Unconfirmed("the response was lost"), false, true},
	}
	for _, c := range cases {
		if c.f.IsPermanent() != c.permanent || c.f.IsAmbiguous() != c.ambiguous {
			t.Errorf("%v: permanent=%v ambiguous=%v", c.f.Kind, c.f.IsPermanent(), c.f.IsAmbiguous())
		}
		var err error = c.f
		var back *notify.Failure
		if !errors.As(err, &back) || back.Kind != c.f.Kind {
			t.Errorf("%v does not unwrap as a Failure", c.f.Kind)
		}
	}
	if got := notify.RateLimited(7 * time.Second).RetryAfter; got != 7*time.Second {
		t.Fatalf("retry after = %v", got)
	}
}
