package pgstore

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var _ application.CandidateSource = (*Store)(nil)

var (
	// A copy is quantity -2; a copy with no runs left cannot build and is left out. Committed runs
	// are the runs of live plans on the plan-facing blueprint adopted from the observed item.
	// Served by industry_character_blueprints' primary key and industry_sde_recipes' key.
	ownedCandidates = pg.Static("industry.candidates.owned",
		`SELECT b.character_id, b.item_id, b.type_id, b.quantity, b.runs, b.me_level, b.te_level,
r.product_type_id, r.product_per_run, r.time_seconds,
COALESCE((SELECT SUM(p.runs) FROM industry_blueprints ib
JOIN industry_plans p ON p.blueprint_id = ib.blueprint_id
WHERE ib.workspace_id = b.workspace_id AND ib.source_character_id = b.character_id
AND ib.source_item_id = b.item_id AND p.state IN ('pending', 'reserved', 'installed')), 0)::bigint,
s.observed_at, s.synced_at
FROM industry_character_blueprints b
JOIN industry_sde_recipes r ON r.blueprint_type_id = b.type_id
LEFT JOIN industry_observation_state s ON s.workspace_id = b.workspace_id
AND s.character_id = b.character_id AND s.source = 'blueprints'
WHERE b.workspace_id = $1 AND (b.quantity <> -2 OR b.runs > 0)
ORDER BY b.type_id, b.character_id, b.item_id LIMIT $2`)
)

// OwnedCandidates implements application.CandidateSource. Blueprints, recipes and materials come
// from one read-only snapshot, so a sync running meanwhile cannot split a blueprint from its recipe.
func (s *Store) OwnedCandidates(ctx context.Context, ws id.Workspace, limit int) ([]application.OwnedRow, error) {
	var out []application.OwnedRow
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		out = nil
		rows, err := tx.Query(ctx, ownedCandidates, ws.String(), int64(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		var blueprints []int64
		seen := map[int64]bool{}
		for rows.Next() {
			var chr, item, typ, qty, runs, product, perRun, secs, committed int64
			var me, te int16
			var observed, synced *int64
			if err := rows.Scan(&chr, &item, &typ, &qty, &runs, &me, &te, &product, &perRun, &secs, &committed, &observed, &synced); err != nil {
				return err
			}
			row, err := ownedRow(chr, item, typ, qty, runs, me, te, product, perRun, secs, committed, observed, synced)
			if err != nil {
				return err
			}
			out = append(out, row)
			if !seen[typ] {
				seen[typ] = true
				blueprints = append(blueprints, typ)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if len(out) == 0 {
			return nil
		}
		mats, err := tx.Query(ctx, recipesMaterials, blueprints)
		if err != nil {
			return err
		}
		defer mats.Close()
		byBlueprint := map[id.Type][]industry.Material{}
		for mats.Next() {
			var bp, t, q int64
			if err := mats.Scan(&bp, &t, &q); err != nil {
				return err
			}
			bpt, err := typeID(bp)
			if err != nil {
				return err
			}
			tt, err := typeID(t)
			if err != nil {
				return err
			}
			qq, err := u64(q)
			if err != nil {
				return err
			}
			byBlueprint[bpt] = append(byBlueprint[bpt], industry.Material{Type: tt, Base: qq})
		}
		if err := mats.Err(); err != nil {
			return err
		}
		for i := range out {
			// Rows of one blueprint type share the slice; callers must not modify it in place.
			out[i].Materials = byBlueprint[out[i].BlueprintType]
		}
		return nil
	})
	if err != nil {
		return nil, unavailable(err)
	}
	return out, nil
}

func ownedRow(chr, item, typ, qty, runs int64, me, te int16, product, perRun, secs, committed int64, observed, synced *int64) (application.OwnedRow, error) {
	character, err := id.CharacterFromDB(chr)
	if err != nil {
		return application.OwnedRow{}, err
	}
	itemID, err := u64(item)
	if err != nil {
		return application.OwnedRow{}, err
	}
	bp, err := typeID(typ)
	if err != nil {
		return application.OwnedRow{}, err
	}
	prod, err := typeID(product)
	if err != nil {
		return application.OwnedRow{}, err
	}
	pr, err := u64(perRun)
	if err != nil {
		return application.OwnedRow{}, err
	}
	sec, err := u64(secs)
	if err != nil {
		return application.OwnedRow{}, err
	}
	com, err := u64(committed)
	if err != nil {
		return application.OwnedRow{}, err
	}
	row := application.OwnedRow{
		Character: character, ItemID: itemID, BlueprintType: bp, ProductType: prod, ProductPerRun: pr, BaseSeconds: sec,
		Kind: industry.Original, ME: uint8(me), TE: uint8(te), CommittedRuns: com,
	}
	if qty == -2 {
		left, err := u64(runs)
		if err != nil {
			return application.OwnedRow{}, err
		}
		row.Kind, row.RunsRemaining = industry.Copy, &left
	}
	if observed != nil {
		m := clock.Millis(*observed)
		row.ObservedAt = &m
	}
	if synced != nil {
		m := clock.Millis(*synced)
		row.SyncedAt = &m
	}
	return row, nil
}
