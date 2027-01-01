package pgstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var _ application.ProfitStore = (*Store)(nil)

// profitUpdate runs one write. It keeps ErrProfitLimit, which the module's answer would hide as
// "unavailable"; every other error is answered as elsewhere in the store.
func (s *Store) profitUpdate(ctx context.Context, fn func(ctx context.Context, tx *pg.Tx) error) error {
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: maxAttempts}, fn)
	if errors.Is(err, application.ErrProfitLimit) {
		return err
	}
	return answer(err)
}

func (s *Store) profitRead(ctx context.Context, fn func(ctx context.Context, tx *pg.Tx) error) error {
	return answer(s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: maxAttempts}, fn))
}

// optHundredths is an optional figure as the nullable column that holds it.
func optHundredths(o money.Opt[money.Amount]) *int64 {
	a, ok := o.Get()
	if !ok {
		return nil
	}
	h := a.Hundredths()
	return &h
}

func optAmount(col *int64) (money.Opt[money.Amount], error) {
	if col == nil {
		return money.Unknown[money.Amount](), nil
	}
	a, err := money.NewAmount(*col)
	if err != nil {
		return money.Unknown[money.Amount](), err
	}
	return money.Known(a), nil
}

// ---- settings

// ProfitWorkspaces lists the workspaces whose settings name at least one hub, in workspace order.
func (s *Store) ProfitWorkspaces(ctx context.Context) ([]id.Workspace, error) {
	var out []id.Workspace
	err := s.profitRead(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, profitWorkspaces)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			ws, err := id.ParseWorkspace(raw)
			if err != nil {
				return err
			}
			out = append(out, ws)
		}
		return rows.Err()
	})
	return out, err
}

// ProfitSettings reads the settings, or the defaults at version 0 when none are stored.
func (s *Store) ProfitSettings(ctx context.Context, ws id.Workspace) (application.ProfitSettings, error) {
	out := application.DefaultProfitSettings()
	err := s.profitRead(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = application.DefaultProfitSettings()
		var (
			objective, basis            string
			runs, version               int64
			hubs                        []int64
			valuation, character, place *int64
			kind, profile               *string
			margin, exposure            *int64
			fee                         *int64
		)
		err := tx.QueryRow(ctx, getProfitSettings, ws.String()).Scan(&objective, &basis, &runs, &hubs, &valuation, &kind,
			&character, &place, &profile, &margin, &exposure, &version, &fee)
		if errors.Is(err, pg.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out.Objective, out.Basis = application.ProfitObjective(objective), application.PriceBasis(basis)
		if !out.Objective.Valid() || !out.Basis.Valid() {
			return fmt.Errorf("profit settings hold objective %q and basis %q", objective, basis)
		}
		if out.BatchRuns, err = u64(runs); err != nil {
			return err
		}
		if out.Version, err = u64(version); err != nil {
			return err
		}
		out.Hubs = nil
		for _, h := range hubs {
			v, err := u64(h)
			if err != nil {
				return err
			}
			out.Hubs = append(out.Hubs, v)
		}
		if valuation != nil {
			if out.ValuationHub, err = u64(*valuation); err != nil {
				return err
			}
		}
		if kind != nil && place != nil {
			if out.BuildSource, err = sourceOf(*kind, character); err != nil {
				return err
			}
			if out.BuildLocation, err = u64(*place); err != nil {
				return err
			}
			out.HasBuild = true
		}
		if profile != nil {
			out.FacilityProfile = *profile
		}
		if margin != nil {
			v, err := u64(*margin)
			if err != nil {
				return err
			}
			out.MinMarginBP = &v
		}
		if exposure != nil {
			p, err := money.NewPrice(*exposure)
			if err != nil {
				return err
			}
			out.ExposureCap = &p
		}
		if fee != nil {
			if out.FeeCharacter, err = id.CharacterFromDB(*fee); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// PutProfitSettings replaces the settings when the stored version is the one given, 0 meaning none
// stored, and returns the new version. The workspace row is locked first, so two saves from one
// version are decided one after the other and the second is a conflict.
func (s *Store) PutProfitSettings(ctx context.Context, ws id.Workspace, set application.ProfitSettings, version uint64, now clock.Millis) (uint64, error) {
	want, err := i64(version)
	if err != nil {
		return 0, answer(err)
	}
	hubs := make([]int64, len(set.Hubs))
	for i, h := range set.Hubs {
		if hubs[i], err = i64(h); err != nil {
			return 0, answer(err)
		}
	}
	var valuation *int64
	if len(set.Hubs) > 0 {
		v, err := i64(set.ValuationHub)
		if err != nil {
			return 0, answer(err)
		}
		valuation = &v
	}
	var kind *string
	var character, place *int64
	if set.HasBuild {
		k, c, err := sourceColumns(set.BuildSource)
		if err != nil {
			return 0, answer(err)
		}
		p, err := i64(set.BuildLocation)
		if err != nil {
			return 0, answer(err)
		}
		kind, character, place = &k, c, &p
	}
	var profile *string
	if set.FacilityProfile != "" {
		profile = &set.FacilityProfile
	}
	var margin, exposure *int64
	if set.MinMarginBP != nil {
		v, err := i64(*set.MinMarginBP)
		if err != nil {
			return 0, answer(err)
		}
		margin = &v
	}
	if set.ExposureCap != nil {
		v := set.ExposureCap.Hundredths()
		exposure = &v
	}
	var feeCharacter *int64
	if set.FeeCharacter != (id.Character{}) {
		v, err := set.FeeCharacter.ToDB()
		if err != nil {
			return 0, answer(err)
		}
		feeCharacter = &v
	}
	var saved uint64
	err = s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockWs(ctx, tx, ws); err != nil {
			return err
		}
		var stored int64
		switch err := tx.QueryRow(ctx, profitSettingsVersion, ws.String()).Scan(&stored); {
		case errors.Is(err, pg.ErrNoRows):
			stored = 0
		case err != nil:
			return err
		}
		if stored != want {
			return application.ErrConflict
		}
		args := []any{ws.String(), string(set.Objective), string(set.Basis), int64(set.BatchRuns), hubs, valuation, kind, character,
			place, profile, margin, exposure, int64(now), feeCharacter}
		if stored == 0 {
			if _, err := tx.Exec(ctx, insertProfitSettings, args...); err != nil {
				return err
			}
		} else if n, err := tx.Exec(ctx, updateProfitSettings, append(args, want)...); err != nil {
			return err
		} else if n != 1 {
			return application.ErrConflict
		}
		saved = version + 1
		return nil
	})
	return saved, err
}

// ---- watchlist, hidden blueprints and dismissals share one shape: a set per workspace with a cap
// that is checked under the workspace lock, so concurrent adds cannot pass it.

// admit takes the workspace lock and says whether the member may be written: it may when it is
// already in the set or when the set has room. It answers ErrProfitLimit otherwise.
func admit(ctx context.Context, tx *pg.Tx, ws id.Workspace, count pg.Stmt, member int64, max int64) error {
	if err := lockWs(ctx, tx, ws); err != nil {
		return err
	}
	var total, present int64
	if err := tx.QueryRow(ctx, count, ws.String(), member).Scan(&total, &present); err != nil {
		return err
	}
	if present == 0 && total >= max {
		return application.ErrProfitLimit
	}
	return nil
}

// ProfitWatch lists the watchlist in the order items were added.
func (s *Store) ProfitWatch(ctx context.Context, ws id.Workspace) ([]application.ProfitWatchItem, error) {
	var out []application.ProfitWatchItem
	err := s.profitRead(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, listProfitWatch, ws.String())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var product, me, te, added int64
			if err := rows.Scan(&product, &me, &te, &added); err != nil {
				return err
			}
			t, err := typeOf(product)
			if err != nil {
				return err
			}
			if me < 0 || me > application.MaxAssumedME || te < 0 || te > application.MaxAssumedTE {
				return fmt.Errorf("watchlist holds ME %d and TE %d", me, te)
			}
			out = append(out, application.ProfitWatchItem{Product: t, AssumedME: uint8(me), AssumedTE: uint8(te), AddedAt: clock.Millis(added)})
		}
		return rows.Err()
	})
	return out, err
}

// PutProfitWatch adds an item, or changes the assumed ME and TE of one already listed, which keeps
// its place in the order. A full list refuses a new product with ErrProfitLimit.
func (s *Store) PutProfitWatch(ctx context.Context, ws id.Workspace, item application.ProfitWatchItem, now clock.Millis) error {
	return s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := admit(ctx, tx, ws, countProfitWatch, int64(item.Product), application.MaxProfitWatch); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, upsertProfitWatch, ws.String(), int64(item.Product), int64(item.AssumedME), int64(item.AssumedTE), int64(now))
		return err
	})
}

// RemoveProfitWatch removes an item; one that is not listed is not an error.
func (s *Store) RemoveProfitWatch(ctx context.Context, ws id.Workspace, product id.Type) error {
	return s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		_, err := tx.Exec(ctx, deleteProfitWatch, ws.String(), int64(product))
		return err
	})
}

// ProfitHidden lists the hidden blueprint types in ascending order.
func (s *Store) ProfitHidden(ctx context.Context, ws id.Workspace) ([]id.Type, error) {
	var out []id.Type
	err := s.profitRead(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, listProfitHidden, ws.String())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw int64
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			t, err := typeOf(raw)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// HideBlueprint hides a blueprint type; hiding one already hidden changes nothing.
func (s *Store) HideBlueprint(ctx context.Context, ws id.Workspace, blueprint id.Type, now clock.Millis) error {
	return s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := admit(ctx, tx, ws, countProfitHidden, int64(blueprint), application.MaxProfitHidden); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, insertProfitHidden, ws.String(), int64(blueprint), int64(now))
		return err
	})
}

// UnhideBlueprint shows a blueprint again; one that is not hidden is not an error.
func (s *Store) UnhideBlueprint(ctx context.Context, ws id.Workspace, blueprint id.Type) error {
	return s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		_, err := tx.Exec(ctx, deleteProfitHidden, ws.String(), int64(blueprint))
		return err
	})
}

// ProfitDismissals lists the dismissals by product.
func (s *Store) ProfitDismissals(ctx context.Context, ws id.Workspace) ([]application.ProfitDismissal, error) {
	var out []application.ProfitDismissal
	err := s.profitRead(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, listProfitDismissals, ws.String())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var product, at int64
			var fingerprint string
			var figure *int64
			if err := rows.Scan(&product, &fingerprint, &figure, &at); err != nil {
				return err
			}
			d := application.ProfitDismissal{Fingerprint: fingerprint, DismissedAt: clock.Millis(at)}
			if d.Product, err = typeOf(product); err != nil {
				return err
			}
			if d.Figure, err = optAmount(figure); err != nil {
				return err
			}
			out = append(out, d)
		}
		return rows.Err()
	})
	return out, err
}

// DismissProfit records a dismissal. Dismissing a product again replaces the earlier dismissal.
func (s *Store) DismissProfit(ctx context.Context, ws id.Workspace, d application.ProfitDismissal) error {
	return s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := admit(ctx, tx, ws, countProfitDismissals, int64(d.Product), application.MaxProfitDismissals); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, upsertProfitDismissal, ws.String(), int64(d.Product), d.Fingerprint, optHundredths(d.Figure), int64(d.DismissedAt))
		return err
	})
}

// RestoreProfit removes a dismissal; a product that is not dismissed is not an error.
func (s *Store) RestoreProfit(ctx context.Context, ws id.Workspace, product id.Type) error {
	return s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		_, err := tx.Exec(ctx, deleteProfitDismissal, ws.String(), int64(product))
		return err
	})
}

// ---- last seen

// ProfitSeen reads the last-seen rows of the products; a product never seen is absent.
func (s *Store) ProfitSeen(ctx context.Context, ws id.Workspace, products []id.Type) (map[id.Type]application.ProfitSeen, error) {
	out := map[id.Type]application.ProfitSeen{}
	if len(products) == 0 {
		return out, nil
	}
	raw := make([]int64, len(products))
	for i, p := range products {
		raw[i] = int64(p)
	}
	err := s.profitRead(ctx, func(ctx context.Context, tx *pg.Tx) error {
		out = map[id.Type]application.ProfitSeen{}
		rows, err := tx.Query(ctx, listProfitSeen, ws.String(), raw)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var product, observed, seen int64
			var invested, gross, fees, profit, perHour *int64
			if err := rows.Scan(&product, &invested, &gross, &fees, &profit, &perHour, &observed, &seen); err != nil {
				return err
			}
			row := application.ProfitSeen{ObservedAt: clock.Millis(observed), SeenAt: clock.Millis(seen)}
			if row.Product, err = typeOf(product); err != nil {
				return err
			}
			for _, f := range []struct {
				col *int64
				to  *money.Opt[money.Amount]
			}{{invested, &row.Invested}, {gross, &row.Gross}, {fees, &row.Fees}, {profit, &row.Profit}, {perHour, &row.ProfitPerHour}} {
				if *f.to, err = optAmount(f.col); err != nil {
					return err
				}
			}
			out[row.Product] = row
		}
		return rows.Err()
	})
	return out, err
}

// RecordProfitSeen replaces the last-seen row of a product. A workspace keeps at most
// MaxProfitSeen rows: a new product beyond that replaces the row seen longest ago.
func (s *Store) RecordProfitSeen(ctx context.Context, ws id.Workspace, row application.ProfitSeen) error {
	return s.profitUpdate(ctx, func(ctx context.Context, tx *pg.Tx) error {
		err := admit(ctx, tx, ws, countProfitSeen, int64(row.Product), application.MaxProfitSeen)
		switch {
		case errors.Is(err, application.ErrProfitLimit):
			if _, err := tx.Exec(ctx, dropOldestProfitSeen, ws.String()); err != nil {
				return err
			}
		case err != nil:
			return err
		}
		_, err = tx.Exec(ctx, upsertProfitSeen, ws.String(), int64(row.Product), optHundredths(row.Invested), optHundredths(row.Gross),
			optHundredths(row.Fees), optHundredths(row.Profit), optHundredths(row.ProfitPerHour), int64(row.ObservedAt), int64(row.SeenAt))
		return err
	})
}
