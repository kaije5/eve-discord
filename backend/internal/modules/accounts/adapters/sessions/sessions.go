// Package sessions stores browser sessions of the accounts module in Redis, keyed by the digest of
// the session token. A flushed Redis ends every session: the user signs in again.
package sessions

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
)

// backend is the part of the Redis state this adapter needs.
type backend interface {
	CreateSession(ctx context.Context, digest, scope, payload string, ttl time.Duration) (bool, error)
	GetSession(ctx context.Context, digest string) (string, bool, error)
	RevokeSession(ctx context.Context, digest string) error
	RevokeScope(ctx context.Context, scope string) (uint64, error)
}

// Store implements application.Sessions.
type Store struct{ b backend }

// New wraps the Redis state.
func New(b backend) *Store { return &Store{b: b} }

var _ application.Sessions = (*Store)(nil)

type payload struct {
	Workspace string       `json:"workspace"`
	ExpiresAt clock.Millis `json:"expires_at"`
}

func (s *Store) Create(ctx context.Context, digest string, rec application.SessionRecord, ttl time.Duration) (bool, error) {
	raw, err := json.Marshal(payload{Workspace: rec.Workspace.String(), ExpiresAt: rec.ExpiresAt})
	if err != nil {
		return false, err
	}
	return s.b.CreateSession(ctx, digest, rec.Workspace.String(), string(raw), ttl)
}

// Get returns a live session. A payload that cannot be read is treated as absent: it can never be
// a session this code created, and denial is the safe reading.
func (s *Store) Get(ctx context.Context, digest string) (application.SessionRecord, bool, error) {
	raw, found, err := s.b.GetSession(ctx, digest)
	if err != nil || !found {
		return application.SessionRecord{}, false, err
	}
	var p payload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		slog.Warn("stored session could not be read")
		return application.SessionRecord{}, false, nil
	}
	ws, err := id.ParseWorkspace(p.Workspace)
	if err != nil {
		slog.Warn("stored session names an invalid workspace")
		return application.SessionRecord{}, false, nil
	}
	return application.SessionRecord{Workspace: ws, ExpiresAt: p.ExpiresAt}, true, nil
}

func (s *Store) Revoke(ctx context.Context, digest string) error {
	return s.b.RevokeSession(ctx, digest)
}

func (s *Store) RevokeWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	return s.b.RevokeScope(ctx, ws.String())
}
