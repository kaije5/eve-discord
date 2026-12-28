package observe_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

func TestPromTextMatchesTheExpositionFormatTheRustBuildWrites(t *testing.T) {
	var p observe.Prom
	p.Counter("jobs_completed_total", "Jobs done.", 3)
	p.Gauge("outbox_pending", "Rows\nwaiting.", 7)
	p.GaugeLabelled("job_queue_depth", "Depth by queue.", []observe.Series{
		{Labels: []observe.Label{{"queue", `jobs:"a"\b`}}, Value: 2},
		{Labels: []observe.Label{{"queue", "x\ny"}}, Value: 0},
	})
	p.CounterLabelled("e_total", "E.", []observe.Series{{Labels: []observe.Label{{"a", "1"}, {"b", "2"}}, Value: 9}})
	want := "# HELP jobs_completed_total Jobs done.\n# TYPE jobs_completed_total counter\njobs_completed_total 3\n" +
		"# HELP outbox_pending Rows waiting.\n# TYPE outbox_pending gauge\noutbox_pending 7\n" +
		"# HELP job_queue_depth Depth by queue.\n# TYPE job_queue_depth gauge\n" +
		`job_queue_depth{queue="jobs:\"a\"\\b"} 2` + "\n" + `job_queue_depth{queue="x\ny"} 0` + "\n" +
		"# HELP e_total E.\n# TYPE e_total counter\n" + `e_total{a="1",b="2"} 9` + "\n"
	if got := p.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestHistogramIsCumulativeWithAnInfBucketAndSecondsSum(t *testing.T) {
	h := observe.NewHistogram(0.1, 1)
	h.Observe(50 * time.Millisecond)
	h.Observe(100 * time.Millisecond) // on the bound: inside it
	h.Observe(2 * time.Second)
	var p observe.Prom
	p.Histogram("d_seconds", "D.", h)
	want := "# HELP d_seconds D.\n# TYPE d_seconds histogram\n" +
		"d_seconds_bucket{le=\"0.1\"} 2\nd_seconds_bucket{le=\"1\"} 2\nd_seconds_bucket{le=\"+Inf\"} 3\n" +
		"d_seconds_sum 2.15\nd_seconds_count 3\n"
	if got := p.String(); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if h.Count() != 3 {
		t.Fatalf("count %d", h.Count())
	}
}

func TestLoggerFiltersByLevelAndRedactsSecrets(t *testing.T) {
	var buf bytes.Buffer
	l, err := observe.NewLogger(&buf, "warn", "json")
	if err != nil {
		t.Fatal(err)
	}
	l.Info("hidden by level")
	l.Warn("shown", "token", secret.New("canary-123"))
	out := buf.String()
	if strings.Contains(out, "hidden") || strings.Contains(out, "canary-123") || !strings.Contains(out, `"msg":"shown"`) {
		t.Fatalf("log output: %s", out)
	}
	if _, err := observe.NewLogger(&buf, "loud", "json"); err == nil {
		t.Fatal("bad level accepted")
	}
	if _, err := observe.NewLogger(&buf, "info", "xml"); err == nil {
		t.Fatal("bad format accepted")
	}
}

func TestTraceIsBelowDebug(t *testing.T) {
	var buf bytes.Buffer
	l, _ := observe.NewLogger(&buf, "debug", "pretty")
	l.Log(nil, observe.LevelTrace, "too fine")
	l.Debug("fine enough")
	if strings.Contains(buf.String(), "too fine") || !strings.Contains(buf.String(), "fine enough") {
		t.Fatalf("%s", buf.String())
	}
}
