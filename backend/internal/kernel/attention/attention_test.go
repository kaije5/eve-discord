package attention_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
)

func TestBandsOrderMostUrgentFirstAndKeepTheirWireNames(t *testing.T) {
	if !(attention.NeedsNow < attention.Blocked && attention.Blocked < attention.WorthALook) {
		t.Fatal("bands are not ordered most urgent first")
	}
	for _, b := range []attention.Band{attention.NeedsNow, attention.Blocked, attention.WorthALook} {
		got, ok := attention.ParseBand(b.String())
		if !ok || got != b {
			t.Errorf("%v does not round-trip through its wire name %q", b, b.String())
		}
	}
	if _, ok := attention.ParseBand("urgent"); ok {
		t.Error("an unknown band name was accepted")
	}
}

func TestErrorTextIsSafeToShow(t *testing.T) {
	for _, e := range []error{attention.ErrNotFound, attention.ErrTooMany, attention.ErrTodayDown, attention.ErrDisabled, attention.ErrUnavailable} {
		if e.Error() == "" {
			t.Errorf("%T has no text", e)
		}
	}
}
