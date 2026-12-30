package monitoring

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	k "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// oldestDue is when the oldest unfinished platform work fell due: the earliest of the pending
// outbox rows and the enabled schedules whose time is not after the cutoff. Future schedules and
// delayed retries (an outbox row with available_at in the future) are not due. Failed outbox rows
// were set aside by a person or the poison-row rule and are not work in flight. A row a
// dispatcher has claimed carries a lease in available_at, so it counts as due again only if the
// claimant dies.
var oldestDue = pg.Static("monitoring.platform.oldest_due",
	`SELECT MIN(due) FROM (
SELECT MIN(available_at) AS due FROM outbox WHERE status = 'pending' AND available_at <= $1
UNION ALL
SELECT MIN(next_run_at) FROM scheduled_jobs WHERE enabled = 1 AND next_run_at <= $1
) AS d`)

// DueDB reads the due work; *pg.Pool satisfies it.
type DueDB interface {
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
}

// PlatformConfig is what the platform monitor is built from.
type PlatformConfig struct {
	// Database and Redis answer whether the dependency responds (nil error); both are required
	// dependencies.
	Database, Redis func(ctx context.Context) error
	// Due reads the oldest due work.
	Due DueDB
	// Gateway reports the Discord gateway state, an optional dependency: nil is not connected
	// state known yet (unknown, not down). A nil Gateway means the build has no gateway at all and
	// no gateway dependency is listed, so it cannot make the platform read permanently unknown.
	Gateway func() *bool
	// ESILastSuccess is when ESI last answered successfully; nil means none yet.
	ESILastSuccess func() *clock.Millis
	// Timeout bounds every probe; RedisTimeout gives the Redis probe its own deadline and defaults
	// to Timeout.
	Timeout, RedisTimeout time.Duration
}

// PlatformMonitor collects platform dependency and backlog evidence. It is the only evidence
// that the composition root alone can see.
type PlatformMonitor struct{ c PlatformConfig }

// NewPlatformMonitor returns the platform provider.
func NewPlatformMonitor(c PlatformConfig) *PlatformMonitor {
	if c.Timeout <= 0 {
		c.Timeout = ProviderTimeout
	}
	if c.RedisTimeout <= 0 {
		c.RedisTimeout = c.Timeout
	}
	return &PlatformMonitor{c: c}
}

// bounded is Some(up) when the probe answered in time and nil when it timed out.
func bounded(ctx context.Context, timeout time.Duration, probe func(ctx context.Context) error) *bool {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := probe(pctx)
	if err != nil && errors.Is(pctx.Err(), context.DeadlineExceeded) {
		return nil
	}
	up := err == nil
	return &up
}

// Collect probes the dependencies and reads the oldest due work at cutoff. Unreadable due work
// (a query error or a timeout) is a platform read failure; the sampler records it as missing
// evidence rather than as nothing due.
func (m *PlatformMonitor) Collect(ctx context.Context, cutoff clock.Millis) (k.PlatformEvidence, error) {
	var database, redis *bool
	var oldest *int64
	var dueErr error
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); database = bounded(ctx, m.c.Timeout, m.c.Database) }()
	go func() { defer wg.Done(); redis = bounded(ctx, m.c.RedisTimeout, m.c.Redis) }()
	go func() {
		defer wg.Done()
		dctx, cancel := context.WithTimeout(ctx, m.c.Timeout)
		defer cancel()
		dueErr = m.c.Due.QueryRow(dctx, oldestDue, int64(cutoff)).Scan(&oldest)
	}()
	wg.Wait()
	if dueErr != nil {
		return k.PlatformEvidence{}, fault.Wrap(fault.TransientInfra, "due-work read failed", dueErr)
	}
	e := k.PlatformEvidence{ObservedAt: cutoff, Dependencies: []k.DependencyCheck{
		{Dependency: k.Database, Available: database, Required: true},
		{Dependency: k.Redis, Available: redis, Required: true},
	}}
	if m.c.Gateway != nil {
		// Gateway connectivity, not DM acceptance: a rejected recipient is not an outage.
		e.Dependencies = append(e.Dependencies, k.DependencyCheck{Dependency: k.Gateway, Available: m.c.Gateway()})
	}
	if oldest != nil {
		since := clock.Millis(*oldest)
		e.OldestDueSince = &since
	}
	if m.c.ESILastSuccess != nil {
		e.LastESISuccess = m.c.ESILastSuccess()
	}
	return e, nil
}
