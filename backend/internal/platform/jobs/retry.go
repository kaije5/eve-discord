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

// RetryPolicy is exponential back-off with equal jitter, capped, honouring rate-limit hints.
type RetryPolicy struct {
	Base        time.Duration
	Max         time.Duration
	MaxAttempts uint32
}

// Decide says what happens after a failed attempt. attemptsMade counts the attempts already run
// (at least 1). A permanent failure and an exhausted budget dead-letter. Otherwise the delay is
// Base*2^(attemptsMade-1), capped at Max, scaled to between half and all of it by the jitter,
// raised to a rate-limit hint when the failure carries one, and kept within [1 ms, Max].
func (p RetryPolicy) Decide(attemptsMade uint32, r fault.Retry, j Jitter) RetryDecision {
	if r.Class == fault.ClassPermanent || attemptsMade >= p.MaxAttempts {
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
