package jobs

import (
	"math"
	"math/rand/v2"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
)

// Jitter is a source of fractions in [0, 1). Injecting it keeps retry delays exact in tests.
type Jitter interface{ Fraction() float64 }

// RandomJitter draws from the process-wide random source.
type RandomJitter struct{}

func (RandomJitter) Fraction() float64 { return rand.Float64() }

// FixedJitter always returns the same fraction.
type FixedJitter float64

func (f FixedJitter) Fraction() float64 { return float64(f) }

// RetryDecision is either "try again after a delay" or "give up and dead-letter".
type RetryDecision struct {
	DeadLetter bool
	After      time.Duration
}

// RateLimitMaxAttempts is how many times a job may be put off by a rate limit, its own or
// upstream's, before it is dead-lettered. Waiting for a limit is not failing, so it is not held to
// the ordinary attempt limit (a first collection of a thousand markets waits through ten windows of
// a limit of a hundred a minute); it still stops, so a source that never answers does not keep a
// job for ever.
const RateLimitMaxAttempts = 50

// RetryPolicy is exponential back-off with equal jitter, capped, honouring rate-limit hints.
type RetryPolicy struct {
	Base        time.Duration
	Max         time.Duration
	MaxAttempts uint32
}

// Decide says what happens after a failed attempt. attemptsMade counts the attempts already run
// (at least 1). A permanent failure and an exhausted budget dead-letter (a rate limit has its own, larger budget). Otherwise the delay is
// Base*2^(attemptsMade-1), capped at Max, scaled to between half and all of it by the jitter,
// raised to a rate-limit hint when the failure carries one, and kept within [1 ms, Max].
func (p RetryPolicy) Decide(attemptsMade uint32, r fault.Retry, j Jitter) RetryDecision {
	limit := p.MaxAttempts
	if r.Class == fault.ClassRateLimit {
		limit = max(limit, RateLimitMaxAttempts)
	}
	if r.Class == fault.ClassPermanent || attemptsMade >= limit {
		return RetryDecision{DeadLetter: true}
	}
	maxMs := float64(p.Max.Milliseconds())
	exp := float64(min(attemptsMade-1, 60))
	raw := math.Min(float64(p.Base.Milliseconds())*math.Pow(2, exp), maxMs)
	frac := math.Min(math.Max(j.Fraction(), 0), 1)
	delay := math.Round(raw * (0.5 + 0.5*frac))
	if r.Class == fault.ClassRateLimit && r.After > 0 {
		delay = math.Max(delay, float64(r.After.Milliseconds()))
	}
	delay = math.Min(math.Max(delay, 1), math.Max(maxMs, 1))
	return RetryDecision{After: time.Duration(delay) * time.Millisecond}
}
