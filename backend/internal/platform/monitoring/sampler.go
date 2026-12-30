package monitoring

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	k "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
)

const (
	// JobType is the job type of the periodic sample.
	JobType = "SampleMonitoring"
	// ScheduleKey names the schedule that fires it.
	ScheduleKey = "monitoring-sample"
	// Interval is one sample per UTC minute.
	Interval = time.Minute
	// jobTimeout bounds one run, far below the interval so a hung read cannot pile up work.
	jobTimeout = 30 * time.Second
	// ProviderTimeout bounds every provider read. A provider that does not answer is reported as
	// missing evidence, never as healthy.
	ProviderTimeout = 2 * time.Second
)

// SamplerConfig is what a Sampler is built from.
type SamplerConfig struct {
	// Stages are the evidence providers of the pipeline stages. A stage without a provider (a
	// module that is switched off or not wired) is missing evidence, never healthy.
	Stages []k.StageProvider
	// Platform supplies the platform evidence; nil is missing platform evidence.
	Platform k.PlatformProvider
	Store    *Store
	Limits   k.Thresholds
	Clock    clock.Clock
	// Timeout bounds each provider read; zero means ProviderTimeout.
	Timeout time.Duration
	Log     *slog.Logger
}

// Sampler reads, assesses and stores one sample. It sends no message and makes no upstream
// request: the providers only read PostgreSQL and in-process state.
type Sampler struct{ c SamplerConfig }

// NewSampler returns the sampler.
func NewSampler(c SamplerConfig) *Sampler {
	if c.Timeout <= 0 {
		c.Timeout = ProviderTimeout
	}
	if c.Log == nil {
		c.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Sampler{c: c}
}

// Sample samples at the clock's now and records it under slot. A slot that was already recorded,
// or is older than the last one, has no effect. Provider failures are not errors: they become
// unknown in the assessment. Only a storage failure fails the sample.
func (s *Sampler) Sample(ctx context.Context, slot clock.Millis) (Recorded, error) {
	cutoff := s.c.Clock.Now()
	ev := s.collect(ctx, cutoff)
	// A backlog keeps its age across samples: a newer snapshot must not make it look young.
	prev, err := s.c.Store.Current(ctx)
	if err != nil {
		return Recorded{}, err
	}
	if prev != nil {
		k.CarryDueSince(&ev, prev.Assessment, cutoff)
	}
	rec, err := s.c.Store.Record(ctx, slot, k.Assess(cutoff, ev, s.c.Limits))
	if err != nil {
		return Recorded{}, err
	}
	LogTransitions(s.c.Log, rec.Transitions)
	return rec, nil
}

// collect reads every provider at the shared cutoff. A failed or slow provider leaves its slot
// empty; the assessment then reports unknown for it.
func (s *Sampler) collect(ctx context.Context, cutoff clock.Millis) k.Evidence {
	var ev k.Evidence
	var wg sync.WaitGroup
	stages := make([]*k.StageEvidence, len(s.c.Stages))
	for i, p := range s.c.Stages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, s.c.Timeout)
			defer cancel()
			e, err := p.Collect(pctx, cutoff)
			if !s.settle(string(p.Stage()), pctx, err) {
				return
			}
			stages[i] = &e
		}()
	}
	if s.c.Platform != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, s.c.Timeout)
			defer cancel()
			e, err := s.c.Platform.Collect(pctx, cutoff)
			if s.settle(k.PlatformComponent, pctx, err) {
				ev.Platform = &e
			}
		}()
	}
	wg.Wait()
	for i, p := range s.c.Stages {
		switch p.Stage() {
		case k.Collection:
			ev.Collection = stages[i]
		case k.Evaluation:
			ev.Evaluation = stages[i]
		case k.Delivery:
			ev.Delivery = stages[i]
		}
	}
	return ev
}

// settle logs a failed read by stage name and error class only (no error text from adapters,
// which may carry an address or a credential) and reports whether the read succeeded.
func (s *Sampler) settle(name string, ctx context.Context, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		s.c.Log.Warn("monitoring evidence timed out", "stage", name)
	default:
		s.c.Log.Warn("monitoring evidence unavailable", "stage", name, "category", fault.CategoryOf(err).String())
	}
	return false
}

// LogTransitions logs incident transitions. Fixed fields only: component and reason codes,
// severity, count.
func LogTransitions(log *slog.Logger, ts []Transition) {
	for _, t := range ts {
		log.Info("monitoring incident", "transition", string(t.Kind), "component", t.Component, "reason", string(t.Reason),
			"severity", string(t.Severity), "affected", t.Affected)
	}
}

// SlotOf is the schedule slot a delivery belongs to: the instant the scheduler put into the
// idempotency key (<schedule key>@<ms>).
func SlotOf(idempotencyKey string) (clock.Millis, bool) {
	key, slot, ok := strings.Cut(idempotencyKey, "@")
	if !ok || key != ScheduleKey {
		return 0, false
	}
	n, err := strconv.ParseInt(slot, 10, 64)
	if err != nil {
		return 0, false
	}
	return clock.Millis(n), true
}

// strictEmpty accepts exactly one JSON object with no members (the payload schema of the job).
func strictEmpty(raw []byte) bool {
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
		return false // null is not an object
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p struct{}
	if err := dec.Decode(&p); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

// Registration is the SampleMonitoring handler: one at a time, one attempt (the next slot is a
// fresh sample), bounded by a timeout.
func Registration(s *Sampler) jobs.Registration {
	return jobs.Registration{
		Type: JobType, Queue: jobs.Maintenance, Min: 1, Current: 1,
		Options: jobs.Options{Timeout: jobTimeout, MaxAttempts: 1, Concurrency: 1},
		Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
			if !strictEmpty(env.Payload) {
				return fault.New(fault.Validation, "malformed "+JobType+" payload")
			}
			slot, ok := SlotOf(jc.IdempotencyKey)
			if !ok {
				return fault.New(fault.Validation, "monitoring slot key is malformed")
			}
			if _, err := s.Sample(ctx, slot); err != nil {
				s.c.Log.Warn("monitoring record failed", "correlation_id", jc.CorrelationID)
				return fault.Wrap(fault.TransientInfra, "monitoring record failed", err)
			}
			return nil
		},
	}
}

// EnsureSchedule makes sure the periodic sample is scheduled. Safe to run at every start; like
// the reference it restarts the cadence from now, and an operator's switch-off is kept.
func EnsureSchedule(ctx context.Context, db jobstore.SchedDB, now clock.Millis) error {
	return jobstore.NewSchedules(db).Upsert(ctx, jobstore.ScheduleSpec{Key: ScheduleKey, Queue: jobs.Maintenance, JobType: JobType, SchemaVersion: 1,
		Payload: json.RawMessage(`{}`), Interval: Interval, FirstRunAt: now}, now)
}

// SampleAge is how long ago the newest sample was taken, by the live clock. It keeps growing when
// the scheduler or the job stops, which is how a stopped sampler shows up. Nil before the first.
func SampleAge(ctx context.Context, s *Store, clk clock.Clock) (*time.Duration, error) {
	cur, err := s.Current(ctx)
	if err != nil || cur == nil {
		return nil, err
	}
	age := ageOf(cur.SampledAt, clk.Now())
	return &age, nil
}

func ageOf(sampledAt, now clock.Millis) time.Duration {
	if now <= sampledAt {
		return 0
	}
	return time.Duration(int64(now)-int64(sampledAt)) * time.Millisecond
}

// RenderMetrics renders the monitoring families. Labels are fixed identifiers (component, status,
// severity); no id, count of users or error text can appear. A sample older than two minutes
// reports unknown for every component, whatever it said when it was taken. open is nil when the
// incident count could not be read: an unreadable count is not a count of zero, so the family is
// omitted and a database error cannot make open incidents look resolved.
func RenderMetrics(out *observe.Prom, cur *Current, open map[k.Status]uint64, now clock.Millis) {
	var ages []observe.Series
	stale := false
	if cur != nil {
		age := ageOf(cur.SampledAt, now)
		stale = age > k.MaxSampleAge
		ages = append(ages, observe.Series{Value: uint64(age / time.Second)})
	}
	out.GaugeLabelled("monitoring_sample_age_seconds", "Age of the newest monitoring sample, by the live clock.", ages)

	type component struct {
		name   string
		status k.Status
	}
	var statuses []component
	var due []observe.Series
	dueOf := func(name string, secs *uint64) {
		if !stale && secs != nil {
			due = append(due, observe.Series{Labels: []observe.Label{{Name: "component", Value: name}}, Value: *secs})
		}
	}
	if cur != nil {
		a := cur.Assessment
		shown := func(s k.Status) k.Status {
			if stale {
				return k.Unknown
			}
			return s
		}
		statuses = append(statuses, component{"overall", shown(a.Status)})
		for _, st := range a.Stages {
			statuses = append(statuses, component{string(st.Stage), shown(st.Status)})
			dueOf(string(st.Stage), st.OldestDueAgeSecs)
		}
		statuses = append(statuses, component{k.PlatformComponent, shown(a.Platform.Status)})
		dueOf(k.PlatformComponent, a.Platform.OldestDueAgeSecs)
	}
	var series []observe.Series
	for _, c := range statuses {
		for _, s := range k.Statuses {
			v := uint64(0)
			if s == c.status {
				v = 1
			}
			series = append(series, observe.Series{Labels: []observe.Label{{Name: "component", Value: c.name}, {Name: "status", Value: string(s)}}, Value: v})
		}
	}
	out.GaugeLabelled("monitoring_status", "Current assessment per component, one series per status (1 for the current one).", series)
	out.GaugeLabelled("monitoring_oldest_due_age_seconds", "Age of the oldest overdue unit per component.", due)
	if open != nil {
		var inc []observe.Series
		for _, s := range []k.Status{k.Degraded, k.Failing} {
			inc = append(inc, observe.Series{Labels: []observe.Label{{Name: "severity", Value: string(s)}}, Value: open[s]})
		}
		out.GaugeLabelled("monitoring_open_incidents", "Open monitoring incidents by severity.", inc)
	}
}
