// Package memory is an in-process SnoozeStore for the shared suite and consumers' tests.
package memory

import (
	"context"
	"sync"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/today/application"
)

// Snoozes implements application.SnoozeStore. Safe for concurrent use.
type Snoozes struct {
	mu   sync.Mutex
	rows map[id.Workspace]map[string]string
}

var _ application.SnoozeStore = (*Snoozes)(nil)

func NewSnoozes() *Snoozes { return &Snoozes{rows: map[id.Workspace]map[string]string{}} }

func (s *Snoozes) List(_ context.Context, a actor.Actor) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, v := range s.rows[a.Workspace()] {
		out[k] = v
	}
	return out, nil
}

func (s *Snoozes) Put(_ context.Context, a actor.Actor, key, evidence string, _ clock.Millis, limit int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := s.rows[a.Workspace()]
	if rows == nil {
		rows = map[string]string{}
		s.rows[a.Workspace()] = rows
	}
	if _, exists := rows[key]; !exists && len(rows) >= limit {
		return attention.ErrTooMany
	}
	rows[key] = evidence
	return nil
}

func (s *Snoozes) Delete(_ context.Context, a actor.Actor, keys []string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, k := range keys {
		if _, ok := s.rows[a.Workspace()][k]; ok {
			delete(s.rows[a.Workspace()], k)
			n++
		}
	}
	return n, nil
}
