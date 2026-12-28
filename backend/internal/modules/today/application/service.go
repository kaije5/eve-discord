// Package application merges attention sources into Today. It owns the interfaces it consumes:
// a Source per module and a SnoozeStore. Adding a source is a provider, wiring and tests; this
// package has no branch on any module.
package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/domain"
)

// SnoozeLimit is the most snoozes one workspace may hold.
const SnoozeLimit = 200

// Source is a module's view of what needs the pilot. It takes the verified actor; authorisation
// of the workspace is the caller's. It returns attention.ErrDisabled when the module is off and
// any other error when it cannot be read.
type Source interface {
	Module() string
	Items(ctx context.Context, a actor.Actor) ([]attention.Item, error)
}

// SnoozeStore keeps (key, evidence) pairs per workspace.
type SnoozeStore interface {
	List(ctx context.Context, a actor.Actor) (map[string]string, error)
	// Put inserts or replaces a snooze, or returns attention.ErrTooMany when a new key would take
	// the workspace past limit. The count and the write are one step.
	Put(ctx context.Context, a actor.Actor, key, evidence string, now clock.Millis, limit int) error
	// Delete removes the named snoozes and returns how many existed.
	Delete(ctx context.Context, a actor.Actor, keys []string) (int, error)
}

// Service implements the Today console over sources.
type Service struct {
	sources []Source
	store   SnoozeStore
	clock   clock.Clock
}

// New returns a Service. Sources are read in the given order; duplicate module names are a
// wiring error the composition root must refuse (see app wiring tests).
func New(sources []Source, store SnoozeStore, c clock.Clock) *Service {
	return &Service{sources: sources, store: store, clock: c}
}

type gathered struct {
	items    []attention.Item
	reports  []attention.SourceReport
	answered map[string]bool
}

func (s *Service) gather(ctx context.Context, a actor.Actor) (gathered, error) {
	g := gathered{answered: map[string]bool{}}
	for _, src := range s.sources {
		if err := ctx.Err(); err != nil {
			return gathered{}, err
		}
		items, err := src.Items(ctx, a)
		switch {
		case err == nil:
			g.items = append(g.items, items...)
			g.answered[src.Module()] = true
			g.reports = append(g.reports, attention.SourceReport{Module: src.Module(), State: attention.SourceOK})
		case errors.Is(err, attention.ErrDisabled):
		case ctx.Err() != nil:
			return gathered{}, ctx.Err()
		default:
			g.reports = append(g.reports, attention.SourceReport{Module: src.Module(), State: attention.SourceUnavailable})
		}
	}
	return g, nil
}

func storeFailure(err error) error {
	if err == nil || errors.Is(err, attention.ErrTooMany) || errors.Is(err, attention.ErrNotFound) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return attention.ErrTodayDown
}

// Overview returns the ranked view and drops snoozes whose problem is gone.
func (s *Service) Overview(ctx context.Context, a actor.Actor) (attention.View, error) {
	g, err := s.gather(ctx, a)
	if err != nil {
		return attention.View{}, err
	}
	snoozes, err := s.store.List(ctx, a)
	if err != nil {
		return attention.View{}, storeFailure(err)
	}
	shown, hidden, ended := domain.Reconcile(g.items, snoozes, g.answered)
	if len(ended) > 0 {
		if _, err := s.store.Delete(ctx, a, ended); err != nil {
			return attention.View{}, storeFailure(err)
		}
	}
	return attention.View{Items: shown, Snoozed: hidden, Sources: g.reports}, nil
}

// Snooze hides a current item until its evidence changes. Repeating it is safe. A key that is
// not a current item of the actor's workspace, foreign or invented, is ErrNotFound.
func (s *Service) Snooze(ctx context.Context, a actor.Actor, key string) error {
	g, err := s.gather(ctx, a)
	if err != nil {
		return err
	}
	for _, i := range g.items {
		if i.Key == key {
			return storeFailure(s.store.Put(ctx, a, key, i.Evidence, s.clock.Now(), SnoozeLimit))
		}
	}
	return attention.ErrNotFound
}

// Unsnooze shows an item again. A key with no snooze is ErrNotFound.
func (s *Service) Unsnooze(ctx context.Context, a actor.Actor, key string) error {
	n, err := s.store.Delete(ctx, a, []string{key})
	if err != nil {
		return storeFailure(err)
	}
	if n == 0 {
		return attention.ErrNotFound
	}
	return nil
}
