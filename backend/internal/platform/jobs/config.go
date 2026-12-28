package jobs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// Config sizes and paces the job system. The composition root maps its configuration onto it
// (WORKERS__* and REDIS__* keys, docs/operations/configuration.md).
type Config struct {
	// StreamMaxLen approximately bounds the dead-letter stream. Job streams are never trimmed.
	StreamMaxLen int64
	// LeaseTTL is a job lease's lifetime without renewal; it is renewed every LeaseTTL/3.
	LeaseTTL time.Duration
	// ReclaimIdle is how long a pending message may sit with a silent consumer before another
	// takes it over. It must exceed the longest handler timeout.
	ReclaimIdle time.Duration
	// GlobalConcurrency bounds the jobs running at once.
	GlobalConcurrency int
	// DefaultTimeout and DefaultMaxAttempts apply to job types that set none.
	DefaultTimeout     time.Duration
	DefaultMaxAttempts uint32
	RetryBase          time.Duration
	RetryMax           time.Duration
	OutboxBatch        int
	OutboxPollInterval time.Duration
	SchedulerInterval  time.Duration
	// BackpressureLimit is the stream depth at which the dispatcher and scheduler stop adding work.
	BackpressureLimit int64
	// StopGrace is how long the supervisor waits for a handler to return after cancelling it
	// (timeout, lost lease or shutdown) before it gives up waiting. A handler that ignores its
	// context keeps its lease until it expires, so the job cannot run twice at once.
	StopGrace time.Duration
}

// DefaultConfig returns the production defaults (the Rust defaults).
func DefaultConfig() Config {
	return Config{
		StreamMaxLen: 10_000, LeaseTTL: 60 * time.Second, ReclaimIdle: 120 * time.Second, GlobalConcurrency: 16,
		DefaultTimeout: 60 * time.Second, DefaultMaxAttempts: 5, RetryBase: 5 * time.Second, RetryMax: 600 * time.Second,
		OutboxBatch: 100, OutboxPollInterval: 500 * time.Millisecond, SchedulerInterval: 5 * time.Second,
		BackpressureLimit: 5_000, StopGrace: 10 * time.Second,
	}
}

// Validate rejects settings that would make the engine misbehave rather than fail.
func (c Config) Validate() error {
	var problems []error
	add := func(ok bool, msg string) {
		if !ok {
			problems = append(problems, errors.New(msg))
		}
	}
	add(c.GlobalConcurrency >= 1, "global concurrency must be at least 1")
	add(c.LeaseTTL > 0, "lease TTL must be positive")
	add(c.DefaultTimeout > 0, "default timeout must be positive")
	add(c.DefaultMaxAttempts >= 1, "default max attempts must be at least 1")
	add(c.RetryBase > 0 && c.RetryBase <= c.RetryMax, "retry base must be positive and not exceed retry max")
	add(c.OutboxBatch >= 1, "outbox batch must be at least 1")
	add(c.BackpressureLimit >= 1, "backpressure limit must be at least 1")
	add(c.StreamMaxLen >= 1, "stream max length must be at least 1")
	add(c.ReclaimIdle >= 0, "reclaim idle must not be negative")
	return errors.Join(problems...)
}

// IDs makes the identifiers of jobs the engine creates (the scheduler's).
type IDs interface{ New() string }

// RandomIDs makes random version 4 UUIDs in the lowercase form the envelope requires.
type RandomIDs struct{}

func (RandomIDs) New() string {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		panic(fmt.Sprintf("jobs: no randomness available: %v", err)) // the OS source failed: nothing safe can go on
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Deps are the engine's sources of time, randomness and observation. Zero values get defaults.
type Deps struct {
	Clock   clock.Clock
	Jitter  Jitter
	IDs     IDs
	Metrics *Metrics
	Log     *slog.Logger
}

func (d Deps) withDefaults() Deps {
	if d.Clock == nil {
		d.Clock = clock.System{}
	}
	if d.Jitter == nil {
		d.Jitter = RandomJitter{}
	}
	if d.IDs == nil {
		d.IDs = RandomIDs{}
	}
	if d.Metrics == nil {
		d.Metrics = NewMetrics()
	}
	if d.Log == nil {
		d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return d
}

// Pacer waits for d or until ctx ends, in which case it returns ctx's error. Loops wait through
// it, so tests replace real waiting with a clock step.
type Pacer func(ctx context.Context, d time.Duration) error

func sleepPacer(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
