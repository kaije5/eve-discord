package application_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

func TestErrorTextIsSafeToShow(t *testing.T) {
	for _, e := range []error{
		application.Invalid("bad"), application.ErrNotFound, application.ErrConflict, &application.Exceeds{Available: 3},
		application.ErrSuggestionsOff, application.ErrUnavailable, application.Unavailable(errors.New("pq: relation planning_goals: sql detail")),
	} {
		text := e.Error()
		if text == "" || strings.Contains(strings.ToLower(text), "sql") || strings.Contains(text, "pq:") {
			t.Errorf("%T: %q", e, text)
		}
	}
	if !errors.Is(application.Unavailable(errors.New("x")), application.ErrUnavailable) {
		t.Error("a wrapped dependency failure is not ErrUnavailable")
	}
}

func TestExceedsNamesTheAvailableSurplus(t *testing.T) {
	if got := (&application.Exceeds{Available: 7}).Error(); got != "only 7 of delivered surplus can be exported" {
		t.Fatalf("%q", got)
	}
}
