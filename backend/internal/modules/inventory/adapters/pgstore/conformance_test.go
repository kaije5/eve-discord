package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/conformance"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// backend adapts the PostgreSQL store to the shared stock scenarios. Observing a character's group
// recommits that character's snapshot at the given time, as a sync would; observing a manual group
// writes the manual entry at that time.
type backend struct{ r *rig }

func (b backend) Store() application.Store { return b.r.store }

func (b backend) Observe(ws id.Workspace, g inventory.GroupKey, eligible uint64, at clock.Millis) error {
	ctx := context.Background()
	if g.Source.IsManual() {
		_, err := b.r.raw.Exec(ctx, `INSERT INTO inventory_manual_stock (stock_id, workspace_id, location_id, type_id, quantity, author, created_at, updated_at, version)
VALUES ($1, $2, $3, $4, $5, 'test', $6, $6, 1)
ON CONFLICT (workspace_id, location_id, type_id) DO UPDATE SET quantity = excluded.quantity, updated_at = excluded.updated_at, version = inventory_manual_stock.version + 1`,
			id.Random{}.Hex(), ws.String(), int64(g.LocationID), int64(g.TypeID), int64(eligible), int64(at))
		return err
	}
	ch, _ := g.Source.Character()
	stock, err := b.r.store.Overview(ctx, ws)
	if err != nil {
		return err
	}
	var groups []domain.StockGroup
	replaced := false
	for _, cg := range stock.Current {
		if cg.Character != ch {
			continue
		}
		if cg.Group.RootLocationID == g.LocationID && cg.Group.TypeID == g.TypeID {
			cg.Group.Eligible, replaced = eligible, true
		}
		groups = append(groups, cg.Group)
	}
	if !replaced {
		groups = append(groups, grp(g.LocationID, g.TypeID, eligible))
	}
	return b.r.store.Commit(ctx, application.SnapshotCommit{Workspace: ws, Character: ch, Now: at, Groups: groups})
}

func (b backend) SetFloor(ws id.Workspace, t id.Type, q uint64) error {
	return b.r.store.SetFloor(context.Background(), ws, t, q, t0)
}

// TestSharedStockScenariosRunAgainstPostgreSQL is the G01 stock suite: the same file the in-memory
// store and the Rust reference pass, here against the real store.
func TestSharedStockScenariosRunAgainstPostgreSQL(t *testing.T) {
	r := newRig(t)
	conformance.Run(t, conformance.Env{
		New: func(t *testing.T, workspaces ...id.Workspace) conformance.Backend {
			for _, w := range workspaces {
				if _, err := r.raw.Exec(context.Background(), `INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES ($1, 1)`, w.String()); err != nil {
					t.Fatal(err)
				}
			}
			return backend{r}
		},
		Load:     func(tb testing.TB, rel string, v any) { cases.Load(tb, rel, v) },
		RaceRuns: 40,
	})
}

// TestFreeByTypeRunsAgainstPostgreSQL is the L03 T4 free-stock listing against the real store.
func TestFreeByTypeRunsAgainstPostgreSQL(t *testing.T) {
	r := newRig(t)
	conformance.RunFreeByType(t, conformance.Env{
		New: func(t *testing.T, workspaces ...id.Workspace) conformance.Backend {
			for _, w := range workspaces {
				if _, err := r.raw.Exec(context.Background(), `INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES ($1, 1)`, w.String()); err != nil {
					t.Fatal(err)
				}
			}
			return backend{r}
		},
		Load: func(tb testing.TB, rel string, v any) { cases.Load(tb, rel, v) },
	})
}
