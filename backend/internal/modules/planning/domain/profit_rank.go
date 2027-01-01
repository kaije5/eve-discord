package domain

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/bits"
	"sort"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
)

// Ranking, groups, the data-quality badge and the dismissal rules of the profit finder (design
// 4.4, 4.5 and 4.8, ADR 0047). Pure: the order is a function of the rows and the policy alone.

// ErrInvalidObjective: the policy names an objective the finder does not have.
var ErrInvalidObjective = errors.New("planning: the objective is not valid")

// Objective is the figure that sorts the list.
type Objective string

const (
	ObjectiveProfitPerHour Objective = "profit_per_hour"
	ObjectiveMargin        Objective = "margin"
	ObjectiveProfitPerM3   Objective = "profit_per_m3"
	ObjectiveBatchProfit   Objective = "batch_profit"
)

func (o Objective) Valid() bool {
	switch o {
	case ObjectiveProfitPerHour, ObjectiveMargin, ObjectiveProfitPerM3, ObjectiveBatchProfit:
		return true
	}
	return false
}

// The reasons a filter moves a row out of the ranked group.
const (
	ReasonBelowMinMargin  Reason = "below_min_margin"
	ReasonOverExposureCap Reason = "over_exposure_cap"
)

// Group says where a row is shown. Only GroupRanked is ranked.
type Group string

const (
	GroupRanked Group = "ranked"
	// GroupCannotTell: a part is unknown, or the figure the objective or a filter needs is.
	GroupCannotTell Group = "cannot_tell"
	GroupStale      Group = "stale"
	// GroupPartial: the market cannot absorb the batch, or a ladder was short.
	GroupPartial Group = "partial"
	// GroupWaiting: the item or hub has no collected price yet. It is not a loss.
	GroupWaiting Group = "waiting"
	// GroupLoses holds a known profit of zero or less.
	GroupLoses    Group = "loses"
	GroupFiltered Group = "filtered"
	// GroupNotEvaluated is set by the use case for rows over a limit (ReasonOverLimit); Classify
	// never returns it.
	GroupNotEvaluated Group = "not_evaluated"
)

var groupOrder = map[Group]int{
	GroupRanked: 0, GroupCannotTell: 1, GroupStale: 2, GroupPartial: 3, GroupWaiting: 4,
	GroupLoses: 5, GroupFiltered: 6, GroupNotEvaluated: 7,
}

// Row is one evaluated product: its profit and the figures derived from it.
type Row struct {
	Product id.Type
	// Waiting is set by the caller when an item or hub of the row has no collected price yet.
	Waiting bool
	Profit  Signed
	Figures Figures
}

// NewRow derives the figures of a row. They are computed only for a complete profit; for any other
// state the row is never ranked and the figures are not read.
func NewRow(product id.Type, waiting bool, profit Signed, invested money.Price, jobSeconds, volumeMicro money.Opt[uint64]) Row {
	r := Row{Product: product, Waiting: waiting, Profit: profit}
	if a, ok := profit.Amount(); ok {
		r.Figures = ComputeFigures(a, invested, jobSeconds, volumeMicro)
	}
	return r
}

// RankPolicy is the pilot's ranking setting and filters.
type RankPolicy struct {
	Objective Objective
	// MinMarginBP, when set, moves a row with a smaller margin to the filtered group.
	MinMarginBP money.Opt[int64]
	// ExposureCap, when set, moves a row that invests more ISK to the filtered group.
	ExposureCap money.Opt[money.Price]
}

// Placement is where a row goes and why.
type Placement struct {
	Product id.Type
	Group   Group
	// Reasons names every cause, so an unranked row is never silent.
	Reasons []Reason
	// Key is the objective's figure; meaningful only for a ranked row.
	Key int64
	// BatchProfit is the exact profit of the batch (the priced part for a partial row).
	BatchProfit money.Amount
}

func (p Placement) Ranked() bool { return p.Group == GroupRanked }

func (p RankPolicy) key(r Row) (int64, Reason, bool) {
	var m Metric
	switch p.Objective {
	case ObjectiveProfitPerHour:
		m = r.Figures.PerHour
	case ObjectiveMargin:
		m = r.Figures.MarginBP
	case ObjectiveProfitPerM3:
		m = r.Figures.PerM3
	default:
		return r.Figures.Profit.Hundredths(), "", true
	}
	v, ok := m.Value()
	return v, m.Reason(), ok
}

// Classify places one row. The first gate that fails names the group: waiting, an unknown profit,
// a partial one, a stale one, a profit of zero or less, an unknown figure the objective or a
// filter needs, then the two filters. A row is ranked only when none fails.
func Classify(r Row, p RankPolicy) (Placement, error) {
	if !p.Objective.Valid() {
		return Placement{}, ErrInvalidObjective
	}
	out := Placement{Product: r.Product}
	amount, complete := r.Profit.Amount()
	if priced, ok := r.Profit.Priced(); ok {
		out.BatchProfit = priced
	}
	place := func(g Group, rs ...Reason) (Placement, error) {
		out.Group, out.Reasons = g, rs
		return out, nil
	}
	switch {
	case r.Waiting:
		return place(GroupWaiting, r.Profit.Reasons()...)
	case r.Profit.state == Unknown || r.Profit.state == 0:
		return place(GroupCannotTell, r.Profit.Reasons()...)
	case r.Profit.state == Partial:
		return place(GroupPartial, r.Profit.Reasons()...)
	case !r.Profit.fresh:
		return place(GroupStale, r.Profit.Reasons()...)
	case !complete || amount.Hundredths() <= 0:
		return place(GroupLoses)
	}
	key, why, ok := p.key(r)
	if !ok {
		return place(GroupCannotTell, why)
	}
	var filtered []Reason
	if min, set := p.MinMarginBP.Get(); set {
		margin, known := r.Figures.MarginBP.Value()
		if !known {
			return place(GroupCannotTell, r.Figures.MarginBP.Reason())
		}
		if margin < min {
			filtered = append(filtered, ReasonBelowMinMargin)
		}
	}
	if limit, set := p.ExposureCap.Get(); set && r.Figures.Invested.Hundredths() > limit.Hundredths() {
		filtered = append(filtered, ReasonOverExposureCap)
	}
	if len(filtered) > 0 {
		return place(GroupFiltered, filtered...)
	}
	out.Key = key
	return place(GroupRanked)
}

// Ranking is the list: ranked rows best first, and every other row in its named group.
type Ranking struct {
	Ranked   []Placement
	Unranked []Placement
}

// RankRows classifies every row and orders the result totally. Ranked rows sort by the objective's
// figure, then the batch profit, both largest first, then the lower product type id. Unranked rows
// follow the page order of the groups, then the product id. The order does not depend on the order
// of rows, and no row is dropped.
func RankRows(rows []Row, p RankPolicy) (Ranking, error) {
	var out Ranking
	for _, r := range rows {
		pl, err := Classify(r, p)
		if err != nil {
			return Ranking{}, err
		}
		if pl.Ranked() {
			out.Ranked = append(out.Ranked, pl)
		} else {
			out.Unranked = append(out.Unranked, pl)
		}
	}
	sort.SliceStable(out.Ranked, func(i, j int) bool {
		a, b := out.Ranked[i], out.Ranked[j]
		if a.Key != b.Key {
			return a.Key > b.Key
		}
		if a.BatchProfit.Hundredths() != b.BatchProfit.Hundredths() {
			return a.BatchProfit.Hundredths() > b.BatchProfit.Hundredths()
		}
		return a.Product < b.Product
	})
	sort.SliceStable(out.Unranked, func(i, j int) bool {
		a, b := out.Unranked[i], out.Unranked[j]
		if groupOrder[a.Group] != groupOrder[b.Group] {
			return groupOrder[a.Group] < groupOrder[b.Group]
		}
		return a.Product < b.Product
	})
	return out, nil
}

// Quality is the data-quality badge of a row, derived from the same facts as the ranking.
type Quality string

const (
	QualityComplete Quality = "complete"
	QualityStale    Quality = "stale"
	QualityPartial  Quality = "partial"
	QualityUnknown  Quality = "unknown"
)

// QualityOf names how sure a profit figure is. The outlier flag is separate (IsOutlier).
func QualityOf(profit Signed) Quality {
	switch {
	case profit.state == Complete && profit.fresh:
		return QualityComplete
	case profit.state == Complete:
		return QualityStale
	case profit.state == Partial:
		return QualityPartial
	}
	return QualityUnknown
}

// FingerprintInput is the structure behind a row: everything except the prices that changes what
// the row means (design 4.8).
type FingerprintInput struct {
	Blueprint   id.Type
	ME, TE      uint8
	RunsLeft    uint64
	HasRunsLeft bool
	Owner       uint64
	Owned       bool
	// Borrowed is the character whose skills price a row the pilot does not own (0 for an owned row).
	Borrowed        uint64
	RecipeVersion   string
	FacilityProfile string
	Basis           SaleBasis
	BatchRuns       uint64
	// Hubs is a set: its order does not matter.
	Hubs []uint64
	// BuildLocation is an opaque canonical token of the build location setting.
	BuildLocation string
}

// Fingerprint is a stable digest of the structure behind a row. Any change returns a dismissed row.
func Fingerprint(in FingerprintInput) string {
	h := sha256.New()
	u64 := func(v uint64) {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], v)
		h.Write(b[:])
	}
	flag := func(v bool) {
		if v {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	text := func(s string) { // length-prefixed, so two fields cannot blur into one
		u64(uint64(len(s)))
		h.Write([]byte(s))
	}
	text("planning.profit.fingerprint.2")
	u64(uint64(in.Blueprint))
	u64(uint64(in.ME))
	u64(uint64(in.TE))
	u64(in.RunsLeft)
	flag(in.HasRunsLeft)
	u64(in.Owner)
	flag(in.Owned)
	u64(in.Borrowed)
	text(in.RecipeVersion)
	text(in.FacilityProfile)
	text(string(in.Basis))
	u64(in.BatchRuns)
	hubs := append([]uint64(nil), in.Hubs...)
	sort.Slice(hubs, func(i, j int) bool { return hubs[i] < hubs[j] })
	u64(uint64(len(hubs)))
	for _, hub := range hubs {
		u64(hub)
	}
	text(in.BuildLocation)
	return hex.EncodeToString(h.Sum(nil))
}

// Dismissal is what is stored when the pilot hides a row: the structure fingerprint and the
// objective's figure at that moment. Known is false when the row was not ranked.
type Dismissal struct {
	Fingerprint string
	Known       bool
	Figure      int64
}

// Current is the same row now.
type Current struct {
	Fingerprint string
	Ranked      bool
	Figure      int64
}

// DismissalEnds says whether a dismissed row comes back. It does when the structure changed, or
// when the row is ranked now and either it was not a positive figure when dismissed or its figure
// is at least 1.5 times the dismissed one (now x 2 >= dismissed x 3, in 128-bit arithmetic). A
// price tick on an unranked row never returns it.
func DismissalEnds(d Dismissal, c Current) bool {
	if d.Fingerprint != c.Fingerprint {
		return true
	}
	if !c.Ranked {
		return false
	}
	if !d.Known || d.Figure <= 0 {
		return true
	}
	if c.Figure <= 0 {
		return false
	}
	// 2 x now fits in 64 bits (now <= MaxInt64); 3 x dismissed may not.
	hi, lo := bits.Mul64(uint64(d.Figure), 3)
	return hi == 0 && uint64(c.Figure)*2 >= lo
}
