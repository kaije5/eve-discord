// Package redisstate keeps the short-lived state of sign-in in Redis: one-time values (OAuth
// state), fixed-window counters (rate limits) and sessions looked up by the digest of their
// token. Everything here can be lost: a flushed Redis ends every session and forgets pending
// sign-ins, and callers treat a missing value as denial, never as permission.
//
// The package stores opaque strings. What a session means belongs to the module that uses it.
package redisstate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store is the Redis-backed state, namespaced like the job keys.
type Store struct {
	c  *redis.Client
	ns string
}

// New rejects an empty namespace: keys without one would collide between environments.
func New(c *redis.Client, namespace string) (*Store, error) {
	if c == nil {
		return nil, errors.New("redisstate: no client")
	}
	if strings.TrimSpace(namespace) == "" {
		return nil, errors.New("redisstate: the key namespace must not be empty")
	}
	return &Store{c: c, ns: namespace}, nil
}

func (s *Store) oneTimeKey(k string) string  { return s.ns + ":ephemeral:" + k }
func (s *Store) counterKey(k string) string  { return s.ns + ":counter:" + k }
func (s *Store) sessionKey(d string) string  { return s.ns + ":session:" + d }
func (s *Store) scopeIndex(sc string) string { return s.ns + ":session-scope:" + sc }

// fail hides the Redis address and any value from the error.
func fail(op string, err error) error { return fmt.Errorf("redis state: %s: %w", op, err) }

func millis(ttl time.Duration) int64 { return max(ttl.Milliseconds(), 1) }

// Put stores value under key unless it exists; false means it existed.
func (s *Store) Put(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	ok, err := s.c.SetNX(ctx, s.oneTimeKey(key), value, time.Duration(millis(ttl))*time.Millisecond).Result()
	if err != nil {
		return false, fail("put", err)
	}
	return ok, nil
}

// Take reads and deletes in one step, so of any number of concurrent callers one gets the value.
func (s *Store) Take(ctx context.Context, key string) (string, bool, error) {
	v, err := s.c.GetDel(ctx, s.oneTimeKey(key)).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fail("take", err)
	}
	return v, true, nil
}

var incrementScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return n`)

// Increment adds one and returns the new value. The window starts at the first increment and
// later increments never extend it.
func (s *Store) Increment(ctx context.Context, key string, ttl time.Duration) (uint64, error) {
	n, err := incrementScript.Run(ctx, s.c, []string{s.counterKey(key)}, millis(ttl)).Int64()
	if err != nil {
		return 0, fail("increment", err)
	}
	if n < 0 {
		return 0, fail("increment", errors.New("negative counter"))
	}
	return uint64(n), nil
}

var createSession = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then return 0 end
redis.call('HSET', KEYS[1], 'scope', ARGV[1], 'payload', ARGV[2])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
for _, d in ipairs(redis.call('SMEMBERS', KEYS[2])) do
  if redis.call('EXISTS', ARGV[5] .. d) == 0 then redis.call('SREM', KEYS[2], d) end
end
redis.call('SADD', KEYS[2], ARGV[4])
local cur = redis.call('PTTL', KEYS[2])
if cur < tonumber(ARGV[3]) then redis.call('PEXPIRE', KEYS[2], ARGV[3]) end
return 1`)

// CreateSession stores a session under its token digest and adds it to the scope's index, dropping
// the entries of sessions that have expired since. false means a session with that digest exists.
func (s *Store) CreateSession(ctx context.Context, digest, scope, payload string, ttl time.Duration) (bool, error) {
	n, err := createSession.Run(ctx, s.c, []string{s.sessionKey(digest), s.scopeIndex(scope)}, scope, payload, millis(ttl), digest, s.ns+":session:").Int64()
	if err != nil {
		return false, fail("create session", err)
	}
	return n == 1, nil
}

// GetSession returns the payload of a live session.
func (s *Store) GetSession(ctx context.Context, digest string) (string, bool, error) {
	v, err := s.c.HGet(ctx, s.sessionKey(digest), "payload").Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fail("get session", err)
	}
	return v, true, nil
}

// The scope is read inside the script, so the index key is built there from the namespace.
var revokeSession = redis.NewScript(`
local scope = redis.call('HGET', KEYS[1], 'scope')
redis.call('DEL', KEYS[1])
if scope then redis.call('SREM', ARGV[1] .. scope, ARGV[2]) end
return 1`)

// RevokeSession deletes one session. Revoking an unknown session is fine.
func (s *Store) RevokeSession(ctx context.Context, digest string) error {
	if err := revokeSession.Run(ctx, s.c, []string{s.sessionKey(digest)}, s.ns+":session-scope:", digest).Err(); err != nil {
		return fail("revoke session", err)
	}
	return nil
}

var revokeScope = redis.NewScript(`
local n = 0
for _, d in ipairs(redis.call('SMEMBERS', KEYS[1])) do
  n = n + redis.call('DEL', ARGV[1] .. d)
end
redis.call('DEL', KEYS[1])
return n`)

// RevokeScope ends every session of the scope and returns how many were live.
func (s *Store) RevokeScope(ctx context.Context, scope string) (uint64, error) {
	n, err := revokeScope.Run(ctx, s.c, []string{s.scopeIndex(scope)}, s.ns+":session:").Int64()
	if err != nil {
		return 0, fail("revoke scope", err)
	}
	return uint64(max(n, 0)), nil
}
