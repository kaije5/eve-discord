package observe_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/observe"
)

func TestTheLevelNamesAreAcceptedInAnyCaseAndAnUnknownOneNamesTheChoices(t *testing.T) {
	for _, name := range []string{"trace", "DEBUG", "Info", " warn ", "ERROR"} {
		if _, err := observe.NewLogger(&bytes.Buffer{}, name, "json"); err != nil {
			t.Errorf("level %q refused: %v", name, err)
		}
	}
	_, err := observe.NewLogger(&bytes.Buffer{}, "verbose", "json")
	if err == nil || !strings.Contains(err.Error(), "trace, debug, info, warn, error") {
		t.Fatalf("an unknown level must name the valid ones: %v", err)
	}
	if strings.Contains(err.Error(), "verbose") {
		t.Fatalf("the error echoes the bad value: %v", err)
	}
}

func TestJSONIsOneObjectPerEventWithLevelMessageAndFieldsAndPrettyIsNotJSON(t *testing.T) {
	var buf bytes.Buffer
	l, err := observe.NewLogger(&buf, "info", "json")
	if err != nil {
		t.Fatal(err)
	}
	l.Info("first", "queue", "jobs:market:orders")
	l.Warn("second")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d lines for 2 events: %q", len(lines), buf.String())
	}
	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("a line is not one JSON object: %v", err)
	}
	if first["level"] != "INFO" || first["msg"] != "first" || first["queue"] != "jobs:market:orders" || first["time"] == nil {
		t.Fatalf("%v", first)
	}

	buf.Reset()
	p, err := observe.NewLogger(&buf, "info", "pretty")
	if err != nil {
		t.Fatal(err)
	}
	p.Info("hello")
	var any map[string]any
	if json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &any) == nil || !strings.Contains(buf.String(), "hello") {
		t.Fatalf("pretty output must be readable text, not JSON: %q", buf.String())
	}
}
