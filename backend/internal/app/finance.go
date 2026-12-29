package app

import (
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/webauth"
	finesi "github.com/kaije5/eve-discord/backend/internal/modules/finance/adapters/esi"
	finpg "github.com/kaije5/eve-discord/backend/internal/modules/finance/adapters/pgstore"
	finweb "github.com/kaije5/eve-discord/backend/internal/modules/finance/adapters/web"
	finapp "github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	grantspg "github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/pgstore"
	grantsapp "github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/config"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// financeParts is the finance module as the composition root wires it. Like the Rust build it is
// always built, even when the module is off: the eraser and the purger must still clear its data
// when a workspace is erased or a wallet is disconnected. The wallet import (the grant offer, its
// source and its schedule) exists only while finance and its imports are both switched on, and the
// console routes only while finance is on.
type financeParts struct {
	svc    *finapp.Service
	wallet *finapp.WalletSync
	eraser *finapp.Eraser
	// importing is whether grants offers the wallet feature and runs its source.
	importing bool
	// serving is whether the console routes are mounted.
	serving bool
}

var (
	_ grantsapp.Source = (*finapp.WalletSync)(nil)
	_ grantsapp.Purger = (*finapp.WalletSync)(nil)
)

// newFinanceParts builds the finance services over the shared ESI client. It touches no network.
func newFinanceParts(db *pg.Pool, cfg *config.Config, opts Options, clk clock.Clock) (*financeParts, error) {
	client, err := opts.esiClient(cfg, clk)
	if err != nil {
		return nil, fmt.Errorf("finance: %w", err)
	}
	importing := cfg.Finance.Enabled && cfg.Finance.ImportsEnabled
	store := finpg.New(db, id.Random{})
	return &financeParts{
		svc:       finapp.NewService(store, clk, importing),
		wallet:    finapp.NewWalletSync(finesi.New(client), store, clk),
		eraser:    finapp.NewEraser(store),
		importing: importing,
		serving:   cfg.Finance.Enabled,
	}, nil
}

// syncPlan is the schedule a consent of the finance feature writes with its grant.
func (f *financeParts) syncPlan() grantspg.SyncPlan {
	if !f.importing {
		return nil
	}
	return grantspg.SyncPlan{f.wallet.Feature(): {{Source: f.wallet.Name(), Interval: f.wallet.Interval()}}}
}

// mounts are the console routes; none while finance is off, so they answer as unknown API paths.
func (f *financeParts) mounts(auth webauth.Authenticator) []httpserver.Mount {
	if !f.serving || auth == nil {
		return nil
	}
	return finweb.New(auth, f.svc).Mounts()
}
