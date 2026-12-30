package monitoring

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
)

// The stored assessment (monitoring_state.assessment) and the read API share one JSON form, the
// one the Rust reference writes: instants are plain numbers (not the decimal strings of
// clock.Millis), absent values are null, and the members of every object come in the reference's
// order (struct field order; counts in the declaration order of their key). A history written by
// either backend is read by the other.

type reasonCounts map[Reason]uint64

func (c reasonCounts) MarshalJSON() ([]byte, error) {
	keys := make([]Reason, 0, len(c))
	for k := range c {
		if !k.Valid() {
			return nil, fmt.Errorf("monitoring: unknown reason %q", k)
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].rank() < keys[j].rank() })
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%s":%d`, k, c[k])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (c *reasonCounts) UnmarshalJSON(b []byte) error {
	m := map[Reason]uint64{}
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	for k := range m {
		if !k.Valid() {
			return fmt.Errorf("monitoring: unknown reason %q", k)
		}
	}
	*c = m
	return nil
}

type outcomeCounts map[Outcome]uint64

func (c outcomeCounts) MarshalJSON() ([]byte, error) {
	keys := make([]Outcome, 0, len(c))
	for k := range c {
		if !k.Valid() {
			return nil, fmt.Errorf("monitoring: unknown outcome %q", k)
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].rank() < keys[j].rank() })
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%s":%d`, k, c[k])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (c *outcomeCounts) UnmarshalJSON(b []byte) error {
	m := map[Outcome]uint64{}
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	for k := range m {
		if !k.Valid() {
			return fmt.Errorf("monitoring: unknown outcome %q", k)
		}
	}
	*c = m
	return nil
}

// dueUnits writes unit ids as decimal strings in numeric order; they are 64-bit hashes, beyond
// what a JSON number carries exactly.
type dueUnits map[uint64]int64

func (c dueUnits) MarshalJSON() ([]byte, error) {
	keys := make([]uint64, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"%d":%d`, k, c[k])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (c *dueUnits) UnmarshalJSON(b []byte) error {
	raw := map[string]int64{}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	m := make(map[uint64]int64, len(raw))
	for k, v := range raw {
		id, err := strconv.ParseUint(k, 10, 64)
		if err != nil {
			return fmt.Errorf("monitoring: due unit id %q", k)
		}
		m[id] = v
	}
	*c = m
	return nil
}

type wireDependency struct {
	Dependency Dependency `json:"dependency"`
	Available  *bool      `json:"available"`
	Required   bool       `json:"required"`
}

type wireStage struct {
	Stage            Stage         `json:"stage"`
	Status           Status        `json:"status"`
	Reasons          []Reason      `json:"reasons"`
	Expected         *uint64       `json:"expected"`
	Current          *uint64       `json:"current"`
	Outstanding      reasonCounts  `json:"outstanding"`
	OldestDueAgeSecs *uint64       `json:"oldest_due_age_secs"`
	LastSuccess      *int64        `json:"last_success"`
	Outcomes         outcomeCounts `json:"outcomes"`
	ObservedAt       *int64        `json:"observed_at"`
	DueUnits         dueUnits      `json:"due_units,omitempty"`
	Crossings        *uint64       `json:"crossings,omitempty"`
}

type wirePlatform struct {
	Status           Status           `json:"status"`
	Reasons          []Reason         `json:"reasons"`
	Dependencies     []wireDependency `json:"dependencies"`
	OldestDueAgeSecs *uint64          `json:"oldest_due_age_secs"`
	LastESISuccess   *int64           `json:"last_esi_success"`
	ObservedAt       *int64           `json:"observed_at"`
}

type wireAssessment struct {
	CheckedAt int64        `json:"checked_at"`
	Status    Status       `json:"status"`
	Reasons   []Reason     `json:"reasons"`
	Stages    []wireStage  `json:"stages"`
	Platform  wirePlatform `json:"platform"`
}

func toInt(m *clock.Millis) *int64 {
	if m == nil {
		return nil
	}
	v := int64(*m)
	return &v
}

func fromInt(v *int64) *clock.Millis {
	if v == nil {
		return nil
	}
	m := clock.Millis(*v)
	return &m
}

func reasonsOrEmpty(r []Reason) []Reason {
	if r == nil {
		return []Reason{}
	}
	return r
}

// MarshalJSON writes the reference's wire form.
func (a Assessment) MarshalJSON() ([]byte, error) {
	w := wireAssessment{CheckedAt: int64(a.CheckedAt), Status: a.Status, Reasons: reasonsOrEmpty(a.Reasons), Stages: []wireStage{}}
	for _, s := range a.Stages {
		ws := wireStage{Stage: s.Stage, Status: s.Status, Reasons: reasonsOrEmpty(s.Reasons), Expected: s.Expected, Current: s.Current,
			Outstanding: s.Outstanding, OldestDueAgeSecs: s.OldestDueAgeSecs, LastSuccess: toInt(s.LastSuccess), Outcomes: s.Outcomes,
			ObservedAt: toInt(s.ObservedAt), Crossings: s.Crossings}
		if ws.Outstanding == nil {
			ws.Outstanding = reasonCounts{}
		}
		if ws.Outcomes == nil {
			ws.Outcomes = outcomeCounts{}
		}
		if len(s.DueUnits) > 0 {
			ws.DueUnits = dueUnits{}
			for k, v := range s.DueUnits {
				ws.DueUnits[k] = int64(v)
			}
		}
		w.Stages = append(w.Stages, ws)
	}
	p := a.Platform
	w.Platform = wirePlatform{Status: p.Status, Reasons: reasonsOrEmpty(p.Reasons), Dependencies: []wireDependency{}, OldestDueAgeSecs: p.OldestDueAgeSecs,
		LastESISuccess: toInt(p.LastESISuccess), ObservedAt: toInt(p.ObservedAt)}
	for _, d := range p.Dependencies {
		w.Platform.Dependencies = append(w.Platform.Dependencies, wireDependency{Dependency: d.Dependency, Available: d.Available, Required: d.Required})
	}
	return json.Marshal(w)
}

// UnmarshalJSON reads the reference's wire form.
func (a *Assessment) UnmarshalJSON(b []byte) error {
	var w wireAssessment
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	out := Assessment{CheckedAt: clock.Millis(w.CheckedAt), Status: w.Status, Reasons: reasonsOrEmpty(w.Reasons)}
	for _, s := range w.Stages {
		st := StageAssessment{Stage: s.Stage, Status: s.Status, Reasons: reasonsOrEmpty(s.Reasons), Expected: s.Expected, Current: s.Current,
			Outstanding: s.Outstanding, OldestDueAgeSecs: s.OldestDueAgeSecs, LastSuccess: fromInt(s.LastSuccess), Outcomes: s.Outcomes,
			ObservedAt: fromInt(s.ObservedAt), Crossings: s.Crossings}
		if st.Outstanding == nil {
			st.Outstanding = map[Reason]uint64{}
		}
		if st.Outcomes == nil {
			st.Outcomes = map[Outcome]uint64{}
		}
		if len(s.DueUnits) > 0 {
			st.DueUnits = map[uint64]clock.Millis{}
			for k, v := range s.DueUnits {
				st.DueUnits[k] = clock.Millis(v)
			}
		}
		out.Stages = append(out.Stages, st)
	}
	p := w.Platform
	out.Platform = PlatformAssessment{Status: p.Status, Reasons: reasonsOrEmpty(p.Reasons), Dependencies: []DependencyCheck{}, OldestDueAgeSecs: p.OldestDueAgeSecs,
		LastESISuccess: fromInt(p.LastESISuccess), ObservedAt: fromInt(p.ObservedAt)}
	for _, d := range p.Dependencies {
		out.Platform.Dependencies = append(out.Platform.Dependencies, DependencyCheck{Dependency: d.Dependency, Available: d.Available, Required: d.Required})
	}
	*a = out
	return nil
}
