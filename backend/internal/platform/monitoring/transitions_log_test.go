package monitoring_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"testing"

	k "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/platform/monitoring"
)

// An incident transition is logged with the fixed fields only: the component and reason codes, the
// severity and the count. Nothing free-form from an adapter reaches the log.
func TestTransitionsAreLoggedWithFixedFieldsOnly(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		if len(groups) == 0 && (a.Key == slog.TimeKey || a.Key == slog.LevelKey) {
			return slog.Attr{}
		}
		return a
	}}))
	monitoring.LogTransitions(log, []monitoring.Transition{
		{Kind: monitoring.Opened, Component: "evaluation", Reason: k.Reason("alert_pending"), Severity: k.Status("failing"), Affected: 3},
		{Kind: monitoring.Resolved, Component: "evaluation", Reason: k.Reason("alert_pending"), Severity: k.Status("failing"), Affected: 3},
	})
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d log lines, want 2: %s", len(lines), buf.String())
	}
	var events [2]map[string]any
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &events[i]); err != nil {
			t.Fatal(err)
		}
	}
	var keys []string
	for key := range events[0] {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	want := []string{"affected", "component", "msg", "reason", "severity", "transition"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Fatalf("fields %v, want exactly %v", keys, want)
	}
	if events[0]["transition"] != "opened" || events[1]["transition"] != "resolved" || events[0]["reason"] != "alert_pending" {
		t.Fatalf("%v %v", events[0], events[1])
	}
}
