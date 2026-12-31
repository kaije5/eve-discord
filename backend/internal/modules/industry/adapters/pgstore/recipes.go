package pgstore

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var _ application.RecipeSource = (*Store)(nil)

var (
	// Served by industry_sde_recipes_product (migration 0046).
	recipesByProduct = pg.Static("industry.recipes.by_product",
		`SELECT blueprint_type_id, product_type_id, product_per_run, time_seconds
FROM industry_sde_recipes WHERE product_type_id = ANY($1::BIGINT[])
ORDER BY product_type_id, blueprint_type_id`)
	recipesMaterials = pg.Static("industry.recipes.materials",
		`SELECT blueprint_type_id, type_id, base_quantity FROM industry_sde_recipe_materials
WHERE blueprint_type_id = ANY($1::BIGINT[]) ORDER BY blueprint_type_id, type_id`)
	recipesOwned = pg.Static("industry.recipes.owned",
		`SELECT DISTINCT ON (blueprint_type_id) blueprint_type_id, me_level, te_level
FROM industry_blueprints WHERE workspace_id = $1 AND blueprint_type_id = ANY($2::BIGINT[])
AND (kind = 'original' OR runs_remaining > 0)
ORDER BY blueprint_type_id, me_level DESC, te_level DESC`)
)

// RecipesByProduct implements application.RecipeSource. Recipes and materials come from one
// read-only snapshot, so a recipe sync running meanwhile cannot split a recipe from its materials.
func (s *Store) RecipesByProduct(ctx context.Context, ws id.Workspace, products []id.Type) (map[id.Type][]application.ProductRecipe, error) {
	asked := make([]int64, len(products))
	for i, p := range products {
		asked[i] = int64(p)
	}
	var out map[id.Type][]application.ProductRecipe
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		out = map[id.Type][]application.ProductRecipe{}
		byBlueprint := map[id.Type]*application.ProductRecipe{}
		var blueprints []int64
		rows, err := tx.Query(ctx, recipesByProduct, asked)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var bp, prod, perRun, secs int64
			if err := rows.Scan(&bp, &prod, &perRun, &secs); err != nil {
				return err
			}
			bpt, err := typeID(bp)
			if err != nil {
				return err
			}
			pt, err := typeID(prod)
			if err != nil {
				return err
			}
			pr, err := u64(perRun)
			if err != nil {
				return err
			}
			ts, err := u64(secs)
			if err != nil {
				return err
			}
			out[pt] = append(out[pt], application.ProductRecipe{BlueprintType: bpt, ProductType: pt, ProductPerRun: pr, TimeSeconds: ts})
			blueprints = append(blueprints, bp)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		for _, list := range out {
			for i := range list {
				byBlueprint[list[i].BlueprintType] = &list[i]
			}
		}
		mats, err := tx.Query(ctx, recipesMaterials, blueprints)
		if err != nil {
			return err
		}
		defer mats.Close()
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
			r := byBlueprint[bpt]
			r.Materials = append(r.Materials, industry.Material{Type: tt, Base: qq})
		}
		if err := mats.Err(); err != nil {
			return err
		}
		mats.Close()
		owned, err := tx.Query(ctx, recipesOwned, ws.String(), blueprints)
		if err != nil {
			return err
		}
		defer owned.Close()
		for owned.Next() {
			var bp int64
			var me, te int16
			if err := owned.Scan(&bp, &me, &te); err != nil {
				return err
			}
			bpt, err := typeID(bp)
			if err != nil {
				return err
			}
			byBlueprint[bpt].Owned = &application.OwnedBlueprint{ME: uint8(me), TE: uint8(te)}
		}
		return owned.Err()
	})
	if err != nil {
		return nil, unavailable(err)
	}
	return out, nil
}
