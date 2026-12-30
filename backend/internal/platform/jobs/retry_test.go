package jobs_test

import (
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

func policy() jobs.RetryPolicy {
	return jobs.RetryPolicy{Base: time.Second, Max: time.Minute, MaxAttempts: 5}
}

func transient() fault.Retry { return fault.Retry{Class: fault.ClassTransient} }

func TestAPermanentFailureIsDeadLetteredAtOnce(t *testing.T) {
	d := policy().Decide(1, fault.Retry{Class: fault.ClassPermanent}, jobs.FixedJitter(0))
	if !d.DeadLetter {
		t.Fatalf("%+v", d)
	}
}

func TestTheLastAllowedAttemptIsDeadLetteredNotRetried(t *testing.T) {
	if d := policy().Decide(4, transient(), jobs.FixedJitter(1)); d.DeadLetter {
		t.Fatalf("attempt 4 of 5 must still retry: %+v", d)
	}
	if d := policy().Decide(5, transient(), jobs.FixedJitter(1)); !d.DeadLetter {
		t.Fatalf("attempt 5 of 5 must dead-letter: %+v", d)
	}
}

// Equal jitter: the delay lies between half and all of the exponential step.
func TestBackoffDoublesPerAttemptWithEqualJitterAndIsCapped(t *testing.T) {
	cases := []struct {
		attempts uint32
		jitter   float64
		want     time.Duration
	}{
		{1, 0, 500 * time.Millisecond}, {1, 1, time.Second},
		{2, 0, time.Second}, {2, 1, 2 * time.Second},
		{3, 1, 4 * time.Second},
		{10, 1, time.Minute}, {10, 0, 30 * time.Second}, // capped at Max before the jitter scale
	}
	p := jobs.RetryPolicy{Base: time.Second, Max: time.Minute, MaxAttempts: 100}
	for _, c := range cases {
		d := p.Decide(c.attempts, transient(), jobs.FixedJitter(c.jitter))
		if d.DeadLetter || d.After != c.want {
			t.Errorf("attempt %d jitter %v: %+v, want %v", c.attempts, c.jitter, d, c.want)
		}
	}
}

func TestAJitterOutsideZeroToOneIsClamped(t *testing.T) {
	p := jobs.RetryPolicy{Base: time.Second, Max: time.Minute, MaxAttempts: 9}
	if d := p.Decide(1, transient(), jobs.FixedJitter(7)); d.After != time.Second {
		t.Fatalf("%+v", d)
	}
	if d := p.Decide(1, transient(), jobs.FixedJitter(-3)); d.After != 500*time.Millisecond {
		t.Fatalf("%+v", d)
	}
}

func TestARateLimitHintRaisesTheDelayButNeverPastTheCap(t *testing.T) {
	p := jobs.RetryPolicy{Base: time.Second, Max: time.Minute, MaxAttempts: 9}
	rl := func(after time.Duration) fault.Retry { return fault.Retry{Class: fault.ClassRateLimit, After: after} }
	if d := p.Decide(1, rl(20*time.Second), jobs.FixedJitter(0)); d.After != 20*time.Second {
		t.Fatalf("a hint above the backoff is honoured: %+v", d)
	}
	if d := p.Decide(1, rl(time.Millisecond), jobs.FixedJitter(1)); d.After != time.Second {
		t.Fatalf("a hint below the backoff changes nothing: %+v", d)
	}
	if d := p.Decide(1, rl(time.Hour), jobs.FixedJitter(0)); d.After != time.Minute {
		t.Fatalf("a hint beyond the cap is cut to the cap: %+v", d)
	}
}

func TestTheDelayIsNeverBelowOneMillisecondAndAHugeAttemptCountDoesNotOverflow(t *testing.T) {
	p := jobs.RetryPolicy{Base: time.Microsecond, Max: time.Minute, MaxAttempts: 1 << 31}
	if d := p.Decide(1, transient(), jobs.FixedJitter(0)); d.After != time.Millisecond {
		t.Fatalf("%+v", d)
	}
	p.Base = time.Second
	if d := p.Decide(1<<30, transient(), jobs.FixedJitter(1)); d.After != time.Minute {
		t.Fatalf("%+v", d)
	}
}

func TestRandomJitterStaysInTheUnitInterval(t *testing.T) {
	var j jobs.RandomJitter
	for i := 0; i < 1000; i++ {
		if f := j.Fraction(); f < 0 || f >= 1 {
			t.Fatalf("fraction %v", f)
		}
	}
}

// A budget that is used up for a whole minute (ESI's 100 history requests per minute against 1,000
// markets that all start together) made the later jobs wait through several windows, and each wait
// used up an attempt; with the ordinary limit of five the last ones were dead-lettered and never
// collected (G06.4). Waiting for a limit is not failing, so it has a limit of its own.
func TestWaitingForARateLimitDoesNotUseUpTheOrdinaryAttemptBudget(t *testing.T) {
	p := jobs.RetryPolicy{Base: time.Second, Max: time.Minute, MaxAttempts: 5}
	rl := fault.Retry{Class: fault.ClassRateLimit, After: 30 * time.Second}
	for _, made := range []uint32{5, 6, 20, jobs.RateLimitMaxAttempts - 1} {
		if d := p.Decide(made, rl, jobs.FixedJitter(0)); d.DeadLetter {
			t.Fatalf("attempt %d of a rate-limited job was dead-lettered: %+v", made, d)
		}
	}
	if d := p.Decide(jobs.RateLimitMaxAttempts, rl, jobs.FixedJitter(0)); !d.DeadLetter {
		t.Fatalf("a job that has waited for a limit %d times must stop: %+v", jobs.RateLimitMaxAttempts, d)
	}
	if d := p.Decide(5, transient(), jobs.FixedJitter(0)); !d.DeadLetter {
		t.Fatalf("an ordinary failure still stops at the attempt limit: %+v", d)
	}
	generous := jobs.RetryPolicy{Base: time.Second, Max: time.Minute, MaxAttempts: jobs.RateLimitMaxAttempts + 10}
	if d := generous.Decide(jobs.RateLimitMaxAttempts+5, rl, jobs.FixedJitter(0)); d.DeadLetter {
		t.Fatalf("a larger configured limit is never cut down: %+v", d)
	}
}
