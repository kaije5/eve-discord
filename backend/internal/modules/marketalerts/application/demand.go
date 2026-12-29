package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

// maxSyncRounds is enough for any realistic burst of concurrent changes to one alert.
const maxSyncRounds = 5

// DemandSync keeps each alert's market hold in step with its status. The alert row and the hold
// live in different transactions (the hold belongs to market data). Holds are idempotent and keyed
// per alert, so the sync reads the committed status, applies it and reads again: if the status
// changed meanwhile it applies the new one. Whoever finishes last has acted on a status read after
// its own action, so concurrent pause and resume converge. A crash between the alert commit and the
// hold is repaired by Reconcile at start.
type DemandSync struct {
	store  AlertStore
	demand Demand
}

// NewDemandSync returns the sync.
func NewDemandSync(store AlertStore, demand Demand) *DemandSync {
	return &DemandSync{store: store, demand: demand}
}

// Sync holds the alert's market while it is active and releases it otherwise.
func (d *DemandSync) Sync(ctx context.Context, alertID AlertID) error {
	var applied *bool
	for range maxSyncRounds {
		a, err := d.store.Get(ctx, alertID)
		if err != nil {
			return err
		}
		if a == nil {
			return nil
		}
		wanted := a.Status == Active
		if applied != nil && *applied == wanted {
			return nil
		}
		if wanted {
			err = d.demand.Hold(ctx, a.Holder(), a.Spec.Market)
		} else {
			err = d.demand.Release(ctx, a.Holder())
		}
		if err != nil {
			return err
		}
		applied = &wanted
	}
	return fault.Wrap(fault.TransientInfra, "alert is being changed by another operation", ErrContended)
}

// Reconcile makes this module's holds exactly the active alerts; run it at every start. It returns
// the alerts whose market is no longer valid, whose holds were skipped.
func (d *DemandSync) Reconcile(ctx context.Context) ([]AlertID, error) {
	active, err := d.store.AllActive(ctx)
	if err != nil {
		return nil, err
	}
	holds := make([]market.Hold, 0, len(active))
	for _, a := range active {
		holds = append(holds, market.Hold{Holder: a.Holder(), Market: a.Spec.Market})
	}
	skipped, err := d.demand.ReplaceHolds(ctx, HolderPrefix, holds)
	if err != nil {
		return nil, err
	}
	gone := make(map[string]bool, len(skipped))
	for _, s := range skipped {
		gone[s] = true
	}
	var out []AlertID
	for _, a := range active {
		if gone[a.Holder()] {
			out = append(out, a.ID)
		}
	}
	return out, nil
}
