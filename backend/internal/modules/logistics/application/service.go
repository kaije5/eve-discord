package application

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

// Deps are what the trip service needs. Every field but Stock lines is required; New refuses a
// missing one, so a half-wired module stops start-up instead of failing on first use.
type Deps struct {
	Store      Store
	Stock      Reservations
	Volumes    Volumes
	Catalog    Catalog
	StockLines Stock
	Clock      clock.Clock
	IDs        id.Generator
	// ActorFor is the verified actor of a stored workspace id, for work that no request started: the
	// retry of a stock release. The composition root provides it.
	ActorFor func(id.Workspace) actor.Actor
	Settings Settings
}

// Service is the one place that decides what a trip may do. The web API and Discord both call it,
// so both show one state. Stock is reached only through the consumer-defined ports.
type Service struct {
	d     Deps
	alloc *Allocator
	// locks serialize stock mutations of a workspace inside this process without holding a database
	// transaction across inventory calls. A fixed number bounds memory. They only save work:
	// correctness across processes rests on the trip row lock, the conditional line updates and
	// the reservation's idempotency key.
	locks [64]sync.Mutex
	idMu  sync.Mutex
	last  int64
	count uint32
}

// New builds the service.
func New(d Deps) (*Service, error) {
	switch {
	case d.Store == nil, d.Stock == nil, d.Volumes == nil, d.Catalog == nil, d.Clock == nil, d.IDs == nil, d.ActorFor == nil:
		return nil, errors.New("logistics: a required dependency is missing")
	}
	return &Service{d: d, alloc: NewAllocator(d.Stock)}, nil
}

// lockStock serializes stock mutations of one workspace in this process.
func (s *Service) lockStock(ws id.Workspace) func() {
	h := fnv.New64a()
	_, _ = h.Write([]byte(ws.String()))
	m := &s.locks[h.Sum64()%uint64(len(s.locks))]
	m.Lock()
	return m.Unlock
}

func workspaceOf(a actor.Actor) (id.Workspace, error) {
	if a.IsZero() {
		return id.Workspace{}, ErrNotFound
	}
	return a.Workspace(), nil
}

func (s *Service) requireDispatch() error {
	if s.d.Settings.DispatchEnabled {
		return nil
	}
	return ErrPaused
}

// clean is a trimmed text of 1 to 80 characters without control characters.
func clean(text string) (string, error) {
	t := strings.TrimSpace(text)
	if n := utf8.RuneCountInString(t); n < 1 || n > MaxText || strings.IndexFunc(t, unicode.IsControl) >= 0 {
		return "", Invalid("Use 1 to 80 characters without line breaks.")
	}
	return t, nil
}

// newID is a 32-character lowercase hex id that sorts in creation order within a process: 12 hex
// digits of milliseconds, 8 of a counter that breaks ties inside one millisecond, 12 random.
// PostgreSQL has no insertion-order column to fall back on, so holds and lines are listed by id.
// Ids from several processes order by time and are unique either way.
func (s *Service) newID() string {
	now := int64(s.d.Clock.Now()) & 0xffff_ffff_ffff
	s.idMu.Lock()
	if now > s.last {
		s.last, s.count = now, 0
	} else {
		s.count++
	}
	ms, c := s.last, s.count
	s.idMu.Unlock()
	return fmt.Sprintf("%012x%08x%s", ms, c, s.d.IDs.Hex()[:12])
}

func states(lines []LineRow) []domain.LineState {
	out := make([]domain.LineState, len(lines))
	for i, l := range lines {
		out[i] = l.State()
	}
	return out
}

func sat(a, b uint64) uint64 {
	if s := a + b; s >= a {
		return s
	}
	return ^uint64(0)
}

func satMul(a, b uint64) uint64 {
	if a != 0 && b > ^uint64(0)/a {
		return ^uint64(0)
	}
	return a * b
}

// view turns a record into what callers see. Names come from the catalog; one that cannot be read
// is shown as unknown.
func (s *Service) view(ctx context.Context, rec Record) TripView {
	now := s.d.Clock.Now()
	st := states(rec.Lines)
	names := map[id.Type]*string{}
	for _, l := range rec.Lines {
		if _, seen := names[l.TypeID]; !seen {
			var name *string
			if n, found, err := s.d.Catalog.ItemName(ctx, l.TypeID); err == nil && found {
				name = &n
			}
			names[l.TypeID] = name
		}
	}
	volume := func(l LineRow) uint64 { return satMul(l.Quantity, l.UnitVolumeMicroM3) }
	holds := make([]HoldView, len(rec.Holds))
	for i, h := range rec.Holds {
		used := func(leg domain.Leg) uint64 {
			var sum uint64
			for _, l := range rec.Lines {
				if l.HoldID == h.ID && l.Leg == leg {
					sum = sat(sum, volume(l))
				}
			}
			return sum
		}
		holds[i] = HoldView{ID: h.ID, Name: h.Name, CapacityMicroM3: h.CapacityMicroM3, Specialised: h.Specialised,
			Accepted: h.Accepted, UsedOutboundMicroM3: used(domain.Outbound), UsedReturnMicroM3: used(domain.Return)}
	}
	lines := make([]LineView, len(rec.Lines))
	for i, l := range rec.Lines {
		lines[i] = LineView{ID: l.ID, Leg: l.Leg, TypeID: l.TypeID, TypeName: names[l.TypeID], Quantity: l.Quantity,
			HoldID: l.HoldID, LoadedVolumeMicroM3: volume(l), Source: l.Source, RequirementRef: l.RequirementRef,
			ValueLimitHundredths: l.ValueLimitHundredths, Allocated: l.Allocated(),
			Collected: l.Collected, Delivered: l.Delivered, Returned: l.Returned, Lost: l.Lost}
	}
	history := append([]CustodyEvent(nil), rec.Events...)
	var exit *ExitView
	if e := rec.Trip.Exit; e != nil {
		exit = &ExitView{Label: e.Label, Kind: e.Kind, ReportedAt: e.At, State: domain.ExitStateAt(e.At, now, s.d.Settings.ExitStaleAfter)}
	}
	return TripView{ID: rec.Trip.ID, Name: rec.Trip.Name, Version: rec.Trip.Version,
		Phase: domain.PhaseOf(rec.Trip.CancelledAt != nil, st), CustodyOpen: domain.CustodyOpen(st), UpdatedAt: rec.Trip.UpdatedAt,
		OriginLabel: rec.Trip.OriginLabel, DestinationLabel: rec.Trip.DestinationLabel,
		Outbound: rec.Trip.Outbound, Inbound: rec.Trip.Inbound, Exit: exit, Holds: holds, Lines: lines,
		History: history, DispatchEnabled: s.d.Settings.DispatchEnabled}
}

// Get reads one trip in one snapshot.
func (s *Service) Get(ctx context.Context, a actor.Actor, trip string) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	rec, err := s.d.Store.Trip(ctx, ws, trip)
	if err != nil {
		return TripView{}, err
	}
	return s.view(ctx, rec), nil
}

// List reads the workspace's trips, newest change first.
func (s *Service) List(ctx context.Context, a actor.Actor) ([]TripSummary, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return nil, err
	}
	trips, lines, err := s.d.Store.Trips(ctx, ws)
	if err != nil {
		return nil, err
	}
	byTrip := map[string][]LineRow{}
	for _, l := range lines {
		byTrip[l.TripID] = append(byTrip[l.TripID], l)
	}
	out := make([]TripSummary, 0, len(trips))
	for _, t := range trips {
		mine := byTrip[t.ID]
		st := states(mine)
		sum := TripSummary{ID: t.ID, Name: t.Name, Version: t.Version, Phase: domain.PhaseOf(t.CancelledAt != nil, st),
			CustodyOpen: domain.CustodyOpen(st), UpdatedAt: t.UpdatedAt}
		for _, l := range mine {
			if t.CancelledAt == nil && l.Quantity > l.Collected {
				sum.ToCollect = sat(sum.ToCollect, l.Quantity-l.Collected)
			}
			if r := sat(sat(l.Delivered, l.Returned), l.Lost); l.Collected > r {
				sum.InCustody = sat(sum.InCustody, l.Collected-r)
			}
		}
		out = append(out, sum)
	}
	return out, nil
}

// write runs one trip change and reads the trip back in the same transaction.
func (s *Service) write(ctx context.Context, ws id.Workspace, trip string, fn func(ctx context.Context, tx Tx) error) (TripView, error) {
	var rec Record
	err := s.d.Store.Update(ctx, ws, func(ctx context.Context, tx Tx) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		var err error
		rec, err = tx.Record(ctx, trip)
		return err
	})
	if err != nil {
		return TripView{}, err
	}
	return s.view(ctx, rec), nil
}

// Create makes an empty draft trip. The open-trip limit is counted under the workspace lock, or two
// creates could both pass it.
func (s *Service) Create(ctx context.Context, a actor.Actor, n NewTrip) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	if err := s.requireDispatch(); err != nil {
		return TripView{}, err
	}
	name, err := clean(n.Name)
	if err != nil {
		return TripView{}, err
	}
	origin, err := clean(n.OriginLabel)
	if err != nil {
		return TripView{}, err
	}
	dest, err := clean(n.DestinationLabel)
	if err != nil {
		return TripView{}, err
	}
	tid, now := s.newID(), s.d.Clock.Now()
	return s.write(ctx, ws, tid, func(ctx context.Context, tx Tx) error {
		found, err := tx.LockWorkspace(ctx)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		open, err := tx.CountOpenTrips(ctx)
		if err != nil {
			return err
		}
		if open >= MaxTrips {
			return Blocked("Too many open trips. Finish or cancel one first.")
		}
		return tx.InsertTrip(ctx, tid, name, origin, dest, now)
	})
}

// Edit changes a trip's header and route notes, guarded by the version the caller saw.
func (s *Service) Edit(ctx context.Context, a actor.Actor, trip string, version uint64, e TripEdit) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	var h [3]string
	for i, in := range []string{e.Name, e.OriginLabel, e.DestinationLabel} {
		if h[i], err = clean(in); err != nil {
			return TripView{}, err
		}
	}
	e.Name, e.OriginLabel, e.DestinationLabel = h[0], h[1], h[2]
	now := s.d.Clock.Now()
	return s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Bump(ctx, trip, version, now); err != nil {
			return err
		}
		return tx.UpdateHeader(ctx, trip, e)
	})
}

// AddHold declares a hold. Capacity is typed by the pilot, never inferred from a ship.
func (s *Service) AddHold(ctx context.Context, a actor.Actor, trip string, version uint64, spec HoldSpec) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	name, err := clean(spec.Name)
	if err != nil {
		return TripView{}, err
	}
	if spec.CapacityMicroM3 == 0 || spec.CapacityMicroM3 > 1<<63-1 {
		return TripView{}, Invalid("Capacity must be more than zero.")
	}
	var accepted []id.Type
	if spec.Specialised {
		accepted = append([]id.Type{}, spec.Accepted...)
		sort.Slice(accepted, func(i, j int) bool { return accepted[i] < accepted[j] })
		accepted = dedup(accepted)
		if len(accepted) > MaxAcceptedTypes {
			return TripView{}, Invalid("A hold can list at most 50 item types.")
		}
	}
	now := s.d.Clock.Now()
	hold := HoldRow{ID: s.newID(), Name: name, CapacityMicroM3: spec.CapacityMicroM3, Specialised: spec.Specialised, Accepted: accepted}
	return s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Bump(ctx, trip, version, now); err != nil {
			return err
		}
		n, err := tx.CountHolds(ctx, trip)
		if err != nil {
			return err
		}
		if n >= MaxHolds {
			return Blocked("Too many holds on this trip.")
		}
		return tx.InsertHold(ctx, trip, hold)
	})
}

func dedup(sorted []id.Type) []id.Type {
	out := sorted[:0]
	for i, t := range sorted {
		if i == 0 || t != sorted[i-1] {
			out = append(out, t)
		}
	}
	return out
}

// RemoveHold drops a hold that no line uses.
func (s *Service) RemoveHold(ctx context.Context, a actor.Actor, trip string, version uint64, hold string) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	now := s.d.Clock.Now()
	return s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Bump(ctx, trip, version, now); err != nil {
			return err
		}
		lines, err := tx.Lines(ctx, trip)
		if err != nil {
			return err
		}
		for _, l := range lines {
			if l.HoldID == hold {
				return Blocked("Remove the lines in this hold before removing it.")
			}
		}
		ok, err := tx.DeleteHold(ctx, trip, hold)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		return nil
	})
}

// ReportExit sets the exit report, or confirms it again. The report time is now.
func (s *Service) ReportExit(ctx context.Context, a actor.Actor, trip string, version uint64, r ExitReport) (TripView, error) {
	ws, err := workspaceOf(a)
	if err != nil {
		return TripView{}, err
	}
	label, err := clean(r.Label)
	if err != nil {
		return TripView{}, err
	}
	if r.Kind != ExitGate && r.Kind != ExitWormhole {
		return TripView{}, Invalid("The exit is a gate or a wormhole.")
	}
	now := s.d.Clock.Now()
	return s.write(ctx, ws, trip, func(ctx context.Context, tx Tx) error {
		if _, err := tx.Bump(ctx, trip, version, now); err != nil {
			return err
		}
		return tx.SetExit(ctx, trip, label, r.Kind, now)
	})
}

func warn(msg string) { slog.Warn(msg) }
