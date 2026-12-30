package parity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Gap is one known difference between the Rust reference and the Go candidate that the harness
// tolerates while the owner decides what to do about it (contracts/parity/known-gaps.json). A gap
// is not an incidental field: it is behaviour the candidate lacks. Each gap names the scenario
// that shows it and the text its difference contains, and a test fails when the difference is
// gone, so a closed gap cannot stay in the list.
type Gap struct {
	ID       string `json:"id"`
	Summary  string `json:"summary"`
	Effect   string `json:"effect"`
	Scenario string `json:"scenario"`
	// NotDemonstrated, instead of Scenario and Shows, says why the harness cannot show the gap.
	NotDemonstrated string `json:"not_demonstrated,omitempty"`
	// Shows is text the difference contains when the gap is not tolerated.
	Shows string `json:"shows"`
	// Disposition is what the owner has to decide before cutover.
	Disposition string `json:"disposition"`
}

// Gaps is contracts/parity/known-gaps.json.
type Gaps struct {
	Notes string `json:"notes"`
	Gaps  []Gap  `json:"gaps"`
}

var (
	gapsOnce sync.Once
	gapsList Gaps
	gapsErr  error
)

// LoadGaps reads the reviewed list.
func LoadGaps() (Gaps, error) {
	gapsOnce.Do(func() {
		raw, err := os.ReadFile(filepath.Join(repoRoot(), "contracts", "parity", "known-gaps.json"))
		if err != nil {
			gapsErr = err
			return
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		gapsErr = dec.Decode(&gapsList)
	})
	return gapsList, gapsErr
}

// gapOpen reports whether the named gap is tolerated in this run: it is listed and the run is not
// the strict one (PARITY_STRICT_GAPS=1), which shows the difference instead of hiding it.
func gapOpen(id string) bool {
	if os.Getenv("PARITY_STRICT_GAPS") == "1" {
		return false
	}
	g, err := LoadGaps()
	if err != nil {
		panic(fmt.Sprintf("parity: known-gaps.json: %v", err))
	}
	for _, x := range g.Gaps {
		if x.ID == id {
			return true
		}
	}
	panic(fmt.Sprintf("parity: gap %q is not listed in known-gaps.json", id))
}
