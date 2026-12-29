package application

import (
	"context"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
)

const (
	// MaxQuantity is the largest quantity of one record.
	MaxQuantity = 1_000_000_000_000
	maxNote     = 80
	// futureSlack lets a record be dated this far ahead to forgive clock skew, no further.
	futureSlack = 24 * 60 * 60 * 1000
	// author is written on manual rows; the console has no finer actor than the signed-in workspace.
	author = "web"
)

// Service is the finance console: validation of manual records, the views with the settlement
// applied, and the rule that a realized result needs both reconciled fees and a known cost basis.
// Nothing here moves goods or ISK.
type Service struct {
	store          Store
	clock          clock.Clock
	importsEnabled bool
}

// NewService builds the console. importsEnabled is only reported to the browser.
func NewService(store Store, c clock.Clock, importsEnabled bool) *Service {
	return &Service{store: store, clock: c, importsEnabled: importsEnabled}
}

func isk(text, message string) (int64, error) {
	p, err := money.ParsePrice(strings.TrimSpace(text))
	if err != nil {
		return 0, Invalid(message)
	}
	return p.Hundredths(), nil
}

func optionalISK(text *string, message string) (*int64, error) {
	if text == nil || strings.TrimSpace(*text) == "" {
		return nil, nil
	}
	v, err := isk(*text, message)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func quantity(v uint64) (uint64, error) {
	if v < 1 || v > MaxQuantity {
		return 0, Invalid("Enter a quantity of at least 1.")
	}
	return v, nil
}

func category(text string) (domain.Category, error) {
	c, ok := domain.ParseCategory(text)
	if !ok {
		return "", Invalid("Choose one of the listed activities.")
	}
	return c, nil
}

func note(text string) (string, error) {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > maxNote {
		return "", Invalid("Keep the note under 80 characters.")
	}
	return text, nil
}

func character(v uint64) (id.Character, error) {
	c := id.NewCharacter(v)
	if _, err := c.ToDB(); err != nil {
		return id.Character{}, Invalid("That character id is not valid.")
	}
	return c, nil
}

func optionalCharacter(v *uint64) (*id.Character, error) {
	if v == nil {
		return nil, nil
	}
	c, err := character(*v)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func location(v *uint64) *uint64 {
	if v == nil || *v == 0 {
		return nil
	}
	return v
}

// fits64 reports whether price*quantity is a valid signed 64-bit amount.
func fits64(price int64, quantity uint64) bool {
	return new(big.Int).Mul(big.NewInt(price), new(big.Int).SetUint64(quantity)).IsInt64()
}

func (s *Service) at(requested *clock.Millis) (clock.Millis, error) {
	now := s.clock.Now()
	if requested == nil {
		return now, nil
	}
	if *requested >= 0 && int64(*requested) <= int64(now)+futureSlack {
		return *requested, nil
	}
	return 0, Invalid("The date cannot be in the future.")
}

// AddLot records a purchase the pilot reports and returns its id.
func (s *Service) AddLot(ctx context.Context, a actor.Actor, r LotRequest) (string, error) {
	ch, err := optionalCharacter(r.CharacterID)
	if err != nil {
		return "", err
	}
	qty, err := quantity(r.Quantity)
	if err != nil {
		return "", err
	}
	unit, err := optionalISK(r.UnitCost, "Enter the price per unit, for example 5.25.")
	if err != nil {
		return "", err
	}
	fees, err := isk(r.Fees, "Enter the fees as an amount, for example 0.")
	if err != nil {
		return "", err
	}
	when, err := s.at(r.AcquiredAt)
	if err != nil {
		return "", err
	}
	cat, err := category(r.Category)
	if err != nil {
		return "", err
	}
	text, err := note(r.Note)
	if err != nil {
		return "", err
	}
	if unit != nil && !fits64(*unit, qty) {
		return "", Invalid("The total is too large.")
	}
	return s.store.AddLot(ctx, NewLot{Workspace: a.Workspace(), Character: ch, TypeID: r.TypeID, Quantity: qty, UnitCost: unit, Fees: fees,
		LocationID: location(r.LocationID), AcquiredAt: when, Category: cat, Note: text, Author: author, Now: s.clock.Now()})
}

// AddSale records a sale the pilot reports and returns its id.
func (s *Service) AddSale(ctx context.Context, a actor.Actor, r SaleRequest) (string, error) {
	ch, err := optionalCharacter(r.CharacterID)
	if err != nil {
		return "", err
	}
	qty, err := quantity(r.Quantity)
	if err != nil {
		return "", err
	}
	price, err := isk(r.UnitPrice, "Enter the price per unit, for example 5.25.")
	if err != nil {
		return "", err
	}
	if !fits64(price, qty) {
		return "", Invalid("The total is too large.")
	}
	fees, err := optionalISK(r.Fees, "Enter the fees as an amount, for example 0.")
	if err != nil {
		return "", err
	}
	when, err := s.at(r.SoldAt)
	if err != nil {
		return "", err
	}
	cat, err := category(r.Category)
	if err != nil {
		return "", err
	}
	text, err := note(r.Note)
	if err != nil {
		return "", err
	}
	return s.store.AddSale(ctx, NewSale{Workspace: a.Workspace(), Character: ch, TypeID: r.TypeID, Quantity: qty, UnitPrice: price, Fees: fees,
		LocationID: location(r.LocationID), SoldAt: when, Category: cat, Note: text, Author: author, Now: s.clock.Now()})
}

// AddTransfer records a move between two of the pilot's own characters. It is neither income nor cost.
func (s *Service) AddTransfer(ctx context.Context, a actor.Actor, r TransferRequest) (string, error) {
	kind, ok := domain.ParseTransferKind(r.Kind)
	if !ok {
		return "", Invalid("A transfer moves ISK or goods.")
	}
	if r.FromCharacter == r.ToCharacter {
		return "", Invalid("Choose two different characters for a transfer.")
	}
	var typeID *uint32
	var qty *uint64
	var amount *int64
	switch kind {
	case domain.ISK:
		if r.TypeID != nil || r.Quantity != nil {
			return "", Invalid("An ISK transfer has no item.")
		}
		v, err := optionalISK(r.Amount, "Enter the amount, for example 1000000.")
		if err != nil {
			return "", err
		}
		if v == nil {
			return "", Invalid("Enter the amount, for example 1000000.")
		}
		amount = v
	case domain.Goods:
		if r.Amount != nil && strings.TrimSpace(*r.Amount) != "" {
			return "", Invalid("A goods transfer has no ISK amount.")
		}
		if r.TypeID == nil {
			return "", Invalid("Choose the item that moved.")
		}
		var q uint64
		if r.Quantity != nil {
			q = *r.Quantity
		}
		q, err := quantity(q)
		if err != nil {
			return "", err
		}
		typeID, qty = r.TypeID, &q
	}
	from, err := character(r.FromCharacter)
	if err != nil {
		return "", err
	}
	to, err := character(r.ToCharacter)
	if err != nil {
		return "", err
	}
	when, err := s.at(r.MovedAt)
	if err != nil {
		return "", err
	}
	text, err := note(r.Note)
	if err != nil {
		return "", err
	}
	return s.store.AddTransfer(ctx, NewTransfer{Workspace: a.Workspace(), Kind: kind, FromCharacter: from, ToCharacter: to, TypeID: typeID,
		Quantity: qty, Amount: amount, MovedAt: when, Note: text, Author: author, Now: s.clock.Now()})
}

// Classify sets what the pilot says an activity was. Version-guarded: a stale version is ErrConflict.
func (s *Service) Classify(ctx context.Context, a actor.Actor, rec Record, recordID, wanted string, expectedVersion uint64) error {
	cat, err := category(wanted)
	if err != nil {
		return err
	}
	now := s.clock.Now()
	switch rec {
	case LotRecord:
		return s.store.ClassifyLot(ctx, a.Workspace(), recordID, cat, expectedVersion, now)
	case SaleRecord:
		return s.store.ClassifySale(ctx, a.Workspace(), recordID, cat, expectedVersion, now)
	}
	return Invalid("A transfer has no activity.")
}

// SetSaleFees enters the fees of a sale the journal does not cover. It never replaces journal fees.
func (s *Service) SetSaleFees(ctx context.Context, a actor.Actor, recordID, fees string, expectedVersion uint64) error {
	v, err := isk(fees, "Enter the fees as an amount, for example 3.20.")
	if err != nil {
		return err
	}
	return s.store.SetSaleFees(ctx, a.Workspace(), recordID, v, expectedVersion, author, s.clock.Now())
}

// Delete removes a manual record. Imported records cannot be removed this way.
func (s *Service) Delete(ctx context.Context, a actor.Actor, rec Record, recordID string) error {
	switch rec {
	case LotRecord:
		return s.store.DeleteLot(ctx, a.Workspace(), recordID)
	case SaleRecord:
		return s.store.DeleteSale(ctx, a.Workspace(), recordID)
	case TransferRecord:
		return s.store.DeleteTransfer(ctx, a.Workspace(), recordID)
	}
	return ErrNotFound
}

func idText(c *id.Character) *string {
	if c == nil {
		return nil
	}
	s := strconv.FormatUint(c.Get(), 10)
	return &s
}

func reasonText(r domain.Reason) *string {
	s := r.String()
	return &s
}

// Overview reads the workspace and settles it. Nothing about the allocation is stored.
func (s *Service) Overview(ctx context.Context, a actor.Actor) (Overview, error) {
	snap, err := s.store.Snapshot(ctx, a.Workspace())
	if err != nil {
		return Overview{}, err
	}
	lotRows, saleRows := domain.Rows(snap)
	set := domain.Settle(lotRows, saleRows)
	rawSale := make(map[string]domain.Sale, len(snap.Sales))
	for _, sale := range snap.Sales {
		rawSale[sale.ID] = sale
	}
	remaining := make(map[string]uint64, len(set.Unsold))
	for _, u := range set.Unsold {
		remaining[u.LotID] = u.Remaining
	}
	out := Overview{RealizedTotal: set.RealizedTotal, UnresolvedGross: set.UnresolvedGross, ImportsEnabled: s.importsEnabled,
		Sales: []SaleView{}, Lots: []LotView{}, Transfers: []TransferView{}, Sources: []WalletSourceView{}}
	for _, settled := range set.Sales {
		raw, ok := rawSale[settled.ID]
		if !ok {
			continue
		}
		v := SaleView{ID: settled.ID, Origin: string(raw.Origin), TypeID: settled.TypeID, Quantity: settled.Quantity, UnitPrice: raw.UnitPrice,
			Gross: settled.Gross, Fees: settled.Fees, Basis: settled.Basis, UnknownQuantity: settled.UnknownQuantity,
			Category: string(raw.Category), CharacterID: idText(raw.Character), SoldAt: raw.SoldAt, Version: raw.Version}
		if settled.Realized {
			profit := settled.Profit
			v.Status, v.Profit = "realized", &profit
		} else {
			v.Status, v.Reason = "unresolved", reasonText(settled.Reason)
			out.UnresolvedSales++
		}
		out.Sales = append(out.Sales, v)
	}
	// The fees settlement used, so the lot row explains the totals above it.
	effective := make(map[string]int64, len(lotRows))
	for _, l := range lotRows {
		effective[l.ID] = l.Fees
	}
	for _, l := range snap.Lots {
		fees, ok := effective[l.ID]
		if !ok {
			fees = l.Fees
		}
		out.Lots = append(out.Lots, LotView{ID: l.ID, Origin: string(l.Origin), TypeID: l.TypeID, Quantity: l.Quantity, Remaining: remaining[l.ID],
			UnitCost: l.UnitCost, Fees: fees, Category: string(l.Category), CharacterID: idText(l.Character), AcquiredAt: l.AcquiredAt, Version: l.Version})
	}
	for _, t := range snap.Transfers {
		out.Transfers = append(out.Transfers, TransferView{ID: t.ID, Kind: string(t.Kind), FromCharacter: strconv.FormatUint(t.FromCharacter.Get(), 10),
			ToCharacter: strconv.FormatUint(t.ToCharacter.Get(), 10), TypeID: t.TypeID, Quantity: t.Quantity, Amount: t.Amount, MovedAt: t.MovedAt})
	}
	for _, src := range snap.Sources {
		out.Sources = append(out.Sources, WalletSourceView{CharacterID: strconv.FormatUint(src.Character.Get(), 10), CommittedAt: src.CommittedAt,
			ObservedAt: src.ObservedAt, SkippedInvalid: src.SkippedInvalid, SkippedOther: src.SkippedOther})
	}
	for _, u := range set.Unsold {
		if u.CostKnown {
			out.UnsoldCost = saturatingAdd(out.UnsoldCost, u.Basis)
		} else if out.UnsoldCostUnknownQuantity > math.MaxUint64-u.Remaining {
			out.UnsoldCostUnknownQuantity = math.MaxUint64
		} else {
			out.UnsoldCostUnknownQuantity += u.Remaining
		}
	}
	return out, nil
}

func saturatingAdd(a, b int64) int64 {
	s := a + b
	if (s > a) == (b > 0) {
		return s
	}
	if b < 0 {
		return math.MinInt64
	}
	return math.MaxInt64
}
