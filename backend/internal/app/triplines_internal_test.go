package app

import (
	"errors"
	"fmt"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/trips"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
)

func TestLogisticsFailuresReachThePlannerAsTheKernelsOwn(t *testing.T) {
	cause := errors.New("pg: secret detail")
	cases := []struct {
		in   error
		want error
	}{
		{logapp.ErrNotFound, trips.ErrNotFound},
		{logapp.ErrConflict, trips.ErrConflict},
		{logapp.ErrPaused, trips.ErrPaused},
		{logapp.Unavailable(cause), trips.ErrUnavailable},
		{fmt.Errorf("wrapped: %w", logapp.ErrConflict), trips.ErrConflict},
	}
	for _, c := range cases {
		if got := tripError(c.in); !errors.Is(got, c.want) || errors.Is(got, cause) {
			t.Errorf("%v became %v, want %v", c.in, got, c.want)
		}
	}
	for in, want := range map[error]string{
		logapp.Blocked("This trip is cancelled."): "This trip is cancelled.",
		logapp.Invalid("Enter a quantity."):       "Enter a quantity.",
		&logapp.DoesNotFit{Fits: 40}:              "Only 40 of that item fit in this hold.",
	} {
		var r trips.Refused
		if got := tripError(in); !errors.As(got, &r) || string(r) != want {
			t.Errorf("%v became %v, want a refusal %q", in, got, want)
		}
	}
	if tripError(nil) != nil {
		t.Error("nil must stay nil")
	}
}
