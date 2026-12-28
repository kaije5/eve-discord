// Package job defines the envelope every queued job travels in and checks it before a payload is
// read. The shapes are frozen in contracts/messages; the Rust reference writes the same
// envelope (crates/kernel/src/job.rs). Times are Unix milliseconds as JSON numbers.
package job

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
)

// Failures a consumer tells apart: a message it cannot read at all, a type nobody registered and
// a schema version outside what this build handles. None of them is worth retrying.
var (
	ErrMalformed         = errors.New("job envelope is malformed")
	ErrUnknownType       = errors.New("job type is not registered")
	ErrUnsupportedSchema = errors.New("job schema version is not supported")
)

// Spec is what a build knows about one job type.
type Spec struct {
	Type    string
	Min     uint16 // oldest schema version still read
	Current uint16 // version written
	Queue   string
}

// Specs maps a job type to its Spec.
type Specs map[string]Spec

// Envelope is the decoded wrapper. Payload is left raw for the typed consumer.
type Envelope struct {
	JobID          string          `json:"job_id"`
	JobType        string          `json:"job_type"`
	SchemaVersion  uint16          `json:"schema_version"`
	CreatedAt      int64           `json:"created_at"`
	ScheduledFor   int64           `json:"scheduled_for"`
	Attempt        uint32          `json:"attempt"`
	CorrelationID  string          `json:"correlation_id"`
	IdempotencyKey string          `json:"idempotency_key"`
	Payload        json.RawMessage `json:"payload"`
}

const maxSafeInt = 1<<53 - 1

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Decode reads one envelope and checks its type and schema version against specs. Unknown
// envelope fields are ignored so older consumers tolerate additions. Errors never carry the
// payload.
func Decode(raw []byte, specs Specs) (Envelope, Spec, error) {
	// Pointers record presence: a missing or null field must not read as zero.
	var w struct {
		JobID          *string         `json:"job_id"`
		JobType        *string         `json:"job_type"`
		SchemaVersion  *uint16         `json:"schema_version"`
		CreatedAt      *int64          `json:"created_at"`
		ScheduledFor   *int64          `json:"scheduled_for"`
		Attempt        *uint32         `json:"attempt"`
		CorrelationID  *string         `json:"correlation_id"`
		IdempotencyKey *string         `json:"idempotency_key"`
		Payload        json.RawMessage `json:"payload"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&w); err != nil {
		return Envelope{}, Spec{}, fmt.Errorf("%w: %s", ErrMalformed, shortCause(err))
	}
	// Anything after the envelope, even a lone character, damages the message.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Envelope{}, Spec{}, fmt.Errorf("%w: data after the envelope", ErrMalformed)
	}
	for name, absent := range map[string]bool{
		"job_id": w.JobID == nil, "job_type": w.JobType == nil, "schema_version": w.SchemaVersion == nil,
		"created_at": w.CreatedAt == nil, "scheduled_for": w.ScheduledFor == nil, "attempt": w.Attempt == nil,
		"correlation_id": w.CorrelationID == nil, "idempotency_key": w.IdempotencyKey == nil,
	} {
		if absent {
			return Envelope{}, Spec{}, fmt.Errorf("%w: %s is missing or null", ErrMalformed, name)
		}
	}
	env := Envelope{JobID: *w.JobID, JobType: *w.JobType, SchemaVersion: *w.SchemaVersion, CreatedAt: *w.CreatedAt,
		ScheduledFor: *w.ScheduledFor, Attempt: *w.Attempt, CorrelationID: *w.CorrelationID,
		IdempotencyKey: *w.IdempotencyKey, Payload: w.Payload}
	switch {
	case !uuidRE.MatchString(env.JobID):
		return Envelope{}, Spec{}, fmt.Errorf("%w: job_id is not a lowercase uuid", ErrMalformed)
	case !uuidRE.MatchString(env.CorrelationID):
		return Envelope{}, Spec{}, fmt.Errorf("%w: correlation_id is not a lowercase uuid", ErrMalformed)
	case env.JobType == "":
		return Envelope{}, Spec{}, fmt.Errorf("%w: job_type is empty", ErrMalformed)
	case env.IdempotencyKey == "":
		return Envelope{}, Spec{}, fmt.Errorf("%w: idempotency_key is empty", ErrMalformed)
	case env.CreatedAt < 0 || env.CreatedAt > maxSafeInt || env.ScheduledFor < 0 || env.ScheduledFor > maxSafeInt:
		return Envelope{}, Spec{}, fmt.Errorf("%w: a time is outside 0..2^53-1", ErrMalformed)
	case len(env.Payload) == 0 || env.Payload[0] != '{':
		return Envelope{}, Spec{}, fmt.Errorf("%w: payload is not an object", ErrMalformed)
	}
	spec, ok := specs[env.JobType]
	if !ok {
		return Envelope{}, Spec{}, fmt.Errorf("%w: %q", ErrUnknownType, env.JobType)
	}
	if env.SchemaVersion < spec.Min || env.SchemaVersion > spec.Current {
		return Envelope{}, Spec{}, fmt.Errorf("%w: %s got %d, supported %d..%d",
			ErrUnsupportedSchema, env.JobType, env.SchemaVersion, spec.Min, spec.Current)
	}
	return env, spec, nil
}

// shortCause keeps the kind of the JSON error and drops anything that could echo input.
func shortCause(err error) string {
	var ute *json.UnmarshalTypeError
	switch {
	case errors.As(err, &ute):
		return "field " + ute.Field + " has the wrong type"
	default:
		var se *json.SyntaxError
		if errors.As(err, &se) {
			return "not valid JSON"
		}
		return "cannot be read"
	}
}
