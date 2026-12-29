package application

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
)

const (
	// attentionHorizon: an extractor is shown from this long before its program ends.
	attentionHorizon = 24 * time.Hour
	attentionLink    = "/app/colonies"
)

// Overviewer is what the Today source needs: the colonies of one workspace.
type Overviewer interface {
	Overview(ctx context.Context, a actor.Actor) (Overview, error)
}

// Attention is colonies' source for the Today page (ADR 0039): extractor programs that end within
// a day or already ended, and colony conditions the pilot can fix. Items are derived from the
// current layouts, so an extractor that a sync shows restarted simply stops being listed.
type Attention struct {
	console Overviewer
	clk     clock.Clock
}

// NewAttention returns the source.
func NewAttention(console Overviewer, clk clock.Clock) *Attention {
	return &Attention{console: console, clk: clk}
}

// Module names the source in Today's report.
func (*Attention) Module() string { return "colonies" }

// Items reads the actor's colonies. A switched-off module is attention.ErrDisabled; anything else
// that goes wrong is attention.ErrUnavailable with no cause text.
func (a *Attention) Items(ctx context.Context, act actor.Actor) ([]attention.Item, error) {
	o, err := a.console.Overview(ctx, act)
	switch {
	case err == nil:
		return AttentionItems(o, a.clk.Now()), nil
	case errors.Is(err, colonies.ErrDisabled):
		return nil, attention.ErrDisabled
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, err
	}
	return nil, attention.ErrUnavailable
}

func flagSentence(f colonies.Flag) (string, bool) {
	switch f.Kind {
	case colonies.UnroutedExtractor:
		return "An extractor has no route out, so its output goes nowhere.", true
	case colonies.MissingInputKind:
		return "A factory is missing an input.", true
	case colonies.StaleLayout:
		return "The layout is out of date; the next sync refreshes it.", true
	}
	// Model limits the pilot cannot act on, and an expiry the extractor item already shows.
	return "", false
}

// rustName is the name the Rust reference printed for a flag. It feeds the evidence fingerprint,
// which is stored with a snooze: keeping the text keeps a snooze matching across the cutover.
func rustName(f colonies.Flag) string {
	switch f.Kind {
	case colonies.UnroutedExtractor:
		return "UnroutedExtractor"
	case colonies.MissingInputKind:
		return fmt.Sprintf("MissingInput(TypeId(%d))", uint32(f.Type))
	case colonies.UnknownRecipe:
		return "UnknownRecipe"
	case colonies.StorageUncertain:
		return "StorageUncertain"
	case colonies.StaleLayout:
		return "StaleLayout"
	case colonies.ExtractorExpired:
		return "ExtractorExpired"
	}
	return ""
}

// flagsFingerprint is a bounded fingerprint of the sorted flags: the full list can hold one entry
// per missing input type and would not fit the 200-character evidence column. FNV-1a, so it never
// changes between toolchains.
func flagsFingerprint(flags []colonies.Flag) string {
	hash := uint64(0xcbf29ce484222325)
	for _, f := range flags {
		for _, b := range []byte(rustName(f) + ";") {
			hash ^= uint64(b)
			hash *= 0x100000001b3
		}
	}
	return fmt.Sprintf("flags=%d:%016x", len(flags), hash)
}

// AttentionItems are the items of an overview at now.
func AttentionItems(o Overview, now clock.Millis) []attention.Item {
	var items []attention.Item
	for _, c := range o.Colonies {
		place := strconv.FormatUint(c.Character.Get(), 10) + ":" + strconv.FormatUint(c.PlanetID, 10)
		for _, pin := range c.Pins {
			if pin.Expiry == nil || *pin.Expiry > now.Plus(attentionHorizon) {
				continue
			}
			expiry := *pin.Expiry
			ended := expiry <= now
			title, state := "An extractor on a "+c.PlanetType+" planet stops soon", "ending"
			if ended {
				title, state = "An extractor on a "+c.PlanetType+" planet has stopped", "ended"
			}
			detail := "Restart its program in game. This clears itself after the next colony sync shows it running."
			observed := c.ObservedAt
			items = append(items, attention.Item{
				Key: "colonies:extractor:" + place + ":" + strconv.FormatUint(pin.PinID, 10), Source: "colonies",
				Band: attention.NeedsNow, Rank: 0, Due: &expiry, Title: title, Detail: &detail, Link: attentionLink,
				ObservedAt: &observed, Evidence: "expiry=" + strconv.FormatInt(int64(expiry), 10) + ";" + state,
			})
		}
		var words []colonies.Flag
		for _, f := range c.Flags {
			if _, ok := flagSentence(f); ok {
				words = append(words, f)
			}
		}
		if len(words) == 0 {
			continue
		}
		sortFlags(words)
		var detail string
		last := ""
		for _, f := range words {
			s, _ := flagSentence(f)
			if s == last {
				continue
			}
			if detail != "" {
				detail += " "
			}
			detail += s
			last = s
		}
		observed := c.ObservedAt
		items = append(items, attention.Item{
			Key: "colonies:flags:" + place, Source: "colonies", Band: attention.WorthALook, Rank: 5,
			Title: "A colony on a " + c.PlanetType + " planet needs a look", Detail: &detail, Link: attentionLink,
			ObservedAt: &observed, Evidence: flagsFingerprint(words),
		})
	}
	return items
}

func sortFlags(f []colonies.Flag) {
	for i := 1; i < len(f); i++ {
		for j := i; j > 0 && f[j].Less(f[j-1]); j-- {
			f[j], f[j-1] = f[j-1], f[j]
		}
	}
}
