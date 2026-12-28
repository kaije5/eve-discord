package domain_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type quoteFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Cases      []struct {
		Name   string `json:"name"`
		Orders []struct {
			LocationID   string `json:"location_id"`
			IsBuy        bool   `json:"is_buy"`
			Price        string `json:"price"`
			VolumeRemain uint32 `json:"volume_remain"`
			MinVolume    uint32 `json:"min_volume"`
		} `json:"orders"`
		Scope    string        `json:"scope"`
		Side     string        `json:"side"`
		Observed *clock.Millis `json:"observed_at_unix_ms"`
		Now      clock.Millis  `json:"now_unix_ms"`
		LimitMs  int64         `json:"freshness_limit_ms"`
		Expected struct {
			Price     *string       `json:"price"`
			Observed  *clock.Millis `json:"observed_at_unix_ms"`
			Freshness string        `json:"freshness"`
			AgeMs     *int64        `json:"age_ms"`
		} `json:"expected"`
	} `json:"cases"`
}

func parseScope(t *testing.T, s string) market.Scope {
	switch {
	case s == "region":
		return market.Region()
	case s == "npc_stations":
		return market.NPCStations()
	case strings.HasPrefix(s, "location:"):
		id, err := strconv.ParseUint(strings.TrimPrefix(s, "location:"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return market.Location(id)
	}
	t.Fatalf("bad scope %q", s)
	return market.Scope{}
}

func TestSharedQuoteCases(t *testing.T) {
	var f quoteFile
	cases.Load(t, "cases/market-quote/quotes.json", &f)
	if len(f.Cases) == 0 {
		t.Fatal("no cases")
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
			side := market.Sell
			if c.Side == "buy" {
				side = market.Buy
			}
			got := domain.Quote(orders, c.Observed, c.Now, time.Duration(c.LimitMs)*time.Millisecond, parseScope(t, c.Scope), side)
			switch {
			case got.Price == nil && c.Expected.Price != nil:
				t.Fatalf("no price, want %s", *c.Expected.Price)
			case got.Price != nil && (c.Expected.Price == nil || got.Price.String() != *c.Expected.Price):
				t.Fatalf("price %s want %v", got.Price, c.Expected.Price)
			}
			if (got.ObservedAt == nil) != (c.Expected.Observed == nil) || (got.ObservedAt != nil && *got.ObservedAt != *c.Expected.Observed) {
				t.Fatalf("observed_at %v want %v", got.ObservedAt, c.Expected.Observed)
			}
			if got.Freshness.Kind.String() != c.Expected.Freshness {
				t.Fatalf("freshness %v want %s", got.Freshness.Kind, c.Expected.Freshness)
			}
			if (c.Expected.AgeMs == nil) != (got.Freshness.Kind != market.Stale) || (c.Expected.AgeMs != nil && got.Freshness.Age.Milliseconds() != *c.Expected.AgeMs) {
				t.Fatalf("age %v want %v", got.Freshness.Age, c.Expected.AgeMs)
			}
		})
	}
}
