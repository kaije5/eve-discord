package application_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

// The page needs the pilot's own lists to offer "remove" and "show again": a hidden blueprint is in
// no row, so only this read can name it.
func TestTheWatchlistAndTheHiddenBlueprintsCanBeReadBack(t *testing.T) {
	w := whatPaysBest(t)
	w.watchable(1008, 2008, mat(trit, 10))
	l, err := w.profit.Lists(bg, w.a)
	if err != nil || len(l.Watch) != 0 || len(l.Hidden) != 0 {
		t.Fatalf("nothing chosen yet: %+v %v", l, err)
	}
	if err := w.profit.Watch(bg, w.a, application.ProfitWatchItem{Product: 1008, AssumedME: 4, AssumedTE: 6}); err != nil {
		t.Fatal(err)
	}
	if err := w.profit.Hide(bg, w.a, 2002); err != nil {
		t.Fatal(err)
	}
	l, err = w.profit.Lists(bg, w.a)
	if err != nil || len(l.Watch) != 1 || l.Watch[0].Product != 1008 || l.Watch[0].AssumedME != 4 || l.Watch[0].AssumedTE != 6 ||
		len(l.Hidden) != 1 || l.Hidden[0] != id.Type(2002) {
		t.Fatalf("lists: %+v %v", l, err)
	}
}
