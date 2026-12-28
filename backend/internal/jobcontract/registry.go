// Package jobcontract loads the frozen job messages of contracts/messages and checks examples
// against their JSON schemas. The Rust reference decodes the same examples with its real
// decoder (apps/companion/tests/job_contracts.rs).
package jobcontract

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
)

// Entry is one job type of registry.json.
type Entry struct {
	JobType          string `json:"job_type"`
	Queue            string `json:"queue"`
	SchemaVersion    uint16 `json:"schema_version"`
	MinSchemaVersion uint16 `json:"min_schema_version"`
	PayloadSchema    string `json:"payload_schema"`
	Example          string `json:"example"`
}

// Registry is the loaded contract.
type Registry struct {
	dir      string
	Entries  []Entry
	envelope *jsonschema.Schema
	payloads map[string]*jsonschema.Schema
}

// Load reads dir/registry.json and compiles every schema.
func Load(dir string) (*Registry, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "registry.json"))
	if err != nil {
		return nil, err
	}
	var file struct {
		Envelope string  `json:"envelope"`
		Jobs     []Entry `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("registry.json: %w", err)
	}
	r := &Registry{dir: dir, Entries: file.Jobs, payloads: map[string]*jsonschema.Schema{}}
	c := jsonschema.NewCompiler()
	if r.envelope, err = c.Compile(filepath.Join(dir, file.Envelope)); err != nil {
		return nil, fmt.Errorf("envelope schema: %w", err)
	}
	for _, e := range r.Entries {
		if _, dup := r.payloads[e.JobType]; dup {
			return nil, fmt.Errorf("registry.json lists %s twice", e.JobType)
		}
		s, err := c.Compile(filepath.Join(dir, e.PayloadSchema))
		if err != nil {
			return nil, fmt.Errorf("%s schema: %w", e.JobType, err)
		}
		r.payloads[e.JobType] = s
	}
	return r, nil
}

// Specs is what a consumer registers with job.Decode.
func (r *Registry) Specs() job.Specs {
	out := job.Specs{}
	for _, e := range r.Entries {
		out[e.JobType] = job.Spec{Type: e.JobType, Min: e.MinSchemaVersion, Current: e.SchemaVersion, Queue: e.Queue}
	}
	return out
}

// ReadExample returns the raw example envelope of a job type.
func (r *Registry) ReadExample(e Entry) ([]byte, error) {
	return os.ReadFile(filepath.Join(r.dir, e.Example))
}

// Validate checks a producer's envelope: the envelope schema, then the payload schema of its
// job type. Producers write exactly the frozen fields; additions fail here.
func (r *Registry) Validate(raw []byte) error {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if err := r.envelope.Validate(doc); err != nil {
		return fmt.Errorf("envelope: %w", err)
	}
	m := doc.(map[string]any)
	jt, _ := m["job_type"].(string)
	s, ok := r.payloads[jt]
	if !ok {
		return fmt.Errorf("job type %q is not registered", jt)
	}
	if err := s.Validate(m["payload"]); err != nil {
		return fmt.Errorf("payload of %s: %w", jt, err)
	}
	return nil
}
