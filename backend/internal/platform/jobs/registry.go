package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
)

// JobContext is what a handler learns about the attempt it runs. The identifiers are the ones the
// envelope carries, so a log line or a downstream call can name the job without re-reading it.
type JobContext struct {
	JobID          string
	CorrelationID  string
	Attempt        uint32
	IdempotencyKey string
	Clock          clock.Clock
}

// Handler runs one attempt of one job type. It must honour ctx: the deadline and shutdown cancel
// it, and the engine waits for it to return before it records anything. A returned error is
// classified by internal/kernel/fault (an unclassified error is a permanent failure). A panic is
// contained and counts as a permanent failure.
type Handler func(ctx context.Context, jc JobContext, env job.Envelope) error

// Options override the engine defaults for one job type; zero means the default.
type Options struct {
	Timeout     time.Duration
	MaxAttempts uint32
	// Concurrency bounds how many jobs of this type run at once (default 1).
	Concurrency int
}

// Registration declares one job type: its queue, the schema versions it reads (Min..Current) and
// its handler. Current is the version this build writes.
type Registration struct {
	Type    string
	Queue   Queue
	Min     uint16
	Current uint16
	Handler Handler
	Options Options
}

// Registry collects registrations. Problems are recorded and reported by Ready, never panicked on.
type Registry struct {
	items []Registration
	err   error
}

// Register adds a job type.
func (r *Registry) Register(reg Registration) {
	var problem error
	switch {
	case reg.Type == "":
		problem = errors.New("a registration has no job type")
	case reg.Handler == nil:
		problem = fmt.Errorf("job type %q has no handler", reg.Type)
	case reg.Queue.Suffix() == "":
		problem = fmt.Errorf("job type %q names an unknown queue %q", reg.Type, reg.Queue)
	case reg.Min < 1 || reg.Min > reg.Current:
		problem = fmt.Errorf("job type %q: schema versions %d..%d are not a valid range", reg.Type, reg.Min, reg.Current)
	case reg.Options.Concurrency < 0 || reg.Options.Timeout < 0:
		problem = fmt.Errorf("job type %q: options must not be negative", reg.Type)
	}
	for _, have := range r.items {
		if problem == nil && have.Type == reg.Type {
			problem = fmt.Errorf("job type %q is registered twice", reg.Type)
		}
	}
	if problem != nil {
		if r.err == nil {
			r.err = problem
		}
		return
	}
	r.items = append(r.items, reg)
}

// Ready is a validated set of registrations.
type Ready struct {
	byType map[string]Registration
	queues []Queue
}

// Ready validates the registry.
func (r *Registry) Ready() (*Ready, error) {
	if r.err != nil {
		return nil, r.err
	}
	out := &Ready{byType: make(map[string]Registration, len(r.items))}
	used := map[Queue]bool{}
	for _, reg := range r.items {
		out.byType[reg.Type] = reg
		used[reg.Queue] = true
	}
	for _, q := range AllQueues {
		if used[q] {
			out.queues = append(out.queues, q)
		}
	}
	return out, nil
}

// Queues lists the queues that have at least one job type, in queue order.
func (r *Ready) Queues() []Queue { return append([]Queue(nil), r.queues...) }

// Lookup finds a registration by job type.
func (r *Ready) Lookup(jobType string) (Registration, bool) {
	reg, ok := r.byType[jobType]
	return reg, ok
}

// Specs is the registry as the envelope decoder wants it.
func (r *Ready) Specs() job.Specs {
	out := make(job.Specs, len(r.byType))
	for t, reg := range r.byType {
		out[t] = job.Spec{Type: t, Min: reg.Min, Current: reg.Current, Queue: string(reg.Queue)}
	}
	return out
}
