package application

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

const (
	micro = 1_000_000
	// author is written on manual rows; the console has no finer actor than the signed-in
	// workspace.
	author = "web"
)

// Options are the settings of the service.
type Options struct {
	// Enabled is the module flag. Off, the console answers ErrDisabled.
	Enabled          bool
	ImportsEnabled   bool
	RemindersEnabled bool
}

// Deps are what the service reads.
type Deps struct {
	Store   Store
	Clock   clock.Clock
	Depth   Depth
	Catalog Catalog
	// Assets is nil when inventory is off: settled contracts then have no asset data.
	Assets Assets
	// Stock is nil when inventory is off.
	Stock Stock
	// Publisher declares the markets open exchanges need; nil publishes nothing.
	Publisher *DemandPublisher
	Options   Options
}

// Service is the obligations console: validation of manual entries, views with the clock applied,
// appraisal from market depth, stock checks and reconciliation. Nothing here moves goods or ISK,
// and nothing creates stock (ADR 0031).
type Service struct {
	d   Deps
	log *slog.Logger
}

// NewService returns the console.
func NewService(d Deps) *Service { return &Service{d: d, log: slog.Default()} }

func (s *Service) gate() error {
	if !s.d.Options.Enabled {
		return ErrDisabled
	}
	return nil
}

// unavailable hides the cause of a failure from the caller. A cancelled context stays itself.
func (s *Service) unavailable(what string, err error) error {
	if fault.IsCancellation(err) {
		return err
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
		return err
	}
	var invalid Invalid
	if errors.As(err, &invalid) {
		return err
	}
	s.log.Warn("contracts console failure", "step", what)
	return ErrUnavailable
}

// combinedStacks merges the stacks of one type and side so each is priced and checked once.
func combinedStacks(items []NewItem) ([]NewItem, error) {
	type key struct {
		t id.Type
		s domain.Side
	}
	positions := map[key]int{}
	out := make([]NewItem, 0, len(items))
	for _, it := range items {
		if it.Kind == domain.Stack {
			k := key{it.Type, it.Side}
			if at, ok := positions[k]; ok {
				sum := out[at].Quantity + it.Quantity
				if sum < out[at].Quantity {
					return nil, ErrUnavailable
				}
				out[at].Quantity = sum
				continue
			}
			positions[k] = len(out)
		}
		out = append(out, it)
	}
	return out, nil
}

var errVolume = Invalid("Enter the volume in m³ as a positive number.")

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseVolume reads cubic metres as typed to millionths: at most six decimals, no sign.
func parseVolume(text string) (uint64, error) {
	text = strings.TrimSpace(text)
	whole, frac, _ := strings.Cut(text, ".")
	if whole == "" || !allDigits(whole) || !allDigits(frac) || len(frac) > 6 {
		return 0, errVolume
	}
	w, err := strconv.ParseUint(whole, 10, 64)
	if err != nil {
		return 0, errVolume
	}
	var f uint64
	if frac != "" {
		if f, err = strconv.ParseUint(frac+strings.Repeat("0", 6-len(frac)), 10, 64); err != nil {
			return 0, errVolume
		}
	}
	if w > (1<<63-1)/micro {
		return 0, errVolume
	}
	v := w*micro + f
	if v == 0 || v > 1<<63-1 {
		return 0, errVolume
	}
	return v, nil
}

func parseISK(text string, what string) (money.Price, error) {
	p, err := money.ParsePrice(strings.TrimSpace(text))
	if err != nil {
		return money.Price{}, Invalid(what)
	}
	return p, nil
}

// lookups holds the names and quotes read once per overview.
type lookups struct {
	types  map[id.Type]*string
	places map[uint64]*string
	quotes map[quoteKey]market.DepthQuote
}

type quoteKey struct {
	location uint64
	t        id.Type
}

func newLookups() *lookups {
	return &lookups{types: map[id.Type]*string{}, places: map[uint64]*string{}, quotes: map[quoteKey]market.DepthQuote{}}
}

func (s *Service) typeName(ctx context.Context, c *lookups, t id.Type) (*string, error) {
	if n, ok := c.types[t]; ok {
		return n, nil
	}
	name, found, err := s.d.Catalog.ItemName(ctx, t)
	if err != nil {
		return nil, s.unavailable("catalog", err)
	}
	var out *string
	if found {
		out = &name
	}
	c.types[t] = out
	return out, nil
}

func (s *Service) place(ctx context.Context, c *lookups, at *uint64) (*PlaceView, error) {
	if at == nil {
		return nil, nil
	}
	if _, ok := c.places[*at]; !ok {
		name, _, found, err := s.d.Catalog.Station(ctx, *at)
		if err != nil {
			return nil, s.unavailable("catalog", err)
		}
		var label *string
		if found {
			label = &name
		}
		c.places[*at] = label
	}
	return &PlaceView{ID: *at, Label: c.places[*at]}, nil
}

func (s *Service) quote(ctx context.Context, c *lookups, location uint64, t id.Type) (market.DepthQuote, error) {
	k := quoteKey{location, t}
	if q, ok := c.quotes[k]; ok {
		return q, nil
	}
	q, err := s.d.Depth.Depth(ctx, location, t)
	if err != nil {
		return market.DepthQuote{}, s.unavailable("depth", err)
	}
	c.quotes[k] = q
	return q, nil
}

func (s *Service) appraisal(ctx context.Context, c *lookups, o Obligation, location uint64) (*AppraisalView, error) {
	stacks, err := combinedStacks(o.Items)
	if err != nil {
		return nil, err
	}
	lines := make([]domain.PricedLine, 0, len(stacks))
	for _, it := range stacks {
		q, err := s.quote(ctx, c, location, it.Type)
		if err != nil {
			return nil, err
		}
		lines = append(lines, domain.PricedLine{Input: domain.LineInput{Type: it.Type, Quantity: it.Quantity, Side: it.Side, Kind: it.Kind}, Quote: q})
	}
	a := domain.Appraise(lines, o.IskIn, o.IskOut)
	views := make([]AppraisalLineView, 0, len(a.Lines))
	for _, l := range a.Lines {
		name, err := s.typeName(ctx, c, l.Type)
		if err != nil {
			return nil, err
		}
		views = append(views, AppraisalLineView{Type: l.Type, TypeName: name, Quantity: l.Quantity, Side: l.Side.String(),
			Basis: l.Basis.String(), Status: l.Status.String(), PricedQuantity: l.PricedQuantity, Value: l.Value,
			LadderCut: l.LadderCut, ObservedAt: l.ObservedAt})
	}
	return &AppraisalView{Lines: views, ReceiveLiquidation: a.ReceiveLiquidation, GiveReplacement: a.GiveReplacement,
		IskIn: a.IskIn, IskOut: a.IskOut, Complete: a.Complete, NetEstimate: a.NetEstimate}, nil
}

// stockChecks shows what the character's stock could hand over of the items the other side asks
// for. An answer that failed is shown as unknown, never as zero.
func (s *Service) stockChecks(ctx context.Context, c *lookups, a actor.Actor, o Obligation) ([]StockCheckView, error) {
	if o.Character == nil || o.StartLocationID == nil || o.Origin != domain.FromESI ||
		(o.Role != nil && *o.Role == domain.Issuer) || o.ItemsState != domain.ItemsKnown {
		return nil, nil
	}
	stacks, err := combinedStacks(o.Items)
	if err != nil {
		return nil, err
	}
	var out []StockCheckView
	for _, it := range stacks {
		if it.Side != domain.Give || it.Kind != domain.Stack {
			continue
		}
		var available *uint64
		if s.d.Stock != nil {
			av, err := s.d.Stock.Available(ctx, a, inventory.GroupKey{Source: inventory.CharacterSource(*o.Character),
				LocationID: *o.StartLocationID, TypeID: it.Type})
			switch {
			case err == nil:
				n := av.Available
				available = &n
			case fault.IsCancellation(err):
				return nil, err
			}
		}
		name, err := s.typeName(ctx, c, it.Type)
		if err != nil {
			return nil, err
		}
		out = append(out, StockCheckView{Type: it.Type, TypeName: name, Needed: it.Quantity, Available: available})
	}
	return out, nil
}

func (s *Service) reconciliation(ctx context.Context, o Obligation) (string, error) {
	if o.Character == nil || o.Status != domain.Finished || o.Kind != domain.ItemExchange {
		return "not_required", nil
	}
	if o.AcknowledgedVersion != nil && *o.AcknowledgedVersion == o.Version {
		return "acknowledged", nil
	}
	var observed *clock.Millis
	if s.d.Assets != nil {
		at, found, err := s.d.Assets.Latest(ctx, o.Workspace, *o.Character)
		if err != nil {
			return "", s.unavailable("assets", err)
		}
		if found {
			observed = &at
		}
	}
	settled := o.UpdatedAt
	if o.CompletedAt != nil {
		settled = *o.CompletedAt
	}
	switch {
	case observed == nil:
		return "no_asset_data", nil
	case *observed < settled:
		return "awaiting_assets", nil
	}
	return "needs_review", nil
}

func (s *Service) view(ctx context.Context, c *lookups, a actor.Actor, o Obligation, now clock.Millis) (ObligationView, error) {
	phase := domain.PhaseOf(o.Status, o.DeadlineAt, now)
	live := phase.Live()
	var appraisal *AppraisalView
	note := ""
	switch o.ItemsState {
	case domain.ItemsHidden:
		note = "hidden"
	case domain.ItemsSealed:
		note = "sealed"
	case domain.ItemsPending:
		note = "pending"
	case domain.ItemsNone:
		note = "none"
	case domain.ItemsKnown:
		switch {
		case !live:
			note = "not_open"
		case o.StartLocationID == nil:
			note = "none"
		default:
			var err error
			if appraisal, err = s.appraisal(ctx, c, o, *o.StartLocationID); err != nil {
				return ObligationView{}, err
			}
		}
	}
	var stock []StockCheckView
	if live {
		var err error
		if stock, err = s.stockChecks(ctx, c, a, o); err != nil {
			return ObligationView{}, err
		}
	}
	items := make([]ItemView, 0, len(o.Items))
	for _, it := range o.Items {
		name, err := s.typeName(ctx, c, it.Type)
		if err != nil {
			return ObligationView{}, err
		}
		items = append(items, ItemView{Type: it.Type, TypeName: name, Quantity: it.Quantity, Side: it.Side.String(), Kind: it.Kind.String()})
	}
	start, err := s.place(ctx, c, o.StartLocationID)
	if err != nil {
		return ObligationView{}, err
	}
	end, err := s.place(ctx, c, o.EndLocationID)
	if err != nil {
		return ObligationView{}, err
	}
	recon, err := s.reconciliation(ctx, o)
	if err != nil {
		return ObligationView{}, err
	}
	var role *string
	if o.Role != nil {
		r := o.Role.String()
		role = &r
	}
	evidence := make([]EvidenceView, 0, len(o.Evidence))
	for _, e := range o.Evidence {
		evidence = append(evidence, EvidenceView{Kind: e.Kind.String(), Actor: e.Actor, At: e.At, FirstSeenAt: e.FirstSeenAt})
	}
	return ObligationView{ID: o.ID, Origin: o.Origin.String(), Kind: o.Kind.String(), Role: role, Phase: phase.String(),
		Title: o.Title, Character: o.Character, ContractID: o.ContractID, Start: start, End: end, IskIn: o.IskIn,
		IskOut: o.IskOut, Collateral: o.Collateral, VolumeMicroM3: o.VolumeMicroM3, DeadlineAt: o.DeadlineAt,
		IssuedAt: o.IssuedAt, AcceptedAt: o.AcceptedAt, CompletedAt: o.CompletedAt, ItemsState: o.ItemsState.String(),
		Items: items, Appraisal: appraisal, AppraisalNote: note, Stock: stock, Evidence: evidence,
		EvidenceConflict: o.EvidenceConflict, Vanished: o.Vanished, Reconciliation: recon, Version: o.Version,
		UpdatedAt: o.UpdatedAt}, nil
}

// committedVolume is the volume the character is on the hook to move: couriers it accepted and
// has not settled, plus manual couriers still open. An offer nobody accepted commits nothing.
func committedVolume(obligations []Obligation, now clock.Millis) uint64 {
	var total uint64
	for _, o := range obligations {
		if o.Kind != domain.Courier || o.VolumeMicroM3 == nil {
			continue
		}
		var counts bool
		switch o.Origin {
		case domain.FromManual:
			counts = domain.PhaseOf(o.Status, o.DeadlineAt, now).Live()
		default:
			counts = o.Status == domain.InProgress && (o.Role == nil || *o.Role != domain.Issuer)
		}
		if counts {
			if sum := total + *o.VolumeMicroM3; sum >= total {
				total = sum
			} else {
				total = 1<<64 - 1
			}
		}
	}
	return total
}

// Overview is every obligation of the actor's workspace, with the clock applied.
func (s *Service) Overview(ctx context.Context, a actor.Actor) (Overview, error) {
	if err := s.gate(); err != nil {
		return Overview{}, err
	}
	now := s.d.Clock.Now()
	obligations, err := s.d.Store.List(ctx, a.Workspace())
	if err != nil {
		return Overview{}, s.unavailable("store", err)
	}
	sources, err := s.d.Store.Sources(ctx, a.Workspace())
	if err != nil {
		return Overview{}, s.unavailable("store", err)
	}
	c := newLookups()
	out := Overview{Obligations: make([]ObligationView, 0, len(obligations)), Sources: make([]SourceView, 0, len(sources)),
		ImportsEnabled: s.d.Options.ImportsEnabled, RemindersEnabled: s.d.Options.RemindersEnabled,
		CommittedVolumeMicroM3: committedVolume(obligations, now)}
	for _, o := range obligations {
		v, err := s.view(ctx, c, a, o, now)
		if err != nil {
			return Overview{}, err
		}
		out.Obligations = append(out.Obligations, v)
	}
	for _, src := range sources {
		out.Sources = append(out.Sources, SourceView{Character: src.Character, CommittedAt: src.CommittedAt,
			ObservedAt: src.ObservedAt, SkippedInvalid: src.SkippedInvalid, SkippedOther: src.SkippedOther})
	}
	return out, nil
}

func (s *Service) validate(ctx context.Context, r ManualRequest, now clock.Millis) (NewManual, error) {
	var kind domain.Kind
	switch r.Kind {
	case "item_exchange":
		kind = domain.ItemExchange
	case "courier":
		kind = domain.Courier
	default:
		return NewManual{}, Invalid("Choose item exchange or courier.")
	}
	title := strings.TrimSpace(r.Title)
	if title == "" || utf8.RuneCountInString(title) > MaxTitle {
		return NewManual{}, Invalid("The title must be 1 to 80 characters.")
	}
	iskIn, err := parseISK(r.IskIn, "Enter the ISK you receive as a plain number.")
	if err != nil {
		return NewManual{}, err
	}
	iskOut, err := parseISK(r.IskOut, "Enter the ISK you pay as a plain number.")
	if err != nil {
		return NewManual{}, err
	}
	collateral, err := parseISK(r.Collateral, "Enter the collateral as a plain number.")
	if err != nil {
		return NewManual{}, err
	}
	if r.ExpiresAt != nil && *r.ExpiresAt <= now {
		return NewManual{}, Invalid("The deadline must be in the future.")
	}
	for _, p := range []*uint64{r.StartLocationID, r.EndLocationID} {
		if p != nil && (*p == 0 || *p > 1<<63-1) {
			return NewManual{}, Invalid("That location id is not valid.")
		}
	}
	m := NewManual{Kind: kind, Title: title, StartLocationID: r.StartLocationID, EndLocationID: r.EndLocationID,
		IskIn: iskIn, IskOut: iskOut, Collateral: collateral, ExpiresAt: r.ExpiresAt}
	switch kind {
	case domain.Courier:
		if len(r.Items) != 0 {
			return NewManual{}, Invalid("A courier package is sealed: do not list items.")
		}
		if r.VolumeM3 == nil {
			return NewManual{}, Invalid("A courier needs its volume in m³.")
		}
		v, err := parseVolume(*r.VolumeM3)
		if err != nil {
			return NewManual{}, err
		}
		m.VolumeMicroM3 = &v
	default:
		if r.StartLocationID == nil {
			return NewManual{}, Invalid("An item exchange needs the station where it is made.")
		}
		if m.Items, err = s.validateItems(ctx, r.Items); err != nil {
			return NewManual{}, err
		}
	}
	return m, nil
}

func (s *Service) validateItems(ctx context.Context, items []ManualItemRequest) ([]NewItem, error) {
	if len(items) == 0 || len(items) > MaxItems {
		return nil, Invalid("List 1 to 100 items.")
	}
	known := map[uint32]bool{}
	out := make([]NewItem, 0, len(items))
	for _, it := range items {
		if it.Quantity == 0 || it.Quantity > maxQuantity {
			return nil, Invalid("Each quantity must be at least 1.")
		}
		exists, seen := known[it.Type]
		if !seen {
			_, found, err := s.d.Catalog.ItemName(ctx, id.Type(it.Type))
			if err != nil {
				return nil, s.unavailable("catalog", err)
			}
			exists = found
			known[it.Type] = found
		}
		if !exists {
			return nil, Invalid("Unknown item. Pick it from the list.")
		}
		side := domain.Receive
		if it.Give {
			side = domain.Give
		}
		out = append(out, NewItem{Type: id.Type(it.Type), Quantity: it.Quantity, Side: side, Kind: domain.Stack})
	}
	return out, nil
}

// refreshDemand publishes the markets of the open exchanges. Demand is derived data: a failure
// to publish it must not undo what the player did.
func (s *Service) refreshDemand(ctx context.Context, ws id.Workspace) {
	if s.d.Publisher == nil {
		return
	}
	if err := s.d.Publisher.Refresh(ctx, ws); err != nil {
		s.log.Warn("contracts market demand refresh failed")
	}
}

// AddManual validates and stores a manual obligation and returns it as the player now sees it.
func (s *Service) AddManual(ctx context.Context, a actor.Actor, r ManualRequest) (ObligationView, error) {
	if err := s.gate(); err != nil {
		return ObligationView{}, err
	}
	now := s.d.Clock.Now()
	m, err := s.validate(ctx, r, now)
	if err != nil {
		return ObligationView{}, err
	}
	oid, err := s.d.Store.InsertManual(ctx, a.Workspace(), m, author, now)
	if err != nil {
		return ObligationView{}, s.unavailable("store", err)
	}
	s.refreshDemand(ctx, a.Workspace())
	stored, err := s.d.Store.Get(ctx, a.Workspace(), oid)
	if err != nil || stored == nil {
		return ObligationView{}, ErrUnavailable
	}
	return s.view(ctx, newLookups(), a, *stored, now)
}

// SetManualStatus settles, cancels or reopens a manual entry, guarded by the version the player saw.
func (s *Service) SetManualStatus(ctx context.Context, a actor.Actor, oid string, status ManualStatus, expectedVersion uint64) error {
	if err := s.gate(); err != nil {
		return err
	}
	var st domain.Status
	switch status {
	case ManualOpen:
		st = domain.Outstanding
	case ManualDone:
		st = domain.Finished
	case ManualCancelled:
		st = domain.Closed
	default:
		return Invalid("Unknown status.")
	}
	if err := s.d.Store.SetManualStatus(ctx, a.Workspace(), oid, st, expectedVersion, s.d.Clock.Now()); err != nil {
		return s.unavailable("store", err)
	}
	s.refreshDemand(ctx, a.Workspace())
	return nil
}

// DeleteManual removes a manual entry, guarded by the version the player saw.
func (s *Service) DeleteManual(ctx context.Context, a actor.Actor, oid string, expectedVersion uint64) error {
	if err := s.gate(); err != nil {
		return err
	}
	if err := s.d.Store.DeleteManual(ctx, a.Workspace(), oid, expectedVersion); err != nil {
		return s.unavailable("store", err)
	}
	s.refreshDemand(ctx, a.Workspace())
	return nil
}

// Acknowledge marks a settled contract as reviewed at the version the player saw. It changes no
// stock.
func (s *Service) Acknowledge(ctx context.Context, a actor.Actor, oid string, expectedVersion uint64) error {
	if err := s.gate(); err != nil {
		return err
	}
	if err := s.d.Store.Acknowledge(ctx, a.Workspace(), oid, expectedVersion, author, s.d.Clock.Now()); err != nil {
		return s.unavailable("store", err)
	}
	return nil
}
