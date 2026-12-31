package pgstore_test

import (
	"context"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	ktrips "github.com/kaije5/eve-discord/backend/internal/kernel/trips"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
)

// tripPort is the logistics side of an accept: one open trip with two holds. Like logistics, it
// refuses a new line once the trip is under way; it records a line in the delivered-lines fake too,
// so planning can read back what is on a trip.
type tripPort struct {
	mu      sync.Mutex
	rig     *rig
	version uint64
	added   []ktrips.NewReturnLine
	calls   int
	refuse  error // returned by the next AddReturnLine, then cleared
	sealed  bool  // the trip is in transit: no more lines
	hold    string
}

func (p *tripPort) OpenTrips(context.Context, actor.Actor) ([]ktrips.OpenTrip, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sealed {
		return nil, nil
	}
	return []ktrips.OpenTrip{{ID: "trip-1", Name: "Jita run", Version: p.version, DestinationLabel: "Jita", Holds: []ktrips.Hold{
		{ID: "hold-ore", Name: "Ore bay", Specialised: true, Accepted: []id.Type{mineral + 1000}},
		{ID: "hold-main", Name: "Cargo"}}}}, nil
}

func (p *tripPort) AddReturnLine(_ context.Context, _ actor.Actor, trip string, version uint64, l ktrips.NewReturnLine) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.refuse != nil {
		err := p.refuse
		p.refuse = nil
		return err
	}
	if p.sealed {
		return ktrips.Refused("That trip is already under way, so it takes no new line.")
	}
	if trip != "trip-1" {
		return ktrips.ErrNotFound
	}
	if version != p.version {
		return ktrips.ErrConflict
	}
	p.version++
	p.hold = l.HoldID
	p.added = append(p.added, l)
	p.rig.trips.set("line-"+l.RequirementRef, l.RequirementRef, l.TypeID, l.Quantity, 0)
	return nil
}

func withTrips(r *treeRig) *tripPort {
	p := &tripPort{rig: r.rig, version: 4}
	r.trees = r.newTrees(func(d *application.TreeDeps) { d.TripLines = p })
	return p
}

func parentLine(t *testing.T, r *treeRig, parent id.Type, typ id.Type) (application.GoalView, application.LinePosition) {
	t.Helper()
	g := goalOf(t, must(r.svc.Overview(context.Background(), r.a)), parent)
	return g, line(t, g, typ)
}

func TestAcceptingABuyCommitsThePurchaseAndPutsOneReturnLineOnTheTrip(t *testing.T) {
	r := setupTrees(t)
	port := withTrips(r)
	ctx := context.Background()
	v := rootOnly(t, r)
	g, l := parentLine(t, r, hull, mineral)

	v, err := r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-1", 4, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(port.added) != 1 {
		t.Fatalf("one line on the trip: %+v", port.added)
	}
	got := port.added[0]
	if got.TypeID != mineral || got.Quantity != 6 || got.RequirementRef != application.RequirementRef(g.ID, l.LineNo, l.Revision) {
		t.Fatalf("no quantity or type is typed; they come from the suggestion: %+v", got)
	}
	if got.HoldID != "hold-main" {
		t.Fatalf("the default hold is the first that accepts the item: %q", got.HoldID)
	}
	g, _ = parentLine(t, r, hull, mineral)
	if len(ofKind(g, application.Shopping, application.Committed)) != 1 {
		t.Fatalf("the shopping suggestion is committed: %+v", g.Suggestions)
	}
	if n := nodeOf(t, v, mineral); n.CommittedNotOnTrip {
		t.Fatalf("it is on a trip now: %+v", n)
	}
}

func TestRepeatingAnAcceptAddsNothingEvenAfterTheTripIsUnderWay(t *testing.T) {
	r := setupTrees(t)
	port := withTrips(r)
	ctx := context.Background()
	v := rootOnly(t, r)
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-1", 4, ""); err != nil {
		t.Fatal(err)
	}
	port.sealed = true // logistics now refuses any line, a repeat of the same one included
	callsBefore := port.calls
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-1", 4, ""); err != nil {
		t.Fatalf("a replay must succeed: %v", err)
	}
	if port.calls != callsBefore || len(port.added) != 1 {
		t.Fatalf("a replay reads the line that is there and adds nothing: calls %d, lines %d", port.calls, len(port.added))
	}
}

func TestAnAcceptThatFailsAfterTheCommitIsFlaggedAndCompletedByRepeating(t *testing.T) {
	r := setupTrees(t)
	port := withTrips(r)
	ctx := context.Background()
	v := rootOnly(t, r)
	port.refuse = ktrips.Refused("Only 3 of that item fit in this hold.")

	_, err := r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-1", 4, "hold-main")
	if !isInvalid(err) || err.Error() != "Only 3 of that item fit in this hold." {
		t.Fatalf("logistics' own sentence reaches the pilot: %v", err)
	}
	g, _ := parentLine(t, r, hull, mineral)
	if len(ofKind(g, application.Shopping, application.Committed)) != 1 || len(port.added) != 0 {
		t.Fatalf("committed, no line: %+v lines %+v", g.Suggestions, port.added)
	}
	v = must(r.trees.Get(ctx, r.a, v.ID))
	if n := nodeOf(t, v, mineral); !n.CommittedNotOnTrip {
		t.Fatalf("the view says the commitment has no trip line: %+v", n)
	}
	// Repeating the accept completes it, with one line.
	v, err = r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-1", 4, "hold-main")
	if err != nil || len(port.added) != 1 || nodeOf(t, v, mineral).CommittedNotOnTrip {
		t.Fatalf("repeat: %v, lines %d", err, len(port.added))
	}
}

func TestAPartUsedByTwoBuiltPartsGetsOneLinePerParentLine(t *testing.T) {
	r := setupTrees(t)
	port := withTrips(r)
	ctx := context.Background()
	v := must(r.trees.Create(ctx, r.a, spec(true)))
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, shared, "trip-1", 4, ""); err != nil {
		t.Fatal(err)
	}
	if len(port.added) != 2 || port.added[0].RequirementRef == port.added[1].RequirementRef {
		t.Fatalf("the hull and the component each have their own reference: %+v", port.added)
	}
	if port.added[0].Quantity+port.added[1].Quantity != 12 {
		t.Fatalf("together they carry the whole demand: %+v", port.added)
	}
}

func TestAnAcceptRefusesWhatIsNotABoughtPartOrCannotReachATrip(t *testing.T) {
	r := setupTrees(t)
	ctx := context.Background()
	v := must(r.trees.Create(ctx, r.a, spec(true)))
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-1", 4, ""); !isErr(err, application.ErrUnavailable) {
		t.Fatalf("no trip port wired: %v", err)
	}
	withTrips(r)
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, component, "trip-1", 4, ""); !isInvalid(err) {
		t.Fatalf("a built part is not bought: %v", err)
	}
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, id.Type(999), "trip-1", 4, ""); !isInvalid(err) {
		t.Fatalf("a part that is not in the tree: %v", err)
	}
	if _, err := r.trees.AcceptBuy(ctx, r.b, v.ID, mineral, "trip-1", 4, ""); !isErr(err, application.ErrNotFound) {
		t.Fatalf("another workspace's tree: %v", err)
	}
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-9", 4, ""); !isErr(err, application.ErrNotFound) {
		t.Fatalf("a trip that is not there: %v", err)
	}
	if _, err := r.trees.AcceptBuy(ctx, r.a, v.ID, mineral, "trip-1", 99, ""); !isErr(err, application.ErrConflict) {
		t.Fatalf("a trip that moved: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM planning_suggestions WHERE status = 'committed' AND type_id = $1`, int64(component)); n != 0 {
		t.Fatalf("nothing built was committed: %d", n)
	}
}
