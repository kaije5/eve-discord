package jobcontract_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/routecheck"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

func load(t *testing.T) *jobcontract.Registry {
	t.Helper()
	r, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestEveryExampleIsAValidEnvelopeForItsType(t *testing.T) {
	r := load(t)
	if len(r.Entries) != 15 {
		t.Fatalf("expected the 15 job types of L02, got %d", len(r.Entries))
	}
	for _, e := range r.Entries {
		raw, err := r.ReadExample(e)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Validate(raw); err != nil {
			t.Errorf("%s: %v", e.JobType, err)
		}
		env, spec, err := job.Decode(raw, r.Specs())
		if err != nil {
			t.Errorf("%s: %v", e.JobType, err)
			continue
		}
		if env.JobType != e.JobType || spec.Queue != e.Queue || env.SchemaVersion != e.SchemaVersion {
			t.Errorf("%s: decoded %+v with %+v", e.JobType, env, spec)
		}
	}
}

// Every field of every payload is required by its schema: dropping it, changing its type or
// adding another must fail validation, and so must a version the build does not read.
func TestChangedMessagesAreRefused(t *testing.T) {
	r := load(t)
	var dropped, retyped, added, versions int
	for _, e := range r.Entries {
		raw, _ := r.ReadExample(e)
		var env map[string]any
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		clone := func() map[string]any {
			var c map[string]any
			_ = json.Unmarshal(raw, &c)
			return c
		}
		check := func(what string, c map[string]any) {
			t.Helper()
			out, _ := json.Marshal(c)
			if err := r.Validate(out); err == nil {
				t.Errorf("%s: %s was accepted", e.JobType, what)
			}
		}
		payload := env["payload"].(map[string]any)
		for k, v := range payload {
			c := clone()
			delete(c["payload"].(map[string]any), k)
			check("payload without "+k, c)
			dropped++
			c = clone()
			if _, isNum := v.(float64); isNum {
				c["payload"].(map[string]any)[k] = "1"
			} else {
				c["payload"].(map[string]any)[k] = 1
			}
			check("payload field "+k+" with another type", c)
			retyped++
		}
		c := clone()
		c["payload"].(map[string]any)["surprise"] = true
		check("payload with an extra field", c)
		added++
		for _, k := range []string{"job_id", "job_type", "schema_version", "created_at", "scheduled_for", "attempt", "correlation_id", "idempotency_key", "payload"} {
			c := clone()
			delete(c, k)
			check("envelope without "+k, c)
			// The consumer's decoder must refuse it too, not only the schema.
			out, _ := json.Marshal(c)
			if _, _, err := job.Decode(out, r.Specs()); err == nil {
				t.Errorf("%s: Decode accepted an envelope without %s", e.JobType, k)
			}
			dropped++
		}
		c = clone()
		c["created_at"] = "1765000000000"
		check("created_at as text", c)
		retyped++
		// A version the build does not read is refused by the decoder.
		c = clone()
		c["schema_version"] = float64(e.SchemaVersion + 1)
		out, _ := json.Marshal(c)
		if _, _, err := job.Decode(out, r.Specs()); !errors.Is(err, job.ErrUnsupportedSchema) {
			t.Errorf("%s: a newer schema version gave %v", e.JobType, err)
		}
		versions++
	}
	if dropped < 100 || retyped < 25 || added != 15 || versions != 15 {
		t.Fatalf("too few mutations: dropped=%d retyped=%d added=%d versions=%d", dropped, retyped, added, versions)
	}
}

var (
	jobTypeConst = regexp.MustCompile(`const\s+JOB_TYPE\s*:\s*&'static str\s*=\s*"([^"]+)"`)
	marketJob    = regexp.MustCompile(`market_job!\(\s*(?:///[^\n]*\s*)*\w+,\s*"([^"]+)"`)
)

// A job type added in Rust must be added to the registry in the same change.
func TestRegistryListsEveryRustJobType(t *testing.T) {
	r := load(t)
	root := filepath.Dir(cases.Root(t))
	found := map[string]bool{}
	for _, dir := range []string{"apps", "modules", "crates"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".rs") {
				return err
			}
			if strings.Contains(p, "/tests/") || strings.HasSuffix(p, "_tests.rs") || strings.HasSuffix(p, "/tests.rs") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			src := string(b)
			src = routecheck.StripTestModules(src)
			for _, m := range jobTypeConst.FindAllStringSubmatch(src, -1) {
				if m[1] != "$job_type" {
					found[m[1]] = true
				}
			}
			for _, m := range marketJob.FindAllStringSubmatch(src, -1) {
				found[m[1]] = true
			}
			return nil
		})
	}
	// `const JOB_TYPE = $job_type` inside the macro is matched by the literal arguments instead.
	delete(found, "$job_type")
	var rust, reg []string
	for k := range found {
		rust = append(rust, k)
	}
	for _, e := range r.Entries {
		reg = append(reg, e.JobType)
	}
	sort.Strings(rust)
	sort.Strings(reg)
	if strings.Join(rust, ",") != strings.Join(reg, ",") {
		t.Fatalf("job types differ\n rust:     %v\n registry: %v", rust, reg)
	}
}
