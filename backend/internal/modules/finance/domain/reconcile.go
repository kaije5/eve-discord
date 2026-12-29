package domain

import "github.com/kaije5/eve-discord/backend/internal/kernel/id"

// transactionContext is the only journal context type that ties a row to a market transaction.
const transactionContext = "market_transaction_id"

type feeKey struct {
	c  id.Character
	id uint64
}

type fees struct {
	tax    *int64
	broker *int64 // nil until a broker fee row is seen: a transaction row alone proves nothing
}

func add(p *int64, v int64) *int64 {
	var base int64
	if p != nil {
		base = *p
	}
	s := saturatingAdd(base, v)
	return &s
}

func feeIndex(journal []JournalRow) map[feeKey]*fees {
	index := map[feeKey]*fees{}
	for _, row := range journal {
		if row.ContextIDType == nil || *row.ContextIDType != transactionContext || row.ContextID == nil {
			continue
		}
		// Fees leave the wallet as negative amounts; a positive one is a refund-like oddity and is
		// not counted as a negative fee.
		paid := int64(0)
		if row.Amount < 0 {
			paid = -row.Amount
			if row.Amount == -1<<63 {
				paid = 1<<63 - 1
			}
		}
		k := feeKey{row.Character, *row.ContextID}
		e := index[k]
		if e == nil {
			e = &fees{}
			index[k] = e
		}
		switch row.Kind {
		case TransactionTax:
			e.tax = add(e.tax, paid)
		case BrokersFee:
			e.broker = add(e.broker, paid)
		}
	}
	return index
}

// Rows turns a stored snapshot into the rows Settle works on, matching wallet journal rows to the
// transactions they belong to. Proceeds always come from the sale itself; a journal
// market_transaction row is only a witness, never added on top.
func Rows(snap Snapshot) ([]LotRow, []SaleRow) {
	index := feeIndex(snap.Journal)
	journalAmount := map[feeKey]int64{}
	for _, r := range snap.Journal {
		if r.Kind == MarketTransaction {
			journalAmount[feeKey{r.Character, r.JournalID}] = r.Amount
		}
	}
	lots := make([]LotRow, 0, len(snap.Lots))
	for _, l := range snap.Lots {
		fee := l.Fees
		if l.Origin == Wallet && l.Character != nil && l.SourceRef != nil {
			if f := index[feeKey{*l.Character, *l.SourceRef}]; f != nil && f.broker != nil {
				fee = *f.broker
			}
		}
		lots = append(lots, LotRow{ID: l.ID, TypeID: l.TypeID, Quantity: l.Quantity, UnitCost: l.UnitCost, Fees: fee, AcquiredAt: int64(l.AcquiredAt)})
	}
	sales := make([]SaleRow, 0, len(snap.Sales))
	for _, s := range snap.Sales {
		var key *feeKey
		if s.Origin == Wallet && s.Character != nil && s.SourceRef != nil {
			key = &feeKey{*s.Character, *s.SourceRef}
		}
		mismatch := false
		if key != nil && s.JournalRef != nil {
			if amount, ok := journalAmount[feeKey{key.c, *s.JournalRef}]; ok {
				mismatch = !equalsProduct(amount, s.UnitPrice, s.Quantity)
			}
		}
		var journalFees *int64
		if key != nil {
			if f := index[*key]; f != nil && f.tax != nil {
				total := *f.tax
				if f.broker != nil {
					total = saturatingAdd(total, *f.broker)
				}
				journalFees = &total
			}
		}
		// Telemetry first; the pilot's figure only fills a gap and never replaces it.
		fee := journalFees
		if fee == nil {
			fee = s.FeesManual
		}
		sales = append(sales, SaleRow{ID: s.ID, TypeID: s.TypeID, Quantity: s.Quantity, UnitPrice: s.UnitPrice, Fees: fee,
			JournalMismatch: mismatch, SoldAt: int64(s.SoldAt)})
	}
	return lots, sales
}
