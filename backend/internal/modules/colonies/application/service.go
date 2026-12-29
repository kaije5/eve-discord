package application

import (
	"context"
	"errors"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
)

const (
	// maxCollected is a typo guard on a confirmation, far above any colony.
	maxCollected = 1_000_000_000_000
	maxKeyLen    = 128
)

// Options are the settings of the service.
type Options struct {
	// Enabled is the module flag. Off, the console answers colonies.ErrDisabled; confirmed pickups
	// stay readable because they are the pilot's record.
	Enabled    bool
	StaleAfter time.Duration
}

// Service is the colonies console: labeled views, bounded pickup proposals and idempotent
// confirmations. A forecast is only ever shown; nothing here writes stock or a reservation.
type Service struct {
	store Store
	book  *domain.Book
	clk   clock.Clock
	ids   IDs
	opts  Options
}

// NewService returns the console. A nil book makes every recipe unknown.
func NewService(store Store, book *domain.Book, clk clock.Clock, ids IDs, opts Options) *Service {
	return &Service{store: store, book: book, clk: clk, ids: ids, opts: opts}
}

func (s *Service) gate() error {
	if !s.opts.Enabled {
		return colonies.ErrDisabled
	}
	return nil
}

func (s *Service) analysis(l domain.Layout) domain.Analysis {
	return domain.Analyze(l, s.book, s.clk.Now(), s.opts.StaleAfter)
}

func expectedLines(st StoredLayout, a domain.Analysis) []colonies.ExpectedLine {
	out := make([]colonies.ExpectedLine, 0, len(a.Forecasts))
	for _, f := range a.Forecasts {
		out = append(out, colonies.ExpectedLine{
			Character: st.Layout.Character, PlanetID: st.Layout.PlanetID, PinID: f.PinID, Type: f.Type,
			Kind: f.Kind, Quantity: colonies.Assumed(f.Amount), Until: f.Until, ObservedAt: st.ObservedAt,
		})
	}
	return out
}

func (s *Service) colony(st StoredLayout) ColonyView {
	a := s.analysis(st.Layout)
	pins := make([]PinView, 0, len(st.Layout.Pins))
	for _, p := range st.Layout.Pins {
		var expiry *clock.Millis
		if p.Role == domain.RoleExtractor {
			expiry = p.Extractor.Expiry
		}
		pins = append(pins, PinView{PinID: p.PinID, Type: p.Type, Expiry: expiry, Contents: p.Contents})
	}
	return ColonyView{
		Character: st.Layout.Character, PlanetID: st.Layout.PlanetID, PlanetType: st.Layout.PlanetType,
		LastUpdate: st.Layout.LastUpdate, ObservedAt: st.ObservedAt, Pins: pins, Flags: a.Flags,
		Expected: expectedLines(st, a),
	}
}

func pickupView(p Pickup) PickupView {
	basis := colonies.BasisAssumed
	if p.Basis == colonies.BasisObserved {
		basis = colonies.BasisObserved
	}
	amount := p.Proposed
	return PickupView{
		ID: p.ID, Character: p.Character, PlanetID: p.PlanetID, Type: p.Type,
		Proposed: colonies.Quantity{Amount: &amount, Basis: basis}, Collected: p.Collected,
		State: p.State, ProposedAt: p.ProposedAt, ConfirmedAt: p.ConfirmedAt,
	}
}

func (s *Service) pickups(ctx context.Context, ws id.Workspace) ([]PickupView, error) {
	rows, err := s.store.Pickups(ctx, ws)
	if err != nil {
		return nil, err
	}
	out := make([]PickupView, 0, len(rows))
	for _, p := range rows {
		out = append(out, pickupView(p))
	}
	return out, nil
}

// Overview is every colony and pickup of the actor's workspace.
func (s *Service) Overview(ctx context.Context, a actor.Actor) (Overview, error) {
	if err := s.gate(); err != nil {
		return Overview{}, err
	}
	layouts, err := s.store.Layouts(ctx, a.Workspace())
	if err != nil {
		return Overview{}, err
	}
	o := Overview{Colonies: make([]ColonyView, 0, len(layouts))}
	for _, l := range layouts {
		o.Colonies = append(o.Colonies, s.colony(l))
	}
	if o.Pickups, err = s.pickups(ctx, a.Workspace()); err != nil {
		return Overview{}, err
	}
	return o, nil
}

// ProposePickup records what the pilot means to collect from a colony. What may be proposed is the
// observed contents of its storage pins plus its forecast, and nothing else; the part above the
// observed contents is labeled Assumed. A proposal is not a movement: only a confirmation is.
func (s *Service) ProposePickup(ctx context.Context, a actor.Actor, ch id.Character, planet uint64, t id.Type, quantity uint64) (PickupView, error) {
	if err := s.gate(); err != nil {
		return PickupView{}, err
	}
	if quantity == 0 || quantity > maxCollected {
		return PickupView{}, colonies.ErrInvalid
	}
	p, err := s.store.InsertPickup(ctx, a.Workspace(), ch, planet,
		NewPickup{ID: s.ids.Hex(), Type: t, Quantity: quantity, Now: s.clk.Now()},
		func(st StoredLayout) (colonies.Basis, error) {
			basis, err := domain.BoundPickup(st.Layout, s.analysis(st.Layout), t, quantity)
			if errors.Is(err, domain.ErrOverBound) {
				return 0, colonies.ErrInvalid
			}
			return basis, err
		})
	if err != nil {
		return PickupView{}, err
	}
	return pickupView(p), nil
}

// ConfirmPickup records what the pilot reports having collected. The key makes it idempotent: one
// conditional update decides, so of any number of racing confirmations exactly one moves the
// pickup out of `proposed`, and a repeat with the same key and amount returns the same pickup.
func (s *Service) ConfirmPickup(ctx context.Context, a actor.Actor, pickup string, collected uint64, key string) (PickupView, error) {
	if err := s.gate(); err != nil {
		return PickupView{}, err
	}
	if key == "" || len(key) > maxKeyLen || collected > maxCollected {
		return PickupView{}, colonies.ErrInvalid
	}
	p, changed, err := s.store.ConfirmPickup(ctx, a.Workspace(), pickup, collected, key, s.clk.Now())
	if err != nil {
		return PickupView{}, err
	}
	if changed {
		return pickupView(p), nil
	}
	sameKey := p.ConfirmKey == key
	sameAmount := p.Collected != nil && *p.Collected == collected
	switch {
	case sameKey && sameAmount:
		return pickupView(p), nil
	case sameKey:
		return PickupView{}, colonies.ErrConflict
	}
	return PickupView{}, colonies.ErrWrongState
}

// Expected is the forecast of every colony of the workspace. It is an estimate and never stock.
func (s *Service) Expected(ctx context.Context, ws id.Workspace) ([]colonies.ExpectedLine, error) {
	if err := s.gate(); err != nil {
		return nil, err
	}
	layouts, err := s.store.Layouts(ctx, ws)
	if err != nil {
		return nil, err
	}
	var out []colonies.ExpectedLine
	for _, l := range layouts {
		out = append(out, expectedLines(l, s.analysis(l.Layout))...)
	}
	return out, nil
}

// Collected are the confirmed pickups. They stay readable with the module switched off: they are
// the pilot's record.
func (s *Service) Collected(ctx context.Context, ws id.Workspace) ([]colonies.CollectedMovement, error) {
	rows, err := s.store.Pickups(ctx, ws)
	if err != nil {
		return nil, err
	}
	var out []colonies.CollectedMovement
	for _, p := range rows {
		if p.State != Confirmed || p.Collected == nil || p.ConfirmedAt == nil {
			continue
		}
		out = append(out, colonies.CollectedMovement{
			PickupID: p.ID, Character: p.Character, PlanetID: p.PlanetID, Type: p.Type,
			Quantity: *p.Collected, ConfirmedAt: *p.ConfirmedAt,
		})
	}
	return out, nil
}
