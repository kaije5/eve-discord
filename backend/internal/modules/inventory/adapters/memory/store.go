// Package memory is an in-process inventory.Store for the shared conformance suite and for
// consumers' tests. It serialises writers per workspace the way the PostgreSQL provider will
// (one workspace lock, then read, then insert). The concrete PostgreSQL proofs are G05.
package memory

import (
	"context"
	"math"
	"sync"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

type observation struct {
	eligible uint64
	at       clock.Millis
}

type workspace struct {
	mu       sync.Mutex
	groups   map[inventory.GroupKey]observation
	sourceAt map[inventory.Source]clock.Millis
	floors   map[id.Type]uint64
	records  map[id.Reservation]*application.Record
	byKey    map[string]id.Reservation
}

// Store implements application.Store.
type Store struct {
	mu sync.Mutex
	ws map[id.Workspace]*workspace
}

var _ application.Store = (*Store)(nil)

func New() *Store { return &Store{ws: map[id.Workspace]*workspace{}} }

// AddWorkspace creates an empty workspace.
func (s *Store) AddWorkspace(w id.Workspace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ws[w] = &workspace{
		groups: map[inventory.GroupKey]observation{}, sourceAt: map[inventory.Source]clock.Millis{},
		floors: map[id.Type]uint64{}, records: map[id.Reservation]*application.Record{}, byKey: map[string]id.Reservation{},
	}
}

func (s *Store) get(w id.Workspace) (*workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ws, ok := s.ws[w]; ok {
		return ws, nil
	}
	return nil, application.ErrWorkspaceGone
}

// Observe commits a stock observation of one group at time at (the stand-in for a snapshot sync).
func (s *Store) Observe(w id.Workspace, g inventory.GroupKey, eligible uint64, at clock.Millis) error {
	ws, err := s.get(w)
	if err != nil {
		return err
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.groups[g] = observation{eligible, at}
	if at > ws.sourceAt[g.Source] {
		ws.sourceAt[g.Source] = at
	}
	return nil
}

// SetFloor protects a quantity of an item type.
func (s *Store) SetFloor(w id.Workspace, t id.Type, quantity uint64) error {
	ws, err := s.get(w)
	if err != nil {
		return err
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.floors[t] = quantity
	return nil
}

// Erase removes a workspace and everything in it.
func (s *Store) Erase(w id.Workspace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ws, w)
}

func (s *Store) Read(ctx context.Context, w id.Workspace, fn func(application.View) error) error {
	ws, err := s.get(w)
	if err != nil {
		return err
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn(&tx{ws: ws})
}

// Write runs fn under the workspace lock. Changes apply only if fn returns nil.
func (s *Store) Write(ctx context.Context, w id.Workspace, fn func(application.Tx) error) error {
	ws, err := s.get(w)
	if err != nil {
		return err
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	t := &tx{ws: ws, pendingState: map[id.Reservation]pendingState{}}
	if err := fn(t); err != nil {
		return err
	}
	for _, rec := range t.inserted {
		r := rec
		ws.records[r.Reservation.ID] = &r
		ws.byKey[r.Key] = r.Reservation.ID
	}
	for rid, p := range t.pendingState {
		rec := ws.records[rid]
		rec.Reservation.State, rec.UpdatedAt = p.state, p.at
	}
	return nil
}

type pendingState struct {
	state inventory.State
	at    clock.Millis
}

type tx struct {
	ws           *workspace
	inserted     []application.Record
	pendingState map[id.Reservation]pendingState
}

func (t *tx) Groups(typeID id.Type) ([]domain.GroupState, uint64, error) {
	states := map[inventory.GroupKey]*domain.GroupState{}
	for g, o := range t.ws.groups {
		if g.TypeID == typeID {
			states[g] = &domain.GroupState{Key: g, Eligible: o.eligible, ObservedAt: o.at}
		}
	}
	for _, rec := range t.records() {
		g := rec.Reservation.Group
		if g.TypeID != typeID || rec.Reservation.State == inventory.Released {
			continue
		}
		st := states[g]
		if st == nil {
			// A group the latest observation does not contain holds no stock; it is observed as
			// of its source's latest snapshot, and never pending when the source has none.
			observed := clock.Millis(math.MaxInt64)
			if at, ok := t.ws.sourceAt[g.Source]; ok && !g.Source.IsManual() {
				observed = at
			}
			st = &domain.GroupState{Key: g, ObservedAt: observed}
			states[g] = st
		}
		if rec.Reservation.State == inventory.Active {
			st.ActiveReserved += rec.Reservation.Quantity
		} else if rec.UpdatedAt >= st.ObservedAt {
			st.ConsumedPending += rec.Reservation.Quantity
		}
	}
	out := make([]domain.GroupState, 0, len(states))
	for _, st := range states {
		out = append(out, *st)
	}
	return out, t.ws.floors[typeID], nil
}

// records merges committed records with this transaction's pending changes.
func (t *tx) records() []application.Record {
	var out []application.Record
	for _, r := range t.ws.records {
		rec := *r
		if p, ok := t.pendingState[rec.Reservation.ID]; ok {
			rec.Reservation.State, rec.UpdatedAt = p.state, p.at
		}
		out = append(out, rec)
	}
	return append(out, t.inserted...)
}

func (t *tx) ByKey(key string) (application.Record, bool) {
	for _, r := range t.inserted {
		if r.Key == key {
			return r, true
		}
	}
	rid, ok := t.ws.byKey[key]
	if !ok {
		return application.Record{}, false
	}
	return t.ByID(rid)
}

func (t *tx) ByID(rid id.Reservation) (application.Record, bool) {
	for _, r := range t.inserted {
		if r.Reservation.ID == rid {
			return r, true
		}
	}
	r, ok := t.ws.records[rid]
	if !ok {
		return application.Record{}, false
	}
	rec := *r
	if p, ok := t.pendingState[rid]; ok {
		rec.Reservation.State, rec.UpdatedAt = p.state, p.at
	}
	return rec, true
}

func (t *tx) Insert(r application.Record) { t.inserted = append(t.inserted, r) }

func (t *tx) SetState(rid id.Reservation, state inventory.State, at clock.Millis) {
	t.pendingState[rid] = pendingState{state, at}
}
