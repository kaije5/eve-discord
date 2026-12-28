package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

type fakeStore struct {
	outbox []jobs.OutboxCount
	execs  []jobs.ExecutionCount
	sched  int64
	err    error
}

func (f fakeStore) OutboxCounts(context.Context) ([]jobs.OutboxCount, error) { return f.outbox, f.err }
func (f fakeStore) ExecutionCounts(context.Context) ([]jobs.ExecutionCount, error) {
	return f.execs, f.err
}
func (f fakeStore) EnabledSchedules(context.Context) (int64, error) { return f.sched, f.err }

type fakeProbe struct{ err error }

func (f fakeProbe) Depth(_ context.Context, q jobs.Queue) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	return int64(len(q)), nil
}
func (f fakeProbe) DeadLetters(context.Context) (int64, error) { return 3, f.err }
func (f fakeProbe) Delayed(context.Context) (int64, error)     { return 2, f.err }

func TestCollectGathersTheDurableCountsAndTheQueueCountsIntoOneReport(t *testing.T) {
	store := fakeStore{outbox: []jobs.OutboxCount{{Status: "pending", Queue: "Maintenance", Count: 4}}, sched: 7}
	ev, err := jobs.Collect(context.Background(), store, fakeProbe{}, clock.Millis(42))
	if err != nil {
		t.Fatal(err)
	}
	if ev.At != 42 || ev.EnabledSchedules != 7 || len(ev.Outbox) != 1 || !ev.Queues.Available || ev.Queues.DeadLetters != 3 || ev.Queues.Delayed != 2 {
		t.Fatalf("%+v", ev)
	}
	if ev.Queues.Depth["Maintenance"] != int64(len("Maintenance")) || len(ev.Queues.Depth) != len(jobs.AllQueues) {
		t.Fatalf("depths %+v", ev.Queues.Depth)
	}
}

func TestCollectKeepsThePostgresEvidenceWhenRedisCannotBeReadAndSaysSoWithoutTheError(t *testing.T) {
	store := fakeStore{outbox: []jobs.OutboxCount{{Status: "pending", Queue: "Maintenance", Count: 1}}}
	ev, err := jobs.Collect(context.Background(), store, fakeProbe{err: errors.New("dial tcp 10.0.0.9:6379: password=hunter2")}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Queues.Available || len(ev.Outbox) != 1 {
		t.Fatalf("%+v", ev)
	}
	raw, _ := json.Marshal(ev)
	if strings.Contains(string(raw), "hunter2") || strings.Contains(string(raw), "10.0.0.9") {
		t.Fatalf("the report leaks the Redis error: %s", raw)
	}
}

func TestCollectFailsWhenPostgresCannotBeRead(t *testing.T) {
	if _, err := jobs.Collect(context.Background(), fakeStore{err: errors.New("boom")}, fakeProbe{}, 0); err == nil {
		t.Fatal("an unreadable database produced a report")
	}
}

func TestTheReportIsStableJSONWithEmptyListsInsteadOfNull(t *testing.T) {
	ev, err := jobs.Collect(context.Background(), fakeStore{}, nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ev)
	for _, want := range []string{`"outbox":[]`, `"executions":[]`, `"queues":{"available":false`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}
}
