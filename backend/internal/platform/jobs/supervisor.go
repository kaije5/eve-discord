package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
)

const (
	idlePoll     = 50 * time.Millisecond
	readBatch    = 16
	consumerName = "worker"
	// maxDeferred bounds, per queue, the deliveries held in memory because their job type is at its
	// limit. A queue whose waiting room is full is not read until it drains (a backlog stays in the
	// stream, which is bounded by the dispatcher's backpressure), so one backlog cannot hoard memory
	// and nothing is let go to wait for the reclaim interval.
	maxDeferred  = 64
	promoteBatch = 100
)

// Timer returns a channel that closes after d and a function that stops it. The supervisor waits
// through it (handler deadlines, lease heartbeats, shutdown grace), so tests fire timers by hand.
type Timer func(d time.Duration) (fired <-chan struct{}, stop func())

func realTimer(d time.Duration) (<-chan struct{}, func()) {
	c := make(chan struct{})
	t := time.AfterFunc(d, func() { close(c) })
	return c, func() { t.Stop() }
}

// Supervisor is the worker side of the job system: one polling loop that promotes due retries,
// reclaims abandoned messages and reads new ones, and starts one bounded goroutine per delivery.
//
// Delivery is at least once. A key that already succeeded is never run again, and a lease keyed by
// the idempotency key stops two workers running the same job at once. A message is acknowledged
// only after its result is stored in PostgreSQL, so a crash anywhere before that redelivers it.
// Nothing sleeps for a retry: a failed attempt is stored with its due time and goes back through
// the delayed set.
type Supervisor struct {
	exec  Executions
	tr    Transport
	lz    Leaser
	reg   *Ready
	specs job.Specs
	cfg   Config
	d     Deps
	timer Timer
	pace  Pacer

	global  chan struct{}
	perType map[string]chan struct{}
	// base is the context of everything a delivery does. It ends only when the shutdown grace
	// does, so a job that is finishing can still store its result after shutdown was requested.
	base       context.Context
	cancelBase context.CancelFunc
	wg         sync.WaitGroup

	mu sync.Mutex
	// active holds the entries this process runs or has queued, so a reclaim pass does not hand a
	// message back to the process that already has it.
	active map[string]struct{}
	// waits counts redeliveries Redis made while an entry only waited for a free slot here; they
	// come off the delivery count so queueing behind a busy job type never dead-letters a job.
	waits map[string]int64

	// Owned by the polling goroutine (Tick is not safe to call concurrently).
	deferred    []Delivery
	cursors     map[Queue]string
	lastReclaim clock.Millis
	reclaimed   bool
	// first is the queue each pass reads first. It moves on every pass, so a busy queue that uses
	// up a pass's read budget cannot keep the queues behind it unread.
	first int
}

// NewSupervisor returns a supervisor for the registered job types.
func NewSupervisor(exec Executions, tr Transport, lz Leaser, reg *Ready, cfg Config, deps Deps) *Supervisor {
	s := &Supervisor{
		exec: exec, tr: tr, lz: lz, reg: reg, specs: reg.Specs(), cfg: cfg, d: deps.withDefaults(), timer: realTimer, pace: sleepPacer,
		global: make(chan struct{}, max(cfg.GlobalConcurrency, 1)), perType: map[string]chan struct{}{},
		active: map[string]struct{}{}, waits: map[string]int64{}, cursors: map[Queue]string{},
	}
	for t, r := range reg.byType {
		s.perType[t] = make(chan struct{}, max(r.Options.Concurrency, 1))
	}
	s.base, s.cancelBase = context.WithCancel(context.Background())
	return s
}

// SetTimer replaces how the supervisor waits for deadlines, heartbeats and the shutdown grace.
func (s *Supervisor) SetTimer(t Timer) { s.timer = t }

// SetPacer replaces how Run waits between polling passes.
func (s *Supervisor) SetPacer(p Pacer) { s.pace = p }

// Wait blocks until every job started so far has finished.
func (s *Supervisor) Wait() { s.wg.Wait() }

// RecoverAbandoned closes attempts left running by a dead worker. Call it at start, when no job of
// this process runs yet. Only attempts too old to belong to a live one are closed, another
// instance's included: the longest handler timeout plus the lease lifetime.
func (s *Supervisor) RecoverAbandoned(ctx context.Context) (int64, error) {
	longest := s.cfg.DefaultTimeout
	for _, r := range s.reg.byType {
		longest = max(longest, r.Options.Timeout)
	}
	now := s.d.Clock.Now()
	return s.exec.AbandonRunningBefore(ctx, now.Plus(-(longest + s.cfg.LeaseTTL)), now)
}

// Run polls until ctx ends, then waits up to grace for running jobs. Jobs still running after that
// are cancelled; their messages stay pending and are reclaimed later. An unreachable Redis never
// ends the loop.
func (s *Supervisor) Run(ctx context.Context, grace time.Duration) error {
	switch n, err := s.RecoverAbandoned(ctx); {
	case err != nil:
		s.d.Log.Warn("could not close orphaned execution rows", "error", err)
	case n > 0:
		s.d.Log.Warn("closed execution rows left running by a dead worker", "rows", n)
	}
	inOutage := false
	for ctx.Err() == nil {
		n, err := s.Tick(ctx)
		switch {
		case err == nil:
			if inOutage {
				s.d.Log.Info("redis available again; job consumers resumed")
				inOutage = false
			}
			if n > 0 {
				continue
			}
		case errors.Is(err, ErrNoGroup):
			s.d.Log.Warn("redis lost its stream groups; recreating them")
			if gerr := s.tr.EnsureGroups(ctx); gerr != nil {
				s.d.Log.Warn("could not recreate stream groups; will keep retrying", "error", gerr)
			}
		default:
			if !inOutage {
				s.d.Log.Warn("job consumer cannot reach redis; will keep retrying", "error", err)
				inOutage = true
			}
		}
		if s.pace(ctx, idlePoll) != nil {
			break
		}
	}
	drained := make(chan struct{})
	go func() { s.wg.Wait(); close(drained) }()
	fired, stop := s.timer(grace)
	defer stop()
	select {
	case <-drained:
	case <-fired:
		s.d.Log.Warn("shutdown grace ended with jobs still running; cancelling them")
		s.cancelBase()
		<-drained
	}
	s.cancelBase()
	return nil
}

// Tick is one polling pass; it returns how many jobs it started. Call it from one goroutine.
func (s *Supervisor) Tick(ctx context.Context) (int, error) {
	now := s.d.Clock.Now()
	if _, err := s.tr.PromoteDue(ctx, now, promoteBatch); err != nil {
		return 0, err
	}
	// A sweep of the pending list that has not reached its end goes on at once: one page per
	// interval would take hours to recover a long list after a crash.
	reclaim := !s.reclaimed || s.sweeping() || now >= s.lastReclaim.Plus(max(s.cfg.ReclaimIdle/2, idlePoll))
	if reclaim {
		s.lastReclaim, s.reclaimed = now, true
	}
	spawned := 0
	// Deliveries that waited for a slot go first. They hold no permit while they wait, so other
	// job types keep running.
	waiting := s.deferred
	s.deferred = nil
	for _, d := range waiting {
		if s.trySpawn(d) {
			spawned++
		} else {
			s.deferred = append(s.deferred, d)
		}
	}
	// Read a full batch even when no slot is free: what cannot start waits in deferred (bounded),
	// and entries of other job types behind a backlog get their turn.
	budget := max(cap(s.global)-len(s.global), readBatch)
	queues := s.reg.queues
	for i := range queues {
		q := queues[(s.first+i)%len(queues)]
		if budget == 0 {
			break
		}
		// What this pass may take from the queue: the room left to wait in, because a delivery that
		// cannot start (its job type is at its limit) waits there. A full waiting room means no
		// read at all, so nothing has to be let go.
		qBudget := min(budget, maxDeferred-s.deferredIn(q))
		if qBudget <= 0 {
			continue
		}
		var ds []Delivery
		if reclaim {
			cursor := s.cursors[q]
			if cursor == "" {
				cursor = "0-0"
			}
			page, err := s.tr.Reclaim(ctx, q, consumerName, s.cfg.ReclaimIdle, cursor, min(qBudget, readBatch))
			if err != nil {
				return spawned, err
			}
			s.cursors[q] = page.NextCursor
			ds = append(ds, page.Deliveries...)
		}
		if room := min(max(qBudget-len(ds), 0), readBatch); room > 0 {
			fresh, err := s.tr.Read(ctx, q, consumerName, room)
			if err != nil {
				return spawned, err
			}
			ds = append(ds, fresh...)
		}
		for _, d := range ds {
			if !s.markActive(d) {
				// Reclaimed from ourselves: already running or waiting here. Redis still counted a
				// delivery, which must not count against the job.
				s.addWait(d)
				continue
			}
			d.DeliveryCount -= s.waitsOf(d)
			switch {
			case s.trySpawn(d):
				budget = max(budget-1, 0)
				spawned++
			case s.deferredIn(d.Queue) < maxDeferred:
				s.deferred = append(s.deferred, d)
			default:
				// Cannot happen while reading is capped by the waiting room; kept as a safety. The
				// delivery stays pending in Redis and is reclaimed after ReclaimIdle.
				s.unmarkActive(d)
				s.addWait(d)
			}
		}
	}
	if len(queues) > 0 {
		s.first = (s.first + 1) % len(queues)
	}
	return spawned, nil
}

// sweeping reports whether a reclaim sweep of some queue has more pages: its cursor has not come
// back to the start.
func (s *Supervisor) sweeping() bool {
	for _, c := range s.cursors {
		if c != "" && c != "0-0" {
			return true
		}
	}
	return false
}

// deferredIn is how many held deliveries belong to queue q.
func (s *Supervisor) deferredIn(q Queue) int {
	n := 0
	for _, d := range s.deferred {
		if d.Queue == q {
			n++
		}
	}
	return n
}

func activeKey(d Delivery) string { return d.Queue.Suffix() + ":" + d.EntryID }

func (s *Supervisor) markActive(d Delivery) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, held := s.active[activeKey(d)]; held {
		return false
	}
	s.active[activeKey(d)] = struct{}{}
	return true
}

func (s *Supervisor) unmarkActive(d Delivery) {
	s.mu.Lock()
	delete(s.active, activeKey(d))
	s.mu.Unlock()
}

func (s *Supervisor) addWait(d Delivery) {
	s.mu.Lock()
	s.waits[activeKey(d)]++
	s.mu.Unlock()
}

func (s *Supervisor) waitsOf(d Delivery) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waits[activeKey(d)]
}

func (s *Supervisor) forgetWaits(d Delivery) {
	s.mu.Lock()
	delete(s.waits, activeKey(d))
	s.mu.Unlock()
}

// trySpawn starts a goroutine for d when a slot of its job type and a global slot are both free.
// Otherwise the delivery stays where it is and the caller keeps it for the next pass.
func (s *Supervisor) trySpawn(d Delivery) bool {
	var head struct {
		JobType string `json:"job_type"`
	}
	_ = json.Unmarshal([]byte(d.Raw), &head) // an unreadable message has no type and no type slot
	typeSem := s.perType[head.JobType]
	if typeSem != nil {
		select {
		case typeSem <- struct{}{}:
		default:
			return false
		}
	}
	select {
	case s.global <- struct{}{}:
	default:
		if typeSem != nil {
			<-typeSem
		}
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() { <-s.global }()
		if err := s.process(d, typeSem); err != nil {
			s.d.Log.Warn("job processing failed; message stays pending", "error", err, "entry", d.EntryID)
		}
		s.unmarkActive(d)
		s.forgetWaits(d)
	}()
	return true
}

// categoryName is the stored name of a category, as the Rust deployment wrote it.
func categoryName(c fault.Category) string {
	var b strings.Builder
	for _, part := range strings.Split(c.String(), "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}

// safeMessage is the failure text that may be stored and logged: a classified error carries one
// chosen for the purpose; anything else may hold upstream bodies or identifiers and is replaced.
func safeMessage(err error) string {
	var f *fault.Error
	if errors.As(err, &f) && f.Message != "" {
		return f.Message
	}
	return "unclassified handler error"
}

func (s *Supervisor) deadLetter(d Delivery, env *job.Envelope, reason string, category fault.Category) error {
	// The result is stored before the message leaves the stream, as for a handler failure: if
	// PostgreSQL is down the message stays pending and is decided again.
	if env != nil {
		now := s.d.Clock.Now()
		if err := s.exec.Start(s.base, *env, now); err != nil {
			return err
		}
		if err := s.exec.Finish(s.base, env.JobID, env.Attempt, Outcome{Status: StatusDeadLettered, Category: categoryName(category), Message: reason}, now); err != nil {
			return err
		}
	}
	if err := s.tr.DeadLetter(s.base, d, reason, s.cfg.StreamMaxLen); err != nil {
		return err
	}
	s.d.Metrics.deadLettered.Add(1)
	if env == nil {
		s.d.Log.Error("message dead-lettered", "reason", reason, "entry", d.EntryID)
		return nil
	}
	s.d.Log.Error("job dead-lettered", "job_id", env.JobID, "job_type", env.JobType, "correlation_id", env.CorrelationID,
		"category", category.String(), "reason", reason)
	return nil
}

func (s *Supervisor) skipDuplicate(d Delivery, env job.Envelope) error {
	now := s.d.Clock.Now()
	if err := s.exec.Start(s.base, env, now); err != nil {
		return err
	}
	if err := s.exec.Finish(s.base, env.JobID, env.Attempt, Outcome{Status: StatusSkippedDuplicate}, now); err != nil {
		return err
	}
	s.d.Metrics.skippedDuplicate.Add(1)
	return s.tr.Ack(s.base, d)
}

func (s *Supervisor) process(d Delivery, typeSem chan struct{}) error {
	var releaseOnce sync.Once
	releaseType := func() {
		if typeSem != nil {
			releaseOnce.Do(func() { <-typeSem })
		}
	}
	defer releaseType()
	ctx := s.base

	env, _, err := job.Decode([]byte(d.Raw), s.specs)
	if err != nil {
		var loose job.Envelope
		switch {
		case errors.Is(err, job.ErrUnknownType):
			if json.Unmarshal([]byte(d.Raw), &loose) == nil {
				return s.deadLetter(d, &loose, "unknown_job_type", fault.Configuration)
			}
		case errors.Is(err, job.ErrUnsupportedSchema):
			if json.Unmarshal([]byte(d.Raw), &loose) == nil {
				return s.deadLetter(d, &loose, "unsupported_schema", fault.UpstreamProtocol)
			}
		}
		return s.deadLetter(d, nil, "invalid_envelope", fault.UpstreamProtocol)
	}
	registration, _ := s.reg.Lookup(env.JobType)

	// A key that already succeeded is a duplicate however often it was redelivered.
	if done, err := s.exec.HasSucceeded(ctx, env.IdempotencyKey); err != nil {
		return err
	} else if done {
		return s.skipDuplicate(d, env)
	}
	// An attempt whose end is already recorded is finished from the record, never run again. A
	// retry was stored before its delayed entry's acknowledgement, so only the old delivery is
	// left to acknowledge; a dead letter may still need its copy.
	switch status, err := s.exec.Status(ctx, env.JobID, env.Attempt); {
	case err != nil:
		return err
	case status == string(StatusRetry):
		return s.tr.Ack(ctx, d)
	case status == string(StatusDeadLettered):
		if err := s.tr.DeadLetter(ctx, d, "recorded_dead_letter", s.cfg.StreamMaxLen); err != nil {
			return err
		}
		s.d.Metrics.deadLettered.Add(1)
		return nil
	}
	maxAttempts := s.cfg.DefaultMaxAttempts
	if registration.Options.MaxAttempts > 0 {
		maxAttempts = registration.Options.MaxAttempts
	}
	if d.DeliveryCount > int64(maxAttempts)*2 {
		s.d.Metrics.redeliveryLimit.Add(1)
		return s.deadLetter(d, &env, "redelivery_limit", fault.PermanentInfra)
	}

	// The type permit came with the goroutine, so a waiting job never holds the lease.
	lease, held, err := s.lz.Acquire(ctx, "job:"+env.IdempotencyKey, s.cfg.LeaseTTL)
	if err != nil {
		return err
	}
	if !held {
		return nil // another worker runs this key; leave the message pending
	}
	leaked := false
	defer func() {
		// A failed release only delays the next owner until the lease expires; it must never hide
		// the job's own outcome. A handler that is still running keeps the lease.
		if leaked {
			return
		}
		if _, rerr := lease.Release(ctx); rerr != nil {
			s.d.Log.Warn("could not release job lease; it will expire", "error", rerr)
		}
	}()
	// The key may have succeeded while we waited for the permit and the lease.
	if done, err := s.exec.HasSucceeded(ctx, env.IdempotencyKey); err != nil {
		return err
	} else if done {
		return s.skipDuplicate(d, env)
	}

	if err := s.exec.Start(ctx, env, s.d.Clock.Now()); err != nil {
		return err
	}
	s.d.Metrics.jobStarted()
	began := time.Now()
	result, notStopped := s.runHandler(registration, env, lease)
	leaked = notStopped
	s.d.Metrics.jobFinished(time.Since(began))
	releaseType()
	return s.finish(d, env, maxAttempts, result, time.Since(began))
}

// runHandler runs the handler under its deadline and renews the lease while it runs. When the
// deadline or a lost lease ends the wait, the handler is cancelled and awaited first (up to
// StopGrace), so the retry that follows cannot overlap it. notStopped reports a handler that
// ignored its cancellation.
func (s *Supervisor) runHandler(r Registration, env job.Envelope, lease Lease) (result error, notStopped bool) {
	hctx, cancel := context.WithCancel(s.base)
	defer cancel()
	jc := JobContext{JobID: env.JobID, CorrelationID: env.CorrelationID, Attempt: env.Attempt, IdempotencyKey: env.IdempotencyKey, Clock: s.d.Clock}
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				// The value is not logged: it may carry identifiers or secrets.
				s.d.Metrics.panics.Add(1)
				s.d.Log.Error("job handler panicked", "job_type", env.JobType, "job_id", env.JobID, "correlation_id", env.CorrelationID)
				done <- fault.New(fault.PermanentInfra, "handler panicked")
			}
		}()
		done <- r.Handler(hctx, jc, env)
	}()

	lost := make(chan struct{})
	stopRenew := make(chan struct{})
	var renewing sync.WaitGroup
	renewing.Add(1)
	go func() {
		defer renewing.Done()
		every := max(s.cfg.LeaseTTL/3, 10*time.Millisecond)
		for {
			fired, stop := s.timer(every)
			select {
			case <-stopRenew:
				stop()
				return
			case <-fired:
			}
			stop()
			ok, err := lease.Renew(s.base, s.cfg.LeaseTTL)
			if err != nil {
				s.d.Log.Warn("could not renew job lease", "error", err)
				continue
			}
			if !ok {
				close(lost)
				return
			}
		}
	}()

	timeout := s.cfg.DefaultTimeout
	if r.Options.Timeout > 0 {
		timeout = r.Options.Timeout
	}
	deadline, stopDeadline := s.timer(timeout)
	interrupted := false
	select {
	case result = <-done:
		if result != nil && fault.IsCancellation(result) && hctx.Err() != nil {
			result = fault.New(fault.TransientInfra, "handler was cancelled")
		}
	case <-deadline:
		interrupted = true
		s.d.Metrics.timeouts.Add(1)
		result = fault.New(fault.TransientInfra, "handler timed out")
	case <-s.base.Done():
		// The shutdown grace ended and the whole supervisor is cancelled: stop waiting for the
		// handler's own deadline and take the bounded stop path below. A handler that finished
		// in the same instant keeps its result.
		select {
		case result = <-done:
			if result != nil && fault.IsCancellation(result) {
				result = fault.New(fault.TransientInfra, "handler was cancelled")
			}
		default:
			interrupted = true
			result = fault.New(fault.TransientInfra, "stopped by shutdown")
		}
	case <-lost:
		interrupted = true
		s.d.Metrics.leaseLost.Add(1)
		s.d.Log.Warn("job lease lost while the handler was running; stopping it", "job_id", env.JobID)
		result = fault.New(fault.TransientInfra, "job lease lost")
	}
	stopDeadline()
	close(stopRenew)
	renewing.Wait()
	if interrupted {
		cancel()
		grace, stopGrace := s.timer(s.cfg.StopGrace)
		select {
		case <-done:
		case <-grace:
			notStopped = true
			s.d.Metrics.leaked.Add(1)
			s.d.Log.Error("handler did not stop after cancellation; its lease is kept until it expires", "job_id", env.JobID, "job_type", env.JobType)
		}
		stopGrace()
	}
	return result, notStopped
}

func (s *Supervisor) finish(d Delivery, env job.Envelope, maxAttempts uint32, result error, elapsed time.Duration) error {
	ctx := s.base
	now := s.d.Clock.Now()
	logAttempt := func(res, category string) {
		s.d.Log.Info("job attempt finished", "job_id", env.JobID, "correlation_id", env.CorrelationID, "job_type", env.JobType,
			"queue", string(d.Queue), "attempt", env.Attempt, "duration_ms", elapsed.Milliseconds(), "result", res, "category", category)
	}
	if result == nil {
		switch err := s.exec.Finish(ctx, env.JobID, env.Attempt, Outcome{Status: StatusSucceeded}, now); {
		case err == nil:
			s.d.Metrics.succeeded.Add(1)
			logAttempt("ok", "")
		case errors.Is(err, ErrConflict):
			s.d.Metrics.skippedDuplicate.Add(1) // another attempt recorded the success first
		default:
			return err
		}
		return s.tr.Ack(ctx, d)
	}
	class := fault.RetryOf(result)
	category := categoryName(fault.CategoryOf(result))
	message := safeMessage(result)
	policy := RetryPolicy{Base: s.cfg.RetryBase, Max: s.cfg.RetryMax, MaxAttempts: maxAttempts}
	attemptsMade := env.Attempt + 1
	decision := policy.Decide(attemptsMade, class, s.d.Jitter)
	if !decision.DeadLetter {
		next := env
		next.Attempt = attemptsMade
		due := now.Plus(decision.After)
		if err := s.tr.Delay(ctx, d.Queue, next, due); err != nil {
			return err
		}
		if err := s.exec.Finish(ctx, env.JobID, env.Attempt, Outcome{Status: StatusRetry, Category: category, Message: message, RetryAt: due}, now); err != nil {
			return err
		}
		s.d.Metrics.retried.Add(1)
		logAttempt("retry", category)
		return s.tr.Ack(ctx, d)
	}
	reason := "attempts_exhausted"
	if class.Class == fault.ClassPermanent {
		reason = "permanent_failure"
	}
	if err := s.exec.Finish(ctx, env.JobID, env.Attempt, Outcome{Status: StatusDeadLettered, Category: category, Message: message}, now); err != nil {
		return err
	}
	if err := s.tr.DeadLetter(ctx, d, reason, s.cfg.StreamMaxLen); err != nil {
		return err
	}
	s.d.Metrics.deadLettered.Add(1)
	logAttempt(reason, category)
	s.d.Log.Error("job dead-lettered", "job_id", env.JobID, "job_type", env.JobType, "correlation_id", env.CorrelationID, "category", category, "reason", reason)
	return nil
}
