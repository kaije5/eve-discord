package esi

import (
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

const (
	// window is ESI's floating rate-limit window.
	window = 15 * time.Minute
	// recheck is how soon a deferred caller should look again.
	recheck = time.Minute
	// errorFloor: below this many remaining errors every request waits (ESI bans at zero).
	errorFloor = 10
)

// countLimit limits a group by request count in a time window; ESI reports no token count for these.
type countLimit struct {
	max    int
	window time.Duration
}

// countLimits: history is 100 requests per minute per IP and its responses carry no
// X-Ratelimit-Remaining.
var countLimits = map[string]countLimit{"market-history": {max: 100, window: time.Minute}}

type group struct {
	remaining    uint32
	hasRemaining bool
	observedAt   clock.Millis
	blockedUntil clock.Millis
}

// budget is the local view of ESI's token buckets and error limit, fed by response headers. It is
// shared by every caller of one client.
type budget struct {
	clk     clock.Clock
	reserve uint32

	mu         sync.Mutex
	groups     map[string]*group
	errBlocked clock.Millis
	sent       map[string][]clock.Millis
}

func newBudget(clk clock.Clock, reserve uint32) *budget {
	return &budget{clk: clk, reserve: reserve, groups: map[string]*group{}, sent: map[string][]clock.Millis{}}
}

func (b *budget) group(name string) *group {
	g, ok := b.groups[name]
	if !ok {
		g = &group{}
		b.groups[name] = g
	}
	return g
}

func (b *budget) record(name string, remaining uint32) {
	now := b.clk.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	g := b.group(name)
	g.remaining, g.hasRemaining, g.observedAt = remaining, true, now
}

// recordErrorLimit notes X-ESI-Error-Limit-Remain/-Reset: when few errors remain every group waits
// until the error window resets.
func (b *budget) recordErrorLimit(remain uint32, reset time.Duration) {
	now := b.clk.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if remain <= errorFloor {
		b.errBlocked = now.Plus(reset)
	} else {
		b.errBlocked = 0
	}
}

func (b *budget) blockGroup(name string, until clock.Millis) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.group(name).blockedUntil = until
}

func (b *budget) blockAll(until clock.Millis) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.errBlocked = until
}

// permitLocked reports when a request for name may go; zero means now. The caller holds b.mu.
func (b *budget) permitLocked(name string) clock.Millis {
	now := b.clk.Now()
	if b.errBlocked > now {
		return b.errBlocked
	}
	g, ok := b.groups[name]
	if !ok {
		return 0
	}
	if g.blockedUntil > now {
		return g.blockedUntil
	}
	if g.hasRemaining && g.remaining <= b.reserve && now < g.observedAt.Plus(window) {
		next := now.Plus(recheck)
		if end := g.observedAt.Plus(window); end < next {
			next = end
		}
		return next
	}
	return 0
}

// acquire is permit that also counts the request against a count-limited group. Call it once,
// right before sending. A refused call uses nothing up. The result is when to try again, or zero.
func (b *budget) acquire(name string) clock.Millis {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until := b.permitLocked(name); until != 0 {
		return until
	}
	lim, ok := countLimits[name]
	if !ok {
		return 0
	}
	now := b.clk.Now()
	sent := b.sent[name]
	for len(sent) > 0 && sent[0].Plus(lim.window) <= now {
		sent = sent[1:]
	}
	if len(sent) >= lim.max {
		b.sent[name] = sent
		return sent[0].Plus(lim.window)
	}
	b.sent[name] = append(sent, now)
	return 0
}
