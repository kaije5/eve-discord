package pgstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const (
	t0    = clock.Millis(1_800_000_000_000)
	jita  = uint64(60003760)
	amarr = uint64(60008494)
	trit  = id.Type(34)
	pye   = id.Type(35)
)

var (
	alice = id.NewCharacter(90000001)
	bob   = id.NewCharacter(90000002)
)

// rig is a migrated disposable database with the inventory store on it. raw is for setup and for
// counting rows; the store uses the pool.
type rig struct {
	t     *testing.T
	pool  *pg.Pool
	raw   *pgx.Conn
	store *pgstore.Store
}

func newRig(t *testing.T) *rig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 16, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &rig{t: t, pool: pool, raw: pgtest.Connect(t, db), store: pgstore.New(pool)}
}

func (r *rig) workspace() id.Workspace {
	r.t.Helper()
	ws, err := id.ParseWorkspace(id.Random{}.Hex())
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.raw.Exec(context.Background(), `INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES ($1, 1)`, ws.String()); err != nil {
		r.t.Fatal(err)
	}
	return ws
}

func (r *rig) count(table string, ws id.Workspace) int {
	r.t.Helper()
	var n int
	// table is one of the inventory tables named in this package's tests, never input.
	if err := r.raw.QueryRow(context.Background(), `SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, ws.String()).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func as(ws id.Workspace) authority.Actor { return authority.Mint(ws) }

func grp(loc uint64, typ id.Type, eligible uint64) domain.StockGroup {
	return domain.StockGroup{RootLocationID: loc, RootKind: domain.RootStation, TypeID: typ, Eligible: eligible}
}
