package job_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
)

var specs = job.Specs{
	"Echo":  {Type: "Echo", Min: 2, Current: 3, Queue: "Maintenance"},
	"Other": {Type: "Other", Min: 1, Current: 1, Queue: "Maintenance"},
}

const valid = `{"job_id":"00000000-0000-4000-8000-000000000001","job_type":"Echo","schema_version":3,"created_at":1765000000000,"scheduled_for":1765000060000,"attempt":0,"correlation_id":"00000000-0000-4000-9000-000000000001","idempotency_key":"k","payload":{"text":"hi"}}`

func TestDecodeAcceptsAValidEnvelope(t *testing.T) {
	env, spec, err := job.Decode([]byte(valid), specs)
	if err != nil {
		t.Fatal(err)
	}
	if env.JobType != "Echo" || spec.Queue != "Maintenance" || string(env.Payload) != `{"text":"hi"}` {
		t.Fatalf("%+v %+v", env, spec)
	}
}

func TestDecodeToleratesUnknownEnvelopeFields(t *testing.T) {
	raw := strings.Replace(valid, `"attempt":0`, `"attempt":0,"added_later":true`, 1)
	if _, _, err := job.Decode([]byte(raw), specs); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeSchemaVersionWindow(t *testing.T) {
	for _, tc := range []struct {
		version string
		ok      bool
	}{{"1", false}, {"2", true}, {"3", true}, {"4", false}, {"0", false}} {
		raw := strings.Replace(valid, `"schema_version":3`, `"schema_version":`+tc.version, 1)
		_, _, err := job.Decode([]byte(raw), specs)
		if tc.ok && err != nil {
			t.Errorf("version %s: %v", tc.version, err)
		}
		if !tc.ok && !errors.Is(err, job.ErrUnsupportedSchema) {
			t.Errorf("version %s: want ErrUnsupportedSchema, got %v", tc.version, err)
		}
	}
}

func TestDecodeRefusesUnknownType(t *testing.T) {
	raw := strings.Replace(valid, `"job_type":"Echo"`, `"job_type":"Nope"`, 1)
	if _, _, err := job.Decode([]byte(raw), specs); !errors.Is(err, job.ErrUnknownType) {
		t.Fatalf("got %v", err)
	}
}

func TestDecodeRefusesMalformedEnvelopes(t *testing.T) {
	bad := map[string]string{
		"not json":                "{",
		"not an object":           `[]`,
		"missing job_id":          strings.Replace(valid, `"job_id":"00000000-0000-4000-8000-000000000001",`, "", 1),
		"job_id not a uuid":       strings.Replace(valid, "00000000-0000-4000-8000-000000000001", "nope", 1),
		"uppercase uuid":          strings.Replace(valid, "00000000-0000-4000-8000-000000000001", "0000000A-0000-4000-8000-000000000001", 1),
		"version as text":         strings.Replace(valid, `"schema_version":3`, `"schema_version":"3"`, 1),
		"version above u16":       strings.Replace(valid, `"schema_version":3`, `"schema_version":70000`, 1),
		"created_at as text":      strings.Replace(valid, `"created_at":1765000000000`, `"created_at":"1765000000000"`, 1),
		"created_at fractional":   strings.Replace(valid, `"created_at":1765000000000`, `"created_at":1.5`, 1),
		"created_at negative":     strings.Replace(valid, `"created_at":1765000000000`, `"created_at":-1`, 1),
		"created_at beyond 2^53":  strings.Replace(valid, `"created_at":1765000000000`, `"created_at":9007199254740993`, 1),
		"attempt negative":        strings.Replace(valid, `"attempt":0`, `"attempt":-1`, 1),
		"attempt above u32":       strings.Replace(valid, `"attempt":0`, `"attempt":4294967296`, 1),
		"empty idempotency key":   strings.Replace(valid, `"idempotency_key":"k"`, `"idempotency_key":""`, 1),
		"payload not an object":   strings.Replace(valid, `"payload":{"text":"hi"}`, `"payload":"hi"`, 1),
		"payload missing":         strings.Replace(valid, `,"payload":{"text":"hi"}`, "", 1),
		"payload null":            strings.Replace(valid, `"payload":{"text":"hi"}`, `"payload":null`, 1),
		"correlation_id not uuid": strings.Replace(valid, "00000000-0000-4000-9000-000000000001", "x", 1),
	}
	for name, raw := range bad {
		_, _, err := job.Decode([]byte(raw), specs)
		if !errors.Is(err, job.ErrMalformed) {
			t.Errorf("%s: want ErrMalformed, got %v", name, err)
		}
	}
}

func TestDecodeRefusesMissingOrNullRequiredFields(t *testing.T) {
	for _, field := range []string{"job_id", "job_type", "schema_version", "created_at", "scheduled_for", "attempt", "correlation_id", "idempotency_key", "payload"} {
		var m map[string]json.RawMessage
		_ = json.Unmarshal([]byte(valid), &m)
		delete(m, field)
		missing, _ := json.Marshal(m)
		if _, _, err := job.Decode(missing, specs); !errors.Is(err, job.ErrMalformed) {
			t.Errorf("without %s: want ErrMalformed, got %v", field, err)
		}
		m[field] = json.RawMessage("null")
		null, _ := json.Marshal(m)
		if _, _, err := job.Decode(null, specs); !errors.Is(err, job.ErrMalformed) {
			t.Errorf("%s null: want ErrMalformed, got %v", field, err)
		}
	}
}

func TestDecodeRefusesAnythingAfterTheEnvelope(t *testing.T) {
	for _, tail := range []string{"x", "{", " {} ", "[", `"s"`, "1"} {
		if _, _, err := job.Decode([]byte(valid+tail), specs); !errors.Is(err, job.ErrMalformed) {
			t.Errorf("tail %q: want ErrMalformed, got %v", tail, err)
		}
	}
	if _, _, err := job.Decode([]byte(valid+"\n  "), specs); err != nil {
		t.Errorf("trailing whitespace is fine: %v", err)
	}
}

func TestErrorsNameTheProblemWithoutThePayload(t *testing.T) {
	raw := strings.Replace(valid, `"schema_version":3`, `"schema_version":9`, 1)
	_, _, err := job.Decode([]byte(raw), specs)
	if err == nil || strings.Contains(err.Error(), "hi") {
		t.Fatalf("error leaks payload or is nil: %v", err)
	}
	if !strings.Contains(err.Error(), "9") || !strings.Contains(err.Error(), "2..3") {
		t.Fatalf("error should name the version and the supported window: %v", err)
	}
}
