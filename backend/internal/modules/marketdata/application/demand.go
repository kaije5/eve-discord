package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

const maxHolderLen = 200

// Demand is who needs which market. A market is collected while at least one named holder holds
// it (ADR 0008, ADR 0021). Every call is idempotent: holding twice counts once, releasing an
// unknown holder does nothing, and holding another market moves the hold.
type Demand struct {
	store Subscriptions
	clk   clock.Clock
}

// NewDemand returns the demand service.
func NewDemand(store Subscriptions, clk clock.Clock) *Demand { return &Demand{store: store, clk: clk} }

func checkHolder(h string) error {
	if h == "" || len(h) > maxHolderLen {
		return fault.New(fault.Validation, "invalid holder key")
	}
	return nil
}

// Hold registers holder's interest in m.
func (d *Demand) Hold(ctx context.Context, holder string, m market.Market) error {
	if err := checkHolder(holder); err != nil {
		return err
	}
	_, err := d.store.Hold(ctx, holder, m, d.clk.Now())
	return err
}

// Release removes holder's interest.
func (d *Demand) Release(ctx context.Context, holder string) error {
	if err := checkHolder(holder); err != nil {
		return err
	}
	return d.store.Release(ctx, holder, d.clk.Now())
}

// ReplaceHolds sets every holder whose key starts with prefix. Holders outside the prefix are
// untouched, and a hold outside it is refused, so one module cannot rewrite another's.
func (d *Demand) ReplaceHolds(ctx context.Context, prefix string, holds []market.Hold) ([]string, error) {
	if prefix == "" {
		return nil, fault.New(fault.Validation, "an empty prefix would replace every holder")
	}
	for _, h := range holds {
		if err := checkHolder(h.Holder); err != nil {
			return nil, err
		}
		if len(h.Holder) < len(prefix) || h.Holder[:len(prefix)] != prefix {
			return nil, fault.New(fault.Validation, "holder key outside the replaced prefix")
		}
	}
	return d.store.ReplaceHolds(ctx, prefix, holds, d.clk.Now())
}

// Reconcile repairs the schedules from the stored demand; run it at every start.
func (d *Demand) Reconcile(ctx context.Context) (ReconcileReport, error) {
	return d.store.Reconcile(ctx, d.clk.Now())
}
