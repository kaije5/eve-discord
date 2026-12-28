package jobs_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

// The names and stream suffixes are the ones the Rust queues write, so both backends can drain the
// same Redis and outbox rows.
func TestQueuesMatchTheRustTable(t *testing.T) {
	want := []struct{ name, suffix string }{
		{"MarketOrders", "jobs:market:orders"}, {"MarketHistory", "jobs:market:history"},
		{"AlertsEvaluate", "jobs:alerts:evaluate"}, {"Notifications", "jobs:notifications"},
		{"AuthRefresh", "jobs:auth:refresh"}, {"StaticData", "jobs:static-data"}, {"Maintenance", "jobs:maintenance"},
	}
	if len(jobs.AllQueues) != len(want) {
		t.Fatalf("%d queues", len(jobs.AllQueues))
	}
	for i, w := range want {
		q := jobs.AllQueues[i]
		if string(q) != w.name || q.Suffix() != w.suffix {
			t.Errorf("queue %d = %s %s, want %s %s", i, q, q.Suffix(), w.name, w.suffix)
		}
		if back, ok := jobs.QueueBySuffix(w.suffix); !ok || back != q {
			t.Errorf("QueueBySuffix(%s) = %v %v", w.suffix, back, ok)
		}
		if back, ok := jobs.QueueByName(w.name); !ok || back != q {
			t.Errorf("QueueByName(%s) = %v %v", w.name, back, ok)
		}
	}
	if _, ok := jobs.QueueBySuffix("jobs:dead-letter"); ok {
		t.Error("the dead-letter stream is not a work queue")
	}
	if _, ok := jobs.QueueByName("nope"); ok {
		t.Error("an unknown name was accepted")
	}
}

func TestEveryQueueTheRegistryNamesExists(t *testing.T) {
	raw, err := os.ReadFile("../../../../contracts/messages/registry.json")
	if err != nil {
		t.Fatal(err)
	}
	var reg struct {
		Jobs []struct {
			JobType string `json:"job_type"`
			Queue   string `json:"queue"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &reg); err != nil {
		t.Fatal(err)
	}
	if len(reg.Jobs) == 0 {
		t.Fatal("empty registry")
	}
	for _, j := range reg.Jobs {
		if _, ok := jobs.QueueByName(j.Queue); !ok {
			t.Errorf("%s names the queue %q, which this build does not define", j.JobType, j.Queue)
		}
	}
}
