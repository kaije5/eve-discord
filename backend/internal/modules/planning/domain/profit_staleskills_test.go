package domain_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
)

func freshBidQuote() market.DepthQuote {
	return market.DepthQuote{
		State: market.Quoted, Freshness: market.Freshness{Kind: market.Fresh},
		Bids: []market.DepthLevel{{Price: mustPrice(100_00), Volume: 10}},
	}
}

func mustPrice(h int64) money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return p
}

// Fee rates read from skills older than their limit keep the exact fee but take the row out of the
// ranking: a skill change since the last sync could change the rate, so the figure is not fresh.
func TestStaleSkillsKeepTheFeeExactButMakeTheResultNotFresh(t *testing.T) {
	in := domain.SaleInput{Basis: domain.SaleInstant, Quote: freshBidQuote(), Units: 10,
		SalesTaxBP: money.Known(uint64(800))}
	fresh := domain.Sell(in)
	if fee, ok := fresh.Fees.Total(); !ok || fee.Hundredths() != 80_00 || !fresh.Net.Fresh() {
		t.Fatalf("fresh rates: fee %v ok %v net fresh %v", fee, ok, fresh.Net.Fresh())
	}
	in.RatesStale = true
	got := domain.Sell(in)
	fee, ok := got.Fees.Total()
	if !ok || fee.Hundredths() != 80_00 {
		t.Fatalf("the fee stays exact: %v %v", fee, ok)
	}
	if got.Fees.Fresh() || got.Net.Fresh() {
		t.Fatal("a fee from stale skills must not be fresh")
	}
	if net, ok := got.Net.Amount(); !ok || net.Hundredths() != 920_00 {
		t.Fatalf("net stays exact: %v %v", net, ok)
	}
	found := false
	for _, r := range got.Net.Reasons() {
		found = found || r == domain.ReasonStaleSkills
	}
	if !found {
		t.Fatalf("the net names stale_skills: %v", got.Net.Reasons())
	}
	if got.BeforeFees.Fresh() != fresh.BeforeFees.Fresh() {
		t.Fatal("profit before fees does not use the rates and keeps its freshness")
	}
}
