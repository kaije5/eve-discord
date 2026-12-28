// Package redisq is the Redis adapter of the job system: queues as Redis Streams with one consumer
// group, delayed retries in a sorted set, a dead-letter stream, ownership-checked leases and the
// epoch marker that tells a lost server from a new one. It implements jobs.Transport and
// jobs.Leaser. Everything in Redis can be rebuilt from PostgreSQL (the outbox and the execution
// log), which is how the dispatcher repairs a lost server.
//
// Build the client with redisx so that no command runs inside a database transaction.
package redisq

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	"github.com/kaije5/eve-discord/backend/internal/platform/txguard"
)

// ConsumerGroup is the one group every queue is read through.
const ConsumerGroup = "workers"

const field = "data"

// fail turns a Redis client error into one that is safe to log. A reply from the server (WRONGTYPE,
// OOM) keeps its text; a network error is reduced to a fixed phrase because it names the address.
func fail(op string, err error) error {
	switch {
	case err == nil:
		return nil
	case strings.HasPrefix(err.Error(), "NOGROUP"):
		return fmt.Errorf("redis %s: %w", op, jobs.ErrNoGroup)
	case errors.Is(err, txguard.ErrInTransaction):
		return fmt.Errorf("redis %s: %w", op, txguard.ErrInTransaction)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("redis %s: %w", op, err)
	}
	var reply redis.Error
	if errors.As(err, &reply) {
		return fmt.Errorf("redis %s: %s", op, reply.Error())
	}
	return fmt.Errorf("redis %s failed: server unreachable or timed out", op)
}

// Queues implements jobs.Transport over Redis.
type Queues struct {
	c    *redis.Client
	keys jobs.Keys
}

// NewQueues returns the transport for the namespace in keys.
func NewQueues(c *redis.Client, keys jobs.Keys) *Queues { return &Queues{c: c, keys: keys} }

var _ jobs.Transport = (*Queues)(nil)

// EnsureGroups creates every queue's stream and the consumer group. Safe to repeat.
func (q *Queues) EnsureGroups(ctx context.Context) error {
	for _, queue := range jobs.AllQueues {
		err := q.c.XGroupCreateMkStream(ctx, q.keys.Stream(queue), ConsumerGroup, "0").Err()
		if err != nil && !strings.HasPrefix(err.Error(), "BUSYGROUP") {
			return fail("create group", err)
		}
	}
	return nil
}

// Depth is the number of outstanding entries: acknowledgement deletes an entry, so the stream's
// length is the undelivered plus the pending ones.
func (q *Queues) Depth(ctx context.Context, queue jobs.Queue) (int64, error) {
	n, err := q.c.XLen(ctx, q.keys.Stream(queue)).Result()
	return n, fail("depth", err)
}

// DeadLetters is how many dead letters are kept.
func (q *Queues) DeadLetters(ctx context.Context) (int64, error) {
	n, err := q.c.XLen(ctx, q.keys.DeadLetter()).Result()
	return n, fail("dead letters", err)
}

// Delayed is how many retries wait for their due time.
func (q *Queues) Delayed(ctx context.Context) (int64, error) {
	n, err := q.c.ZCard(ctx, q.keys.Delayed()).Result()
	return n, fail("delayed", err)
}

// Publish appends the envelope. There is no trimming: it would delete jobs nobody finished.
// Capacity is enforced by the dispatcher before publishing, and acknowledged entries are deleted.
func (q *Queues) Publish(ctx context.Context, queue jobs.Queue, env job.Envelope) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("redis publish: encode envelope: %w", err)
	}
	return fail("publish", q.c.XAdd(ctx, &redis.XAddArgs{Stream: q.keys.Stream(queue), Values: map[string]any{field: string(raw)}}).Err())
}

// Read takes up to count new messages for consumer without blocking: a blocking read would stall
// every other command that shares the connection pool's slots.
func (q *Queues) Read(ctx context.Context, queue jobs.Queue, consumer string, count int) ([]jobs.Delivery, error) {
	streams, err := q.c.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: ConsumerGroup, Consumer: consumer, Streams: []string{q.keys.Stream(queue), ">"}, Count: int64(count), Block: -1,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fail("read", err)
	}
	var entries []redis.XMessage
	for _, s := range streams {
		entries = append(entries, s.Messages...)
	}
	return q.withCounts(ctx, queue, entries)
}

// Reclaim takes over entries idle for at least minIdle, from any consumer, scanning from cursor.
func (q *Queues) Reclaim(ctx context.Context, queue jobs.Queue, consumer string, minIdle time.Duration, cursor string, count int) (jobs.Reclaimed, error) {
	entries, next, err := q.c.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: q.keys.Stream(queue), Group: ConsumerGroup, Consumer: consumer, MinIdle: minIdle, Start: cursor, Count: int64(count),
	}).Result()
	if err != nil {
		return jobs.Reclaimed{}, fail("reclaim", err)
	}
	ds, err := q.withCounts(ctx, queue, entries)
	if err != nil {
		return jobs.Reclaimed{}, err
	}
	return jobs.Reclaimed{Deliveries: ds, NextCursor: next}, nil
}

// withCounts attaches Redis's delivery count to each entry with one pipelined round trip. An entry
// that is no longer pending (acknowledged or deleted meanwhile) is dropped.
func (q *Queues) withCounts(ctx context.Context, queue jobs.Queue, entries []redis.XMessage) ([]jobs.Delivery, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	pipe := q.c.Pipeline()
	cmds := make([]*redis.XPendingExtCmd, len(entries))
	for i, e := range entries {
		cmds[i] = pipe.XPendingExt(ctx, &redis.XPendingExtArgs{Stream: q.keys.Stream(queue), Group: ConsumerGroup, Start: e.ID, End: e.ID, Count: 1})
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fail("pending", err)
	}
	out := make([]jobs.Delivery, 0, len(entries))
	for i, e := range entries {
		pending, err := cmds[i].Result()
		if err != nil || len(pending) == 0 {
			continue
		}
		raw, _ := e.Values[field].(string)
		out = append(out, jobs.Delivery{EntryID: e.ID, Queue: queue, Raw: raw, DeliveryCount: pending[0].RetryCount})
	}
	return out, nil
}

// Ack acknowledges and deletes the entry, atomically.
func (q *Queues) Ack(ctx context.Context, d jobs.Delivery) error {
	stream := q.keys.Stream(d.Queue)
	_, err := q.c.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.XAck(ctx, stream, ConsumerGroup, d.EntryID)
		p.XDel(ctx, stream, d.EntryID)
		return nil
	})
	return fail("ack", err)
}

// A script, not MULTI: when the copy fails (wrong key type, memory limit) Redis stops the script
// before the acknowledgement, so the message stays pending. A MULTI would still run the XACK and
// XDEL and lose the job.
var deadLetter = redis.NewScript(`
redis.call('XADD', KEYS[1], 'MAXLEN', '~', ARGV[1], '*', 'queue', ARGV[2], 'reason', ARGV[3], 'raw', ARGV[4])
redis.call('XACK', KEYS[2], ARGV[5], ARGV[6])
return redis.call('XDEL', KEYS[2], ARGV[6])
`)

// DeadLetter copies the entry to the dead-letter stream with its reason and acknowledges it, as one
// step.
func (q *Queues) DeadLetter(ctx context.Context, d jobs.Delivery, reason string, maxLen int64) error {
	err := deadLetter.Run(ctx, q.c, []string{q.keys.DeadLetter(), q.keys.Stream(d.Queue)},
		maxLen, d.Queue.Suffix(), reason, d.Raw, ConsumerGroup, d.EntryID).Err()
	return fail("dead letter", err)
}

// Delay stores a retry until due. The member is "{queue suffix}\n{envelope json}"; compact JSON
// holds no raw newline, so the first newline separates the two parts.
func (q *Queues) Delay(ctx context.Context, queue jobs.Queue, env job.Envelope, due clock.Millis) error {
	raw, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("redis delay: encode envelope: %w", err)
	}
	return fail("delay", q.c.ZAdd(ctx, q.keys.Delayed(), redis.Z{Score: float64(due), Member: queue.Suffix() + "\n" + string(raw)}).Err())
}

// One script, so concurrent callers never publish a member twice.
var promote = redis.NewScript(`
local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[2])
for _, member in ipairs(due) do
  local split = string.find(member, '\n', 1, true)
  local queue = string.sub(member, 1, split - 1)
  local json = string.sub(member, split + 1)
  redis.call('XADD', ARGV[3] .. queue, '*', 'data', json)
  redis.call('ZREM', KEYS[1], member)
end
return #due
`)

// PromoteDue moves up to limit due retries into their streams and returns how many moved.
func (q *Queues) PromoteDue(ctx context.Context, now clock.Millis, limit int) (int, error) {
	n, err := promote.Run(ctx, q.c, []string{q.keys.Delayed()}, int64(now), limit, q.keys.StreamPrefix()).Int()
	return n, fail("promote", err)
}

// Epoch reports whether Redis has been in use since it was last empty.
func (q *Queues) Epoch(ctx context.Context) (bool, error) {
	n, err := q.c.Exists(ctx, q.keys.Epoch()).Result()
	return n > 0, fail("epoch", err)
}

// MarkEpoch creates the marker if it is absent.
func (q *Queues) MarkEpoch(ctx context.Context) error {
	return fail("epoch", q.c.SetNX(ctx, q.keys.Epoch(), "1", 0).Err())
}

// Leases implements jobs.Leaser: SET NX PX with a random token, renewed and released only by a
// script that compares the token first, so a holder whose lease expired can never touch the new
// owner's lease.
type Leases struct {
	c    *redis.Client
	keys jobs.Keys
}

// NewLeases returns the leaser for the namespace in keys.
func NewLeases(c *redis.Client, keys jobs.Keys) *Leases { return &Leases{c: c, keys: keys} }

var _ jobs.Leaser = (*Leases)(nil)

var (
	releaseLease = redis.NewScript(`if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) else return 0 end`)
	renewLease   = redis.NewScript(`if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('PEXPIRE', KEYS[1], ARGV[2]) else return 0 end`)
)

func ttlMillis(ttl time.Duration) int64 { return max(ttl.Milliseconds(), 1) }

// Acquire takes the named lease for ttl, or reports false when someone else holds it.
func (l *Leases) Acquire(ctx context.Context, name string, ttl time.Duration) (jobs.Lease, bool, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, false, fmt.Errorf("redis lease: token: %w", err)
	}
	token := hex.EncodeToString(b[:])
	ok, err := l.c.SetNX(ctx, l.keys.Lease(name), token, time.Duration(ttlMillis(ttl))*time.Millisecond).Result()
	if err != nil {
		return nil, false, fail("lease", err)
	}
	if !ok {
		return nil, false, nil
	}
	return &lease{c: l.c, key: l.keys.Lease(name), token: token}, true, nil
}

type lease struct {
	c          *redis.Client
	key, token string
}

func (l *lease) Renew(ctx context.Context, ttl time.Duration) (bool, error) {
	n, err := renewLease.Run(ctx, l.c, []string{l.key}, l.token, ttlMillis(ttl)).Int()
	return n == 1, fail("lease renew", err)
}

func (l *lease) Release(ctx context.Context) (bool, error) {
	n, err := releaseLease.Run(ctx, l.c, []string{l.key}, l.token).Int()
	return n == 1, fail("lease release", err)
}
