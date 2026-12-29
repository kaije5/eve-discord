// Package fakes holds in-memory implementations of the accounts ports for tests of the use cases
// and of the adapters built on them. Nothing in production code imports it.
package fakes

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

// ErrDown is the failure injected into a fake that is switched off.
var ErrDown = errors.New("fake: the dependency is down")

// OneTime is an in-memory application.OneTime. Values never expire on their own; tests inspect
// Entries and delete keys to model expiry.
type OneTime struct {
	mu      sync.Mutex
	entries map[string]string
	Down    bool
}

func NewOneTime() *OneTime { return &OneTime{entries: map[string]string{}} }

func (o *OneTime) Put(_ context.Context, key, value string, _ time.Duration) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.Down {
		return false, ErrDown
	}
	if _, ok := o.entries[key]; ok {
		return false, nil
	}
	o.entries[key] = value
	return true, nil
}

func (o *OneTime) Take(_ context.Context, key string) (string, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.Down {
		return "", false, ErrDown
	}
	v, ok := o.entries[key]
	delete(o.entries, key)
	return v, ok, nil
}

// Keys lists the stored keys, sorted.
func (o *OneTime) Keys() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for k := range o.entries {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Sessions is an in-memory application.Sessions. It keeps a session until it is revoked, like a
// store that forgot to expire it: the use case must enforce the absolute lifetime itself.
type Sessions struct {
	mu   sync.Mutex
	m    map[string]application.SessionRecord
	Down bool
}

func NewSessions() *Sessions { return &Sessions{m: map[string]application.SessionRecord{}} }

func (s *Sessions) Create(_ context.Context, digest string, rec application.SessionRecord, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Down {
		return false, ErrDown
	}
	if _, ok := s.m[digest]; ok {
		return false, nil
	}
	s.m[digest] = rec
	return true, nil
}

func (s *Sessions) Get(_ context.Context, digest string) (application.SessionRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Down {
		return application.SessionRecord{}, false, ErrDown
	}
	r, ok := s.m[digest]
	return r, ok, nil
}

func (s *Sessions) Revoke(_ context.Context, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Down {
		return ErrDown
	}
	delete(s.m, digest)
	return nil
}

func (s *Sessions) RevokeWorkspace(_ context.Context, ws id.Workspace) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Down {
		return 0, ErrDown
	}
	var n uint64
	for d, r := range s.m {
		if r.Workspace == ws {
			delete(s.m, d)
			n++
		}
	}
	return n, nil
}

// Has reports whether a session is stored under exactly this key.
func (s *Sessions) Has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.m[key]
	return ok
}

// Len is the number of stored sessions.
func (s *Sessions) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// Counter is an in-memory application.Counter.
type Counter struct {
	mu   sync.Mutex
	m    map[string]uint64
	Down bool
}

func NewCounter() *Counter { return &Counter{m: map[string]uint64{}} }

func (c *Counter) Increment(_ context.Context, key string, _ time.Duration) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Down {
		return 0, ErrDown
	}
	c.m[key]++
	return c.m[key], nil
}

// Keys lists the counters, sorted.
func (c *Counter) Keys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for k := range c.m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Identity is a controllable EVE SSO. Exchange returns Claim or Err and counts its calls.
type Identity struct {
	mu       sync.Mutex
	Claim    domain.IdentityClaim
	Err      error
	calls    int
	Verifier []string // the verifier of every exchange, for the PKCE check
	URLBase  string
}

func NewIdentity(claim domain.IdentityClaim) *Identity {
	return &Identity{Claim: claim, URLBase: "https://login.example.test/authorize"}
}

func (i *Identity) AuthorizeURL(_ context.Context, state, challenge string) (string, error) {
	return fmt.Sprintf("%s?state=%s&code_challenge=%s", i.URLBase, state, challenge), nil
}

func (i *Identity) Exchange(_ context.Context, code string, verifier secret.Secret) (domain.IdentityClaim, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.calls++
	i.Verifier = append(i.Verifier, verifier.Reveal())
	if i.Err != nil {
		return domain.IdentityClaim{}, i.Err
	}
	return i.Claim, nil
}

// Calls is how often Exchange ran.
func (i *Identity) Calls() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.calls
}

// Set replaces the identity the next exchange returns.
func (i *Identity) Set(claim domain.IdentityClaim) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.Claim, i.Err = claim, nil
}

// Secrets is a deterministic application.Secrets: state-1, state-2, ... and verifier-N.
type Secrets struct {
	mu sync.Mutex
	n  int
}

func (s *Secrets) State() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return fmt.Sprintf("state%04d", s.n), nil
}

func (s *Secrets) PKCE() (secret.Secret, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return secret.New(fmt.Sprintf("verifier%04d", s.n)), fmt.Sprintf("challenge%04d", s.n), nil
}

// Sink records private messages and returns Result for each.
type Sink struct {
	mu     sync.Mutex
	Result error
	Sent   []Sent
}

// Sent is one recorded message.
type Sent struct {
	User id.DiscordUser
	Msg  notify.DirectMessage
}

func (s *Sink) SendDirect(_ context.Context, user id.DiscordUser, msg notify.DirectMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Sent = append(s.Sent, Sent{user, msg})
	return s.Result
}

func (s *Sink) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Sent)
}

// Alerts is a controllable application.AlertCounter that records the workspaces it was asked about.
type Alerts struct {
	mu    sync.Mutex
	Count uint32
	Err   error
	Asked []id.Workspace
}

func (a *Alerts) ActiveAlerts(_ context.Context, ws id.Workspace) (uint32, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Asked = append(a.Asked, ws)
	return a.Count, a.Err
}

// Hooks records erasures and removal notifications in the order they happened.
type Hooks struct {
	mu      sync.Mutex
	Log     []string
	FailOn  map[string]error // "erase-ws:<module>", "erase-user:<module>", "removed" -> error
	Removed []domain.Removal
}

func (h *Hooks) record(entry string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Log = append(h.Log, entry)
	return h.FailOn[entry]
}

// Entries returns the log.
func (h *Hooks) Entries() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.Log...)
}

type wsEraser struct {
	h    *Hooks
	name string
}

func (e wsEraser) Module() string { return e.name }
func (e wsEraser) EraseWorkspace(_ context.Context, ws id.Workspace) (uint64, error) {
	if err := e.h.record("erase-ws:" + e.name); err != nil {
		return 0, err
	}
	return 1, nil
}

type userEraser struct {
	h    *Hooks
	name string
}

func (e userEraser) Module() string { return e.name }
func (e userEraser) EraseUser(_ context.Context, _ id.DiscordUser) (uint64, error) {
	if err := e.h.record("erase-user:" + e.name); err != nil {
		return 0, err
	}
	return 1, nil
}

type listener struct{ h *Hooks }

func (l listener) CharacterRemoved(_ context.Context, ws id.Workspace, c id.Character) error {
	if err := l.h.record("removed"); err != nil {
		return err
	}
	l.h.mu.Lock()
	l.h.Removed = append(l.h.Removed, domain.Removal{Workspace: ws, Character: c})
	l.h.mu.Unlock()
	return nil
}

// WorkspaceEraser returns an eraser named module.
func (h *Hooks) WorkspaceEraser(module string) application.WorkspaceEraser {
	return wsEraser{h, module}
}

// UserEraser returns an eraser named module.
func (h *Hooks) UserEraser(module string) application.UserEraser { return userEraser{h, module} }

// Listener returns the removal listener.
func (h *Hooks) Listener() application.RemovalListener { return listener{h} }

// Joined is the log as one string, handy in failure messages.
func (h *Hooks) Joined() string { return strings.Join(h.Entries(), ",") }

// Millis is a convenience for tests.
func Millis(n int64) clock.Millis { return clock.Millis(n) }
