package discord_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/adapters/discord"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

const (
	mine   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	lineID = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

var alice, bob = id.NewDiscordUser(1001), id.NewDiscordUser(2002)

type console struct {
	trips []application.TripView
	err   error
	calls []string
	wss   []string
}

func (c *console) OpenTrips(_ context.Context, a actor.Actor) ([]application.TripView, error) {
	c.wss = append(c.wss, a.Workspace().String())
	return c.trips, c.err
}

func (c *console) step(a actor.Actor, call string) (application.TripView, error) {
	c.calls = append(c.calls, call)
	c.wss = append(c.wss, a.Workspace().String())
	if c.err != nil {
		return application.TripView{}, c.err
	}
	name := "Tritanium"
	return application.TripView{Name: "Jita run", Phase: domain.InTransit, Lines: []application.LineView{
		{ID: lineID, TypeID: 34, TypeName: &name, Quantity: 50, Collected: 50, Delivered: 20}}}, nil
}

func (c *console) Collect(_ context.Context, a actor.Actor, line string, e, t uint64, ch application.Channel) (application.TripView, error) {
	return c.step(a, fmt.Sprintf("collect %s %d %d %s", line, e, t, ch))
}

func (c *console) Deliver(_ context.Context, a actor.Actor, line string, e, t uint64, ch application.Channel) (application.TripView, error) {
	return c.step(a, fmt.Sprintf("deliver %s %d %d %s", line, e, t, ch))
}

// workspaces knows only alice.
type workspaces struct{ err error }

func (w workspaces) FindDiscordWorkspace(_ context.Context, u id.DiscordUser) (id.Workspace, bool, error) {
	if w.err != nil {
		return id.Workspace{}, false, w.err
	}
	if u != alice {
		return id.Workspace{}, false, nil
	}
	ws, _ := id.ParseWorkspace(mine)
	return ws, true, nil
}

func text(r platform.Reply) string { return r.Title + " | " + strings.Join(r.Lines, " ") }

func trip(phase domain.Phase, lines ...application.LineView) application.TripView {
	return application.TripView{ID: "t", Name: "Jita run", Phase: phase, OriginLabel: "Jita", DestinationLabel: "Home", Lines: lines}
}

func line(id string, leg domain.Leg, qty, collected, delivered uint64, allocated bool) application.LineView {
	name := "Tritanium"
	return application.LineView{ID: id, Leg: leg, TypeID: 34, TypeName: &name, Quantity: qty, RequirementRef: "build A",
		Allocated: allocated, Collected: collected, Delivered: delivered}
}

func id32(n int) string { return fmt.Sprintf("%032x", n) }

func TestTheCardOffersCollectOnlyForLinesThatCanBeCollectedNowAndDeliverForGoodsInHand(t *testing.T) {
	card := discord.BuildCard([]application.TripView{trip(domain.PartiallyPickedUp,
		line(id32(1), domain.Outbound, 50, 50, 20, true), // 30 in hand to deliver
		line(id32(2), domain.Outbound, 10, 0, 0, false),  // not allocated: no button
		line(id32(3), domain.Outbound, 10, 0, 0, true),   // allocated: collect
		line(id32(4), domain.Return, 5, 0, 0, false))})   // return: collect without allocation
	want := []string{
		"trip:d:" + id32(1) + ":20:50",
		"trip:c:" + id32(3) + ":0:10",
		"trip:c:" + id32(4) + ":0:5",
	}
	if len(card.Buttons) != len(want) {
		t.Fatalf("buttons = %+v", card.Buttons)
	}
	for i, w := range want {
		if card.Buttons[i].CustomID != w {
			t.Errorf("button %d = %q, want %q", i, card.Buttons[i].CustomID, w)
		}
	}
	for _, s := range []string{"**Jita run** · partly collected", "[1.1] Deliver 30 × Tritanium to Home", "[1.2] Take 10 × Tritanium (build A)", "[1.4] Buy 5 × Tritanium (build A)"} {
		if !strings.Contains(card.Text, s) {
			t.Errorf("the card does not say %q:\n%s", s, card.Text)
		}
	}
	if got := card.Buttons[0].Label; got != "[1.1] Delivered 30 Tritanium" {
		t.Errorf("label = %q", got)
	}
}

func TestACancelledTripOnlyOffersDeliveryOfGoodsStillHeld(t *testing.T) {
	card := discord.BuildCard([]application.TripView{func() application.TripView {
		v := trip(domain.Cancelled, line(id32(1), domain.Outbound, 50, 50, 0, true), line(id32(2), domain.Return, 5, 0, 0, true))
		v.CustodyOpen = true
		return v
	}()})
	if len(card.Buttons) != 1 || !strings.HasPrefix(card.Buttons[0].CustomID, "trip:d:") {
		t.Fatalf("buttons = %+v", card.Buttons)
	}
	if !strings.Contains(card.Text, "Cancelled. These goods are still with you") {
		t.Fatal(card.Text)
	}
}

func TestAnEmptyCardSaysThereIsNothing(t *testing.T) {
	card := discord.BuildCard(nil)
	if !strings.Contains(card.Text, "no trips in progress") || len(card.Buttons) != 0 {
		t.Fatalf("%+v", card)
	}
}

func TestTheCardStaysWithinDiscordsLimitsAndSaysSoWhenItCutsLines(t *testing.T) {
	var lines []application.LineView
	for i := 0; i < 40; i++ {
		lines = append(lines, line(id32(i+1), domain.Return, 5, 0, 0, false))
	}
	card := discord.BuildCard([]application.TripView{trip(domain.Allocated, lines...)})
	if len(card.Buttons) != 25 || !strings.HasSuffix(card.Text, "More lines are on the web.\n") {
		t.Fatalf("%d buttons; ends %q", len(card.Buttons), card.Text[len(card.Text)-40:])
	}
	if n := utf8.RuneCountInString(card.Text); n > 1800 {
		t.Fatalf("text is %d characters", n)
	}
	// A long name never makes a label over 80 characters.
	long := line(id32(1), domain.Return, 5, 0, 0, false)
	name := strings.Repeat("é", 200)
	long.TypeName = &name
	if l := discord.BuildCard([]application.TripView{trip(domain.Allocated, long)}).Buttons[0].Label; utf8.RuneCountInString(l) != 80 {
		t.Fatalf("label has %d characters", utf8.RuneCountInString(l))
	}
	// Text alone also cuts: many trips with long names.
	var many []application.TripView
	for i := 0; i < 30; i++ {
		v := trip(domain.Draft)
		v.Name = strings.Repeat("n", 70)
		many = append(many, v)
	}
	c := discord.BuildCard(many)
	if n := utf8.RuneCountInString(c.Text); n > 1800 || !strings.HasSuffix(c.Text, "More lines are on the web.\n") {
		t.Fatalf("%d characters: %q", n, c.Text[len(c.Text)-30:])
	}
}

func TestTheCommandShowsTheCallersOwnTripsOnly(t *testing.T) {
	c := &console{trips: []application.TripView{trip(domain.Allocated, line(id32(1), domain.Return, 5, 0, 0, false))}}
	a := discord.New(c, workspaces{})
	r := a.Command(context.Background(), platform.Interaction{Kind: platform.KindCommand, User: alice, Command: "eve-trips"})
	if r.Title != "Your trips" || len(r.Buttons) != 1 || c.wss[0] != mine {
		t.Fatalf("%s %v", text(r), c.wss)
	}
	// Someone with no workspace sees an empty card and nothing is read or created.
	c.wss = nil
	r = a.Command(context.Background(), platform.Interaction{Kind: platform.KindCommand, User: bob, Command: "eve-trips"})
	if !strings.Contains(text(r), "no trips in progress") || len(c.wss) != 0 {
		t.Fatalf("%s %v", text(r), c.wss)
	}
}

func TestACommandFailureIsASafeSentence(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    *console
		w    workspaces
		want string
	}{
		{"console", &console{err: errors.New("pq: relation logistics_trips does not exist")}, workspaces{}, "unavailable right now"},
		{"workspace lookup", &console{}, workspaces{err: errors.New("dial tcp 10.0.0.7: refused")}, "unavailable right now"},
	} {
		r := discord.New(tc.c, tc.w).Command(context.Background(), platform.Interaction{User: alice, Command: "eve-trips"})
		if got := text(r); !strings.Contains(got, tc.want) || strings.Contains(got, "10.0.0.7") || strings.Contains(got, "logistics_trips") {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

func press(a *discord.Actions, user id.DiscordUser, customID string) platform.Reply {
	return a.Button(context.Background(), platform.Interaction{Kind: platform.KindComponent, User: user, CustomID: customID})
}

func TestAButtonConfirmsThroughTheSameConsoleInTheClickersWorkspace(t *testing.T) {
	c := &console{}
	a := discord.New(c, workspaces{})
	got := text(press(a, alice, "trip:c:"+lineID+":0:50"))
	if c.calls[0] != "collect "+lineID+" 0 50 discord" || c.wss[0] != mine {
		t.Fatalf("%v %v", c.calls, c.wss)
	}
	if !strings.Contains(got, "Recorded: 50 of 50 × Tritanium collected. Jita run is in transit.") {
		t.Fatal(got)
	}
	got = text(press(a, alice, "trip:d:"+lineID+":20:50"))
	if c.calls[1] != "deliver "+lineID+" 20 50 discord" || !strings.Contains(got, "Recorded: 20 of 50 × Tritanium delivered.") {
		t.Fatalf("%v %s", c.calls, got)
	}
}

func TestAStrangerOrAMalformedButtonChangesNothing(t *testing.T) {
	c := &console{}
	a := discord.New(c, workspaces{})
	for _, customID := range []string{
		"trip:c:" + lineID + ":0:50:9",                // too many parts
		"trip:c:" + lineID + ":0",                     // too few
		"trip:x:" + lineID + ":0:50",                  // unknown verb
		"trip:c:short:0:50",                           // not a line id
		"trip:c:" + strings.ToUpper(lineID) + ":0:50", // not lowercase hex
		"trip:c:" + lineID + ":-1:50",
		"trip:c:" + lineID + ":0:abc",
		"other:c:" + lineID + ":0:50",
	} {
		if got := text(press(a, alice, customID)); !strings.Contains(got, "was not found") {
			t.Errorf("%q: %s", customID, got)
		}
	}
	// A user with no workspace gets the same answer and nothing runs.
	if got := text(press(a, bob, "trip:c:"+lineID+":0:50")); !strings.Contains(got, "was not found") {
		t.Fatal(got)
	}
	if len(c.calls) != 0 {
		t.Fatalf("a refused button reached the console: %v", c.calls)
	}
}

func TestAButtonFailureIsAFixedSentenceThatSaysWhatToDo(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{application.ErrConflict, "changed since the message was sent. Run /eve-trips"},
		{application.ErrNotFound, "was not found"},
		{application.Unavailable(errors.New("boom 10.0.0.7")), "unavailable right now"},
		{errors.New("pq: relation logistics_lines"), "unavailable right now"},
		{application.Blocked("The exit report is stale. Confirm the exit again before dispatch."), "exit report is stale"},
		{application.Invalid("That is more than the line holds."), "more than the line holds"},
		{application.ErrPaused, "paused"},
	} {
		c := &console{err: tc.err}
		got := text(press(discord.New(c, workspaces{}), alice, "trip:c:"+lineID+":0:50"))
		if !strings.Contains(got, tc.want) || strings.Contains(got, "10.0.0.7") || strings.Contains(got, "logistics_lines") {
			t.Errorf("%v: %q", tc.err, got)
		}
	}
}

func TestTheModuleOwnsOnlyItsOwnButtonsAndCommand(t *testing.T) {
	a := discord.New(&console{}, workspaces{})
	if !a.OwnsButton("trip:c:x") || a.OwnsButton("acct:logout_yes:1:n") || a.OwnsButton("tripx:c") {
		t.Fatal("ownership is wrong")
	}
	if cmds := a.Commands(); len(cmds) != 1 || cmds[0].Name != "eve-trips" || cmds[0].Description != "Shows your trips in progress, with buttons to confirm collection and delivery." {
		t.Fatalf("%+v", cmds)
	}
}

// The same cargo on two trips is told apart by its reference, and every button's reference is in
// the text next to the row it belongs to.
func TestRepeatedCargoActionsHaveDistinctReferencesAndMatchingText(t *testing.T) {
	first := trip(domain.Allocated, line(id32(1), domain.Return, 5, 0, 0, false))
	second := trip(domain.Allocated, line(id32(2), domain.Return, 5, 0, 0, false))
	second.Name = "Other trip"
	card := discord.BuildCard([]application.TripView{first, second})
	if len(card.Buttons) != 2 || card.Buttons[0].Label == card.Buttons[1].Label || card.Buttons[0].CustomID == card.Buttons[1].CustomID {
		t.Fatalf("buttons %+v", card.Buttons)
	}
	for _, b := range card.Buttons {
		ref := strings.Fields(b.Label)[0]
		if !strings.Contains(card.Text, ref) {
			t.Fatalf("the reference %s is not in the text %q", ref, card.Text)
		}
	}
}
