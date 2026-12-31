package memory_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/conformance"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/memory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

func TestSharedReservationScenarios(t *testing.T) {
	conformance.Run(t, conformance.Env{
		New: func(t *testing.T, workspaces ...id.Workspace) conformance.Backend {
			s := memory.New()
			for _, w := range workspaces {
				s.AddWorkspace(w)
			}
			return memBackend{s}
		},
		Load:     func(tb testing.TB, rel string, v any) { cases.Load(tb, rel, v) },
		RaceRuns: 200,
	})
}

type memBackend struct{ s *memory.Store }

func (m memBackend) Store() application.Store { return m.s }
func (m memBackend) Observe(ws id.Workspace, g inventory.GroupKey, eligible uint64, at clock.Millis) error {
	return m.s.Observe(ws, g, eligible, at)
}
func (m memBackend) SetFloor(ws id.Workspace, t id.Type, q uint64) error {
	return m.s.SetFloor(ws, t, q)
}

func TestSharedFreeByTypeScenarios(t *testing.T) {
	conformance.RunFreeByType(t, conformance.Env{
		New: func(t *testing.T, workspaces ...id.Workspace) conformance.Backend {
			s := memory.New()
			for _, w := range workspaces {
				s.AddWorkspace(w)
			}
			return memBackend{s}
		},
		Load: func(tb testing.TB, rel string, v any) { cases.Load(tb, rel, v) },
	})
}
