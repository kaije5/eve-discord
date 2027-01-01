package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

// lockedBuffer is a log sink the supervisor's goroutines can share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) lines() []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(l.b.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func (r *rig) depsLogging(sink *lockedBuffer) jobs.Deps {
	d := r.deps()
	d.Log = slog.New(slog.NewJSONHandler(sink, nil))
	return d
}

func TestJobLifecycleLogsCarryCorrelationFieldsAndNeverTheErrorText(t *testing.T) {
	r := newRig(t)
	var sink lockedBuffer
	h := func(_ context.Context, jc jobs.JobContext, _ job.Envelope) error {
		if jc.Attempt == 0 {
			return fault.New(fault.TransientInfra, "boom-handler-text")
		}
		return nil
	}
	s := jobs.NewSupervisor(r.exec, r.q, r.lease, r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})), r.cfg, r.depsLogging(&sink))
	e := r.post(1, "k", "TestJob", jobs.Notifications)
	r.step(s)
	r.clk.Advance(time.Second)
	r.step(s)

	results := map[string]map[string]any{}
	for _, l := range sink.lines() {
		if l["msg"] == "job attempt finished" {
			results[l["result"].(string)] = l
		}
	}
	for result, attempt := range map[string]float64{"retry": 0, "ok": 1} {
		l, found := results[result]
		if !found {
			t.Fatalf("no lifecycle line with result %q in %v", result, sink.lines())
		}
		if l["correlation_id"] != e.CorrelationID || l["job_type"] != "TestJob" || l["attempt"] != attempt {
			t.Errorf("%s: %v", result, l)
		}
		if _, ok := l["duration_ms"].(float64); !ok {
			t.Errorf("%s has no duration_ms: %v", result, l)
		}
	}
	sink.mu.Lock()
	text := sink.b.String()
	sink.mu.Unlock()
	if strings.Contains(text, "boom-handler-text") {
		t.Fatalf("the handler's error text reached the log: %s", text)
	}
}

func TestPublishingLogsTheEnqueueWithItsCorrelationFields(t *testing.T) {
	r := newRig(t)
	var sink lockedBuffer
	id := r.enqueue(1, "a", jobs.Notifications)
	_ = id
	if _, err := jobs.NewDispatcher(r.out, r.q, r.cfg, r.depsLogging(&sink)).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, l := range sink.lines() {
		if l["msg"] == "job enqueued" {
			if l["correlation_id"] != uuid(1001) || l["job_type"] != "TestJob" || l["queue"] == nil {
				t.Fatalf("%v", l)
			}
			return
		}
	}
	t.Fatalf("no enqueue line: %v", sink.lines())
}

func TestRestartsReuseOneConsumerName(t *testing.T) {
	r := newRig(t)
	ready := r.ready(reg("TestJob", jobs.Maintenance, ok, jobs.Options{}))
	for round := 0; round < 3; round++ {
		s := jobs.NewSupervisor(r.exec, r.q, r.lease, ready, r.cfg, r.deps())
		r.post(10+round, "restart"+string(rune('a'+round)), "TestJob", jobs.Maintenance)
		r.step(s)
	}
	groups := r.ns.Client.XInfoGroups(context.Background(), r.keys.Stream(jobs.Maintenance)).Val()
	if len(groups) != 1 || groups[0].Consumers != 1 {
		t.Fatalf("every restart added a consumer: %+v", groups)
	}
}

// outageTransport fails every read for the first failures calls, as a killed Redis connection does.
type outageTransport struct {
	jobs.Transport
	mu       sync.Mutex
	failures int
}

func (o *outageTransport) Read(ctx context.Context, q jobs.Queue, consumer string, count int) ([]jobs.Delivery, error) {
	o.mu.Lock()
	if o.failures > 0 {
		o.failures--
		o.mu.Unlock()
		return nil, fault.New(fault.TransientInfra, "redis connection reset")
	}
	o.mu.Unlock()
	return o.Transport.Read(ctx, q, consumer, count)
}

func (o *outageTransport) Reclaim(ctx context.Context, q jobs.Queue, consumer string, idle time.Duration, cursor string, count int) (jobs.Reclaimed, error) {
	o.mu.Lock()
	failing := o.failures > 0
	o.mu.Unlock()
	if failing {
		return jobs.Reclaimed{}, fault.New(fault.TransientInfra, "redis connection reset")
	}
	return o.Transport.Reclaim(ctx, q, consumer, idle, cursor, count)
}

func TestRedisConnectionsKilledDuringARunDoNotStopTheConsumersAndWorkResumes(t *testing.T) {
	r := newRig(t)
	ran := make(chan struct{})
	var once sync.Once
	h := func(context.Context, jobs.JobContext, job.Envelope) error { once.Do(func() { close(ran) }); return nil }
	tr := &outageTransport{Transport: r.q, failures: 50}
	var sink lockedBuffer
	s := jobs.NewSupervisor(r.exec, tr, r.lease, r.ready(reg("TestJob", jobs.Notifications, h, jobs.Options{})), r.cfg, r.depsLogging(&sink))
	s.SetPacer(func(ctx context.Context, _ time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
			return nil
		}
	})
	r.post(1, "k", "TestJob", jobs.Notifications)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, time.Second) }()
	select {
	case <-ran:
	case <-time.After(20 * time.Second):
		stop()
		t.Fatal("the job never ran after the outage ended")
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("Run ended with %v", err)
	}
	var sawOutage, sawRecovery bool
	for _, l := range sink.lines() {
		sawOutage = sawOutage || l["msg"] == "job consumer cannot reach redis; will keep retrying"
		sawRecovery = sawRecovery || l["msg"] == "redis available again; job consumers resumed"
	}
	if !sawOutage || !sawRecovery {
		t.Fatalf("outage logged %v, recovery logged %v", sawOutage, sawRecovery)
	}
}
