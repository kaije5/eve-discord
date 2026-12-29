package domain_test

import (
	"strconv"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type ladderLevel struct {
	Price  string `json:"price"`
	Volume string `json:"volume"`
}

type ladderFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	MaxLevels  int    `json:"max_levels"`
	Cases      []struct {
		Name   string `json:"name"`
		Orders []struct {
			LocationID   string `json:"location_id"`
			IsBuy        bool   `json:"is_buy"`
			Price        string `json:"price"`
			VolumeRemain uint32 `json:"volume_remain"`
			MinVolume    uint32 `json:"min_volume"`
		} `json:"orders"`
		Expected []struct {
			LocationID    string        `json:"location_id"`
			Asks          []ladderLevel `json:"asks"`
			Bids          []ladderLevel `json:"bids"`
			AsksTruncated bool          `json:"asks_truncated"`
			BidsTruncated bool          `json:"bids_truncated"`
		} `json:"expected"`
	} `json:"cases"`
}

func sameLevels(t *testing.T, side string, got []domain.Level, want []ladderLevel) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d levels, want %d (%v)", side, len(got), len(want), got)
	}
	for i, w := range want {
		p, err := money.ParsePrice(w.Price)
		if err != nil {
			t.Fatal(err)
		}
		v, err := strconv.ParseUint(w.Volume, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if got[i].Price.Hundredths() != p.Hundredths() || got[i].Volume != v {
			t.Errorf("%s[%d] = %d x %d, want %d x %d", side, i, got[i].Price.Hundredths(), got[i].Volume, p.Hundredths(), v)
		}
	}
}

func TestSharedLadderCases(t *testing.T) {
	var f ladderFile
	cases.Load(t, "cases/market-depth/ladders.json", &f)
	if len(f.Cases) == 0 || f.MaxLevels != domain.MaxLevels {
		t.Fatalf("%d cases, max levels %d (the code keeps %d)", len(f.Cases), f.MaxLevels, domain.MaxLevels)
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var orders []domain.Order
			for _, o := range c.Orders {
				loc, err := strconv.ParseUint(o.LocationID, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				p, err := money.ParsePrice(o.Price)
				if err != nil {
					t.Fatal(err)
				}
				orders = append(orders, domain.Order{LocationID: loc, IsBuy: o.IsBuy, Price: p, VolumeRemain: o.VolumeRemain, MinVolume: o.MinVolume})
			}
			got := domain.Ladders(orders)
			if len(got) != len(c.Expected) {
				t.Fatalf("%d ladders, want %d", len(got), len(c.Expected))
			}
			for i, w := range c.Expected {
				loc, _ := strconv.ParseUint(w.LocationID, 10, 64)
				if got[i].LocationID != loc {
					t.Fatalf("location %d, want %d", got[i].LocationID, loc)
				}
				sameLevels(t, "asks", got[i].Asks, w.Asks)
				sameLevels(t, "bids", got[i].Bids, w.Bids)
				if got[i].AsksTruncated != w.AsksTruncated || got[i].BidsTruncated != w.BidsTruncated {
					t.Errorf("truncated = %v/%v, want %v/%v", got[i].AsksTruncated, got[i].BidsTruncated, w.AsksTruncated, w.BidsTruncated)
				}
			}
		})
	}
}

// Ladders agree with the best-price rows: the same locations, and the first level of each side is
// the row's best price and its volume is at most the row's total.
func TestLaddersAgreeWithTheBestPriceRows(t *testing.T) {
	p := func(h int64) money.Price { v, _ := money.NewPrice(h); return v }
	orders := []domain.Order{
		{LocationID: 1, IsBuy: false, Price: p(500), VolumeRemain: 3, MinVolume: 1},
		{LocationID: 1, IsBuy: false, Price: p(400), VolumeRemain: 2, MinVolume: 1},
		{LocationID: 1, IsBuy: true, Price: p(300), VolumeRemain: 7, MinVolume: 1},
		{LocationID: 1, IsBuy: true, Price: p(900), VolumeRemain: 7, MinVolume: 2},
		{LocationID: 2, IsBuy: true, Price: p(100), VolumeRemain: 1, MinVolume: 1},
	}
	best := domain.Aggregate(orders)
	lad := domain.Ladders(orders)
	if len(best) != len(lad) {
		t.Fatalf("%d rows, %d ladders", len(best), len(lad))
	}
	for i, row := range best {
		l := lad[i]
		if l.LocationID != row.LocationID {
			t.Fatal("location mismatch")
		}
		if (row.BestSell == nil) != (len(l.Asks) == 0) || (row.BestBuy == nil) != (len(l.Bids) == 0) {
			t.Fatalf("a side exists in one and not the other: %+v %+v", row, l)
		}
		if row.BestSell != nil && l.Asks[0].Price.Hundredths() != row.BestSell.Hundredths() {
			t.Error("best ask differs")
		}
		if row.BestBuy != nil && l.Bids[0].Price.Hundredths() != row.BestBuy.Hundredths() {
			t.Error("best bid differs")
		}
		var sell, buy uint64
		for _, x := range l.Asks {
			sell += x.Volume
		}
		for _, x := range l.Bids {
			buy += x.Volume
		}
		if sell != row.SellVolume || buy != row.BuyVolume {
			t.Errorf("volumes %d/%d, rows %d/%d", sell, buy, row.SellVolume, row.BuyVolume)
		}
	}
}
