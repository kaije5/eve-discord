package domain_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// ---- contracts/cases/contracts-rules ----------------------------------------------------------

type rulesFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	DayMs      int64  `json:"day_ms"`
	Statuses   []struct {
		Raw    string  `json:"raw"`
		Status *string `json:"status"`
	} `json:"statuses"`
	Perspectives []struct {
		Role   string `json:"role"`
		Price  string `json:"price"`
		Reward string `json:"reward"`
		IskIn  string `json:"isk_in"`
		IskOut string `json:"isk_out"`
	} `json:"perspectives"`
	Sides []struct {
		Role     string `json:"role"`
		Included bool   `json:"included"`
		Side     string `json:"side"`
	} `json:"sides"`
	Deadlines []struct {
		Name     string        `json:"name"`
		Kind     string        `json:"kind"`
		Status   string        `json:"status"`
		Expires  clock.Millis  `json:"expires_unix_ms"`
		Accepted *clock.Millis `json:"accepted_unix_ms"`
		Days     *uint32       `json:"days_to_complete"`
		Deadline *clock.Millis `json:"deadline_unix_ms"`
	} `json:"deadlines"`
	Phases []struct {
		Name     string        `json:"name"`
		Status   string        `json:"status"`
		Deadline *clock.Millis `json:"deadline_unix_ms"`
		Now      clock.Millis  `json:"now_unix_ms"`
		Phase    string        `json:"phase"`
	} `json:"phases"`
}

func hundredths(t *testing.T, s string) money.Price {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	p, err := money.NewPrice(n)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustRole(t *testing.T, s string) domain.Role {
	t.Helper()
	r, ok := domain.ParseRole(s)
	if !ok {
		t.Fatalf("role %q", s)
	}
	return r
}

func mustStatus(t *testing.T, s string) domain.Status {
	t.Helper()
	st, ok := domain.ParseStatus(s)
	if !ok {
		t.Fatalf("status %q", s)
	}
	return st
}

func TestSharedContractRules(t *testing.T) {
	var f rulesFile
	cases.Load(t, "cases/contracts-rules/rules.json", &f)
	if f.DayMs != int64(24*time.Hour/time.Millisecond) {
		t.Fatalf("day_ms = %d", f.DayMs)
	}
	for _, c := range f.Statuses {
		got, ok := domain.NormalizeStatus(c.Raw)
		switch {
		case c.Status == nil && ok:
			t.Errorf("%q folded to %v, want unknown", c.Raw, got)
		case c.Status != nil && (!ok || got.String() != *c.Status):
			t.Errorf("%q = %v (%v), want %s", c.Raw, got, ok, *c.Status)
		}
	}
	for _, c := range f.Perspectives {
		got := domain.PerspectiveOf(mustRole(t, c.Role), hundredths(t, c.Price), hundredths(t, c.Reward))
		if got.IskIn != hundredths(t, c.IskIn) || got.IskOut != hundredths(t, c.IskOut) {
			t.Errorf("%s: in %v out %v, want %s %s", c.Role, got.IskIn, got.IskOut, c.IskIn, c.IskOut)
		}
	}
	for _, c := range f.Sides {
		if got := domain.SideOf(mustRole(t, c.Role), c.Included); got.String() != c.Side {
			t.Errorf("%s included=%v: %v, want %s", c.Role, c.Included, got, c.Side)
		}
	}
	for _, c := range f.Deadlines {
		t.Run(c.Name, func(t *testing.T) {
			kind, ok := domain.ParseKind(c.Kind)
			if !ok {
				t.Fatal(c.Kind)
			}
			got := domain.DeadlineOf(kind, mustStatus(t, c.Status), c.Expires, c.Accepted, c.Days)
			if (got == nil) != (c.Deadline == nil) || (got != nil && *got != *c.Deadline) {
				t.Fatalf("deadline = %v, want %v", got, c.Deadline)
			}
		})
	}
	for _, c := range f.Phases {
		t.Run(c.Name, func(t *testing.T) {
			if got := domain.PhaseOf(mustStatus(t, c.Status), c.Deadline, c.Now); got.String() != c.Phase {
				t.Fatalf("phase = %v, want %s", got, c.Phase)
			}
		})
	}
}

// ---- contracts/cases/contracts-appraisal ------------------------------------------------------

type wireLevel struct {
	Price  string `json:"price"`
	Volume string `json:"volume"`
}

type wireQuote struct {
	State         string        `json:"state"`
	Freshness     string        `json:"freshness"`
	ObservedAt    *clock.Millis `json:"observed_at_unix_ms"`
	Asks          []wireLevel   `json:"asks"`
	Bids          []wireLevel   `json:"bids"`
	AsksTruncated bool          `json:"asks_truncated"`
	BidsTruncated bool          `json:"bids_truncated"`
}

type appraisalFile struct {
	Capability string `json:"capability"`
	Version    int    `json:"version"`
	Notes      string `json:"notes"`
	Cases      []struct {
		Name   string `json:"name"`
		IskIn  string `json:"isk_in"`
		IskOut string `json:"isk_out"`
		Lines  []struct {
			TypeID   uint32    `json:"type_id"`
			Quantity string    `json:"quantity"`
			Side     string    `json:"side"`
			Kind     string    `json:"kind"`
			Quote    wireQuote `json:"quote"`
		} `json:"lines"`
		Expected struct {
			Lines []struct {
				Status         string        `json:"status"`
				Basis          string        `json:"basis"`
				PricedQuantity string        `json:"priced_quantity"`
				Value          string        `json:"value"`
				LadderCut      bool          `json:"ladder_cut"`
				ObservedAt     *clock.Millis `json:"observed_at_unix_ms"`
			} `json:"lines"`
			ReceiveLiquidation string  `json:"receive_liquidation"`
			GiveReplacement    string  `json:"give_replacement"`
			Complete           bool    `json:"complete"`
			NetEstimate        *string `json:"net_estimate"`
		} `json:"expected"`
	} `json:"cases"`
}

func levels(t *testing.T, in []wireLevel) []market.DepthLevel {
	t.Helper()
	var out []market.DepthLevel
	for _, l := range in {
		p, err := money.ParsePrice(l.Price)
		if err != nil {
			t.Fatal(err)
		}
		v, err := strconv.ParseUint(l.Volume, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, market.DepthLevel{Price: p, Volume: v})
	}
	return out
}

func quoteOf(t *testing.T, w wireQuote) market.DepthQuote {
	t.Helper()
	switch w.State {
	case "not_collected":
		return market.NoPrices(market.NotCollected)
	case "unknown_location":
		return market.NoPrices(market.UnknownLocation)
	}
	q := market.DepthQuote{State: market.Quoted, ObservedAt: w.ObservedAt, Asks: levels(t, w.Asks), Bids: levels(t, w.Bids),
		AsksTruncated: w.AsksTruncated, BidsTruncated: w.BidsTruncated, Freshness: market.Freshness{Kind: market.Fresh}}
	if w.Freshness == "stale" {
		q.Freshness = market.Freshness{Kind: market.Stale, Age: 2 * time.Hour}
	}
	return q
}

func TestSharedAppraisalCases(t *testing.T) {
	var f appraisalFile
	cases.Load(t, "cases/contracts-appraisal/appraisal.json", &f)
	if len(f.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range f.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var lines []domain.PricedLine
			for _, l := range c.Lines {
				qty, err := strconv.ParseUint(l.Quantity, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				side, _ := domain.ParseSide(l.Side)
				kind, ok := domain.ParseItemKind(l.Kind)
				if !ok {
					t.Fatalf("kind %q", l.Kind)
				}
				lines = append(lines, domain.PricedLine{Input: domain.LineInput{Type: id.Type(l.TypeID), Quantity: qty, Side: side, Kind: kind}, Quote: quoteOf(t, l.Quote)})
			}
			got := domain.Appraise(lines, hundredths(t, c.IskIn), hundredths(t, c.IskOut))
			want := c.Expected
			if len(got.Lines) != len(want.Lines) {
				t.Fatalf("%d lines, want %d", len(got.Lines), len(want.Lines))
			}
			for i, w := range want.Lines {
				g := got.Lines[i]
				if g.Status.String() != w.Status || g.Basis.String() != w.Basis || strconv.FormatUint(g.PricedQuantity, 10) != w.PricedQuantity ||
					strconv.FormatInt(g.Value.Hundredths(), 10) != w.Value || g.LadderCut != w.LadderCut {
					t.Errorf("line %d = %+v, want %+v", i, g, w)
				}
				if (g.ObservedAt == nil) != (w.ObservedAt == nil) || (g.ObservedAt != nil && *g.ObservedAt != *w.ObservedAt) {
					t.Errorf("line %d observed %v, want %v", i, g.ObservedAt, w.ObservedAt)
				}
			}
			if strconv.FormatInt(got.ReceiveLiquidation.Hundredths(), 10) != want.ReceiveLiquidation || strconv.FormatInt(got.GiveReplacement.Hundredths(), 10) != want.GiveReplacement {
				t.Errorf("subtotals %d/%d, want %s/%s", got.ReceiveLiquidation.Hundredths(), got.GiveReplacement.Hundredths(), want.ReceiveLiquidation, want.GiveReplacement)
			}
			if got.Complete != want.Complete {
				t.Errorf("complete = %v", got.Complete)
			}
			switch {
			case want.NetEstimate == nil && got.NetEstimate != nil:
				t.Errorf("estimate %d, want none", got.NetEstimate.Hundredths())
			case want.NetEstimate != nil && (got.NetEstimate == nil || strconv.FormatInt(got.NetEstimate.Hundredths(), 10) != *want.NetEstimate):
				t.Errorf("estimate %v, want %s", got.NetEstimate, *want.NetEstimate)
			}
		})
	}
}
