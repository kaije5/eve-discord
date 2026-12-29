package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const (
	now  = clock.Millis(1_800_000_000_000)
	hour = time.Hour
)

func colony(expiry *time.Duration, flags ...colonies.Flag) application.ColonyView {
	pin := application.PinView{PinID: 1, Type: 2848}
	if expiry != nil {
		e := now.Plus(*expiry)
		pin.Expiry = &e
	}
	return application.ColonyView{Character: id.NewCharacter(2112625428), PlanetID: 40000001, PlanetType: "barren",
		LastUpdate: now.Plus(-hour), ObservedAt: now.Plus(-hour), Pins: []application.PinView{pin}, Flags: flags}
}

func in(d time.Duration) *time.Duration { return &d }

func overview(c application.ColonyView) application.Overview {
	return application.Overview{Colonies: []application.ColonyView{c}}
}

func TestExtractorEndingWithinADayNeedsYouNowWithDueAndLink(t *testing.T) {
	items := application.AttentionItems(overview(colony(in(2*hour))), now)
	if len(items) != 1 {
		t.Fatalf("%d items", len(items))
	}
	i := items[0]
	if i.Band != attention.NeedsNow || i.Source != "colonies" || i.Link != "/app/colonies" || !strings.HasPrefix(i.Key, "colonies:extractor:") {
		t.Fatalf("%+v", i)
	}
	if i.Due == nil || *i.Due != now.Plus(2*hour) || i.ObservedAt == nil || *i.ObservedAt != now.Plus(-hour) {
		t.Fatalf("due %v observed %v", i.Due, i.ObservedAt)
	}
	if i.Key != "colonies:extractor:2112625428:40000001:1" {
		t.Fatalf("the key is part of the Today contract: %s", i.Key)
	}
}

func TestExtractorBeyondTheHorizonHasNoItem(t *testing.T) {
	if got := application.AttentionItems(overview(colony(in(30*hour))), now); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	if got := application.AttentionItems(overview(colony(nil)), now); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	// Exactly a day away is still shown; one millisecond beyond it is not.
	if got := application.AttentionItems(overview(colony(in(24*hour))), now); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	if got := application.AttentionItems(overview(colony(in(24*hour+time.Millisecond))), now); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestExpiredExtractorStaysWithNewEvidenceUntilASyncShowsARestart(t *testing.T) {
	ending := application.AttentionItems(overview(colony(in(hour))), now)
	expired := application.AttentionItems(overview(colony(in(-hour))), now)
	if len(expired) != 1 || expired[0].Key != ending[0].Key || expired[0].Evidence == ending[0].Evidence {
		t.Fatalf("ending %+v expired %+v", ending, expired)
	}
	// The proof: a sync shows the extractor restarted days ahead and the item is gone.
	if restarted := application.AttentionItems(overview(colony(in(72*hour))), now); len(restarted) != 0 {
		t.Fatalf("%+v", restarted)
	}
}

func TestUnroutedExtractorAndMissingInputAreWorthALook(t *testing.T) {
	items := application.AttentionItems(overview(colony(nil, colonies.Flag{Kind: colonies.UnroutedExtractor}, colonies.MissingInput(9))), now)
	if len(items) != 1 || items[0].Band != attention.WorthALook || !strings.HasPrefix(items[0].Key, "colonies:flags:") {
		t.Fatalf("%+v", items)
	}
	// Evidence is a bounded fingerprint; this exact text is kept stable so a stored snooze keeps
	// matching across an upgrade and across the cutover from the Rust backend.
	if items[0].Evidence != "flags=2:3378e268802bb4b5" {
		t.Fatalf("evidence %q", items[0].Evidence)
	}
}

func TestFlagsThePilotCannotActOnAreNotItems(t *testing.T) {
	got := application.AttentionItems(overview(colony(nil, colonies.Flag{Kind: colonies.StorageUncertain}, colonies.Flag{Kind: colonies.UnknownRecipe}, colonies.Flag{Kind: colonies.ExtractorExpired})), now)
	if len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestStaleLayoutIsWorthALook(t *testing.T) {
	items := application.AttentionItems(overview(colony(nil, colonies.Flag{Kind: colonies.StaleLayout})), now)
	if len(items) != 1 || items[0].Band != attention.WorthALook || items[0].Evidence != "flags=1:f7d0afd963165829" {
		t.Fatalf("%+v", items)
	}
}

func TestEvidenceStaysShortHoweverManyDistinctInputsAreMissing(t *testing.T) {
	var flags []colonies.Flag
	for i := 0; i < 200; i++ {
		flags = append(flags, colonies.MissingInput(id.Type(2000+i)))
	}
	items := application.AttentionItems(overview(colony(nil, flags...)), now)
	if len(items) != 1 || len(items[0].Evidence) > 64 {
		t.Fatalf("%+v", items)
	}
	// The same set in another order is the same evidence; a different set is not.
	reversed := make([]colonies.Flag, len(flags))
	for i, f := range flags {
		reversed[len(flags)-1-i] = f
	}
	again := application.AttentionItems(overview(colony(nil, reversed...)), now)
	fewer := application.AttentionItems(overview(colony(nil, flags[1:]...)), now)
	if items[0].Evidence != again[0].Evidence || items[0].Evidence == fewer[0].Evidence {
		t.Fatalf("%s / %s / %s", items[0].Evidence, again[0].Evidence, fewer[0].Evidence)
	}
	// The detail does not repeat one sentence 200 times.
	if d := *items[0].Detail; strings.Count(d, "A factory is missing an input.") != 1 {
		t.Fatalf("detail: %q", d)
	}
}

func TestMissingInputEvidenceMatchesTheRustFingerprint(t *testing.T) {
	items := application.AttentionItems(overview(colony(nil, colonies.MissingInput(9), colonies.MissingInput(3))), now)
	if len(items) != 1 || items[0].Evidence != "flags=2:7bc5783f2fd64ad3" {
		t.Fatalf("%+v", items)
	}
}

// ---- the Today source --------------------------------------------------------------------

type fixedOverview struct {
	o   application.Overview
	err error
}

func (f fixedOverview) Overview(context.Context, actor.Actor) (application.Overview, error) {
	return f.o, f.err
}

func TestSourceMapsAServiceStateToTodaysVocabulary(t *testing.T) {
	a := actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	clk := clock.NewManual(now)
	src := application.NewAttention(fixedOverview{o: overview(colony(in(hour)))}, clk)
	if src.Module() != "colonies" {
		t.Fatal(src.Module())
	}
	items, err := src.Items(context.Background(), a)
	if err != nil || len(items) != 1 {
		t.Fatalf("%v %v", items, err)
	}
	if _, err := application.NewAttention(fixedOverview{err: colonies.ErrDisabled}, clk).Items(context.Background(), a); !errors.Is(err, attention.ErrDisabled) {
		t.Fatalf("disabled: %v", err)
	}
	for _, e := range []error{colonies.ErrUnavailable, errors.New("pq: connection refused at 10.0.0.9")} {
		_, err := application.NewAttention(fixedOverview{err: e}, clk).Items(context.Background(), a)
		if !errors.Is(err, attention.ErrUnavailable) || strings.Contains(err.Error(), "10.0.0.9") {
			t.Fatalf("unavailable: %v", err)
		}
	}
}
