package application

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

type fakeLadders struct {
	calls map[[2]uint64]int
	err   error
}

func (f *fakeLadders) Ladder(_ context.Context, station uint64, t id.Type) (market.DepthQuote, error) {
	if f.err != nil {
		return market.DepthQuote{}, f.err
	}
	f.calls[[2]uint64{station, uint64(t)}]++
	return market.DepthQuote{}, nil
}

type fakeVolumes struct {
	calls int
	err   error
}

func (f *fakeVolumes) Volume(context.Context, id.Type) (uint64, bool, error) {
	f.calls++
	return 2_000_000, true, f.err
}

func newFakeLadders() *fakeLadders { return &fakeLadders{calls: map[[2]uint64]int{}} }

func TestQuoteBookReadsEachLadderOncePerHubAndType(t *testing.T) {
	l := newFakeLadders()
	b := newQuoteBook(context.Background(), l, nil, HubSettings{Hubs: []uint64{10, 20}})
	for i := 0; i < 3; i++ {
		offers, err := b.offers(34, 5)
		if err != nil || len(offers) != 2 {
			t.Fatalf("offers: %v %v", len(offers), err)
		}
		if _, err := b.ladder(10, 34); err != nil {
			t.Fatal(err)
		}
	}
	if l.calls[[2]uint64{10, 34}] != 1 || l.calls[[2]uint64{20, 34}] != 1 {
		t.Fatalf("one read per hub and type: %v", l.calls)
	}
}

func TestQuoteBookOffersFollowTheOrderOfTheSettings(t *testing.T) {
	b := newQuoteBook(context.Background(), newFakeLadders(), nil, HubSettings{Hubs: []uint64{30, 10, 20}})
	offers, err := b.offers(34, 1)
	if err != nil {
		t.Fatal(err)
	}
	var got []uint64
	for _, o := range offers {
		got = append(got, o.Hub)
	}
	if len(got) != 3 || got[0] != 30 || got[1] != 10 || got[2] != 20 {
		t.Fatalf("hub order: %v", got)
	}
}

func TestQuoteBookReadsTheVolumeOnlyWithARateAndOnce(t *testing.T) {
	v := &fakeVolumes{}
	rate := int64(150)
	b := newQuoteBook(context.Background(), newFakeLadders(), v, HubSettings{Hubs: []uint64{10}, HaulingRate: &rate})
	for i := 0; i < 2; i++ {
		h, err := b.hauling(34)
		if err != nil || !h.VolumeKnown || h.UnitVolumeMicro != 2_000_000 {
			t.Fatalf("hauling: %+v %v", h, err)
		}
	}
	if v.calls != 1 {
		t.Fatalf("one volume read per type: %d", v.calls)
	}
	none := &fakeVolumes{}
	b = newQuoteBook(context.Background(), newFakeLadders(), none, HubSettings{Hubs: []uint64{10}})
	if h, err := b.hauling(34); err != nil || h.VolumeKnown || none.calls != 0 {
		t.Fatalf("with no rate hauling is not counted and nothing is read: %+v %v %d", h, err, none.calls)
	}
}

func TestQuoteBookFailedReadsFailTheCallAsUnavailable(t *testing.T) {
	l := newFakeLadders()
	l.err = errors.New("redis down")
	b := newQuoteBook(context.Background(), l, nil, HubSettings{Hubs: []uint64{10}})
	if _, err := b.offers(34, 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a failed ladder read is unavailable, never an empty book: %v", err)
	}
	rate := int64(1)
	b = newQuoteBook(context.Background(), newFakeLadders(), &fakeVolumes{err: errors.New("db down")}, HubSettings{Hubs: []uint64{10}, HaulingRate: &rate})
	if _, err := b.hauling(34); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a failed volume read is unavailable: %v", err)
	}
}
