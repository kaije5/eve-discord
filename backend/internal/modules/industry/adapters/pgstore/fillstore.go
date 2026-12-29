package pgstore

import (
	"context"
	"errors"
	"sort"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var _ application.FillStore = (*Store)(nil)

var (
	sdeStateLock = pg.Static("industry.sde.state_lock",
		`SELECT table_version FROM industry_sde_state WHERE id = 1 FOR UPDATE`)
	sdeDeleteRecipes = pg.Static("industry.sde.delete_recipes", `DELETE FROM industry_sde_recipes`)
	sdeInsertRecipes = pg.Static("industry.sde.insert_recipes",
		`INSERT INTO industry_sde_recipes (blueprint_type_id, product_type_id, product_per_run, time_seconds)
SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[], $3::BIGINT[], $4::BIGINT[])`)
	sdeInsertMaterials = pg.Static("industry.sde.insert_materials",
		`INSERT INTO industry_sde_recipe_materials (blueprint_type_id, type_id, base_quantity)
SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[], $3::BIGINT[])`)
	sdeUpsertState = pg.Static("industry.sde.upsert_state",
		`INSERT INTO industry_sde_state (id, release_id, table_version, loaded_at, checked_at)
VALUES (1, $1, $2, $3, $3)
ON CONFLICT (id) DO UPDATE SET release_id = EXCLUDED.release_id,
table_version = EXCLUDED.table_version, loaded_at = EXCLUDED.loaded_at,
checked_at = EXCLUDED.checked_at`)
	sdeState = pg.Static("industry.sde.state",
		`SELECT release_id, table_version, loaded_at, checked_at FROM industry_sde_state WHERE id = 1`)
	sdeConfirm = pg.Static("industry.sde.confirm",
		`UPDATE industry_sde_state SET checked_at = GREATEST(checked_at, $2)
WHERE id = 1 AND table_version = $1`)
	sdeRelease = pg.Static("industry.sde.release",
		`SELECT release_id FROM industry_sde_state WHERE id = 1`)
	sdeRecipeHead = pg.Static("industry.sde.recipe_head",
		`SELECT product_type_id, product_per_run, time_seconds FROM industry_sde_recipes
WHERE blueprint_type_id = $1`)
	sdeRecipeMaterials = pg.Static("industry.sde.recipe_materials",
		`SELECT type_id, base_quantity FROM industry_sde_recipe_materials
WHERE blueprint_type_id = $1 ORDER BY type_id`)

	costDeleteIndices = pg.Static("industry.cost.delete_indices", `DELETE FROM industry_cost_indices`)
	costDeletePrices  = pg.Static("industry.cost.delete_prices", `DELETE FROM industry_adjusted_prices`)
	costInsertIndices = pg.Static("industry.cost.insert_indices",
		`INSERT INTO industry_cost_indices (system_id, manufacturing_ppb)
SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[])`)
	costInsertPrices = pg.Static("industry.cost.insert_prices",
		`INSERT INTO industry_adjusted_prices (type_id, adjusted_hundredths)
SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[])`)
	costUpsertState = pg.Static("industry.cost.upsert_state",
		`INSERT INTO industry_cost_state (id, indices_observed_at, prices_observed_at, loaded_at)
VALUES (1, $1, $2, $3)
ON CONFLICT (id) DO UPDATE SET indices_observed_at = EXCLUDED.indices_observed_at,
prices_observed_at = EXCLUDED.prices_observed_at, loaded_at = EXCLUDED.loaded_at`)
	costState = pg.Static("industry.cost.state",
		`SELECT indices_observed_at, prices_observed_at, loaded_at FROM industry_cost_state WHERE id = 1`)
	costIndex = pg.Static("industry.cost.index",
		`SELECT manufacturing_ppb FROM industry_cost_indices WHERE system_id = $1`)
	costPrices = pg.Static("industry.cost.prices",
		`SELECT type_id, adjusted_hundredths FROM industry_adjusted_prices
WHERE type_id = ANY($1::BIGINT[])`)

	obsRecordState = pg.Static("industry.obs.record_state",
		`INSERT INTO industry_observation_state
(workspace_id, character_id, source, observed_at, synced_at, row_count)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (workspace_id, character_id, source) DO UPDATE SET
observed_at = EXCLUDED.observed_at, synced_at = EXCLUDED.synced_at,
row_count = EXCLUDED.row_count`)
	obsState = pg.Static("industry.obs.state",
		`SELECT observed_at, synced_at, row_count FROM industry_observation_state
WHERE workspace_id = $1 AND character_id = $2 AND source = $3`)
	obsDeleteState = pg.Static("industry.obs.delete_state",
		`DELETE FROM industry_observation_state
WHERE workspace_id = $1 AND character_id = $2 AND source = $3`)

	bpDelete = pg.Static("industry.obs.delete_blueprints",
		`DELETE FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2`)
	bpInsert = pg.Static("industry.obs.insert_blueprints",
		`INSERT INTO industry_character_blueprints (workspace_id, character_id, item_id, type_id,
location_id, location_flag, quantity, runs, me_level, te_level)
SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::BIGINT[], $5::BIGINT[], $6::TEXT[], $7::BIGINT[],
$8::BIGINT[], $9::SMALLINT[], $10::SMALLINT[])`)
	bpSelect = pg.Static("industry.obs.blueprints",
		`SELECT item_id, type_id, location_id, location_flag, quantity, runs, me_level, te_level
FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2 ORDER BY item_id`)

	jobDelete = pg.Static("industry.obs.delete_jobs",
		`DELETE FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2`)
	jobInsert = pg.Static("industry.obs.insert_jobs",
		`INSERT INTO industry_character_jobs (workspace_id, character_id, job_id, activity_id,
blueprint_item_id, blueprint_type_id, product_type_id, runs, facility_id, status, starts_at, ends_at)
SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::BIGINT[], $5::BIGINT[], $6::BIGINT[], $7::BIGINT[],
$8::BIGINT[], $9::BIGINT[], $10::TEXT[], $11::BIGINT[], $12::BIGINT[])`)
	jobSelect = pg.Static("industry.obs.jobs",
		`SELECT job_id, activity_id, blueprint_item_id, blueprint_type_id, product_type_id,
runs, facility_id, status, starts_at, ends_at
FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2 ORDER BY job_id`)

	skillDelete = pg.Static("industry.obs.delete_skills",
		`DELETE FROM industry_character_skills WHERE workspace_id = $1 AND character_id = $2`)
	skillInsert = pg.Static("industry.obs.insert_skills",
		`INSERT INTO industry_character_skills (workspace_id, character_id, skill_id, level)
SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::SMALLINT[])`)
	skillSelect = pg.Static("industry.obs.skills",
		`SELECT skill_id, level FROM industry_character_skills
WHERE workspace_id = $1 AND character_id = $2 ORDER BY skill_id`)

	standingDelete = pg.Static("industry.obs.delete_standings",
		`DELETE FROM industry_character_standings WHERE workspace_id = $1 AND character_id = $2`)
	standingInsert = pg.Static("industry.obs.insert_standings",
		`INSERT INTO industry_character_standings (workspace_id, character_id, from_id, from_type,
standing_milli)
SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::TEXT[], $5::BIGINT[])`)
	standingSelect = pg.Static("industry.obs.standings",
		`SELECT from_id, from_type, standing_milli FROM industry_character_standings
WHERE workspace_id = $1 AND character_id = $2 ORDER BY from_id`)

	profileExists = pg.Static("industry.profiles.exists",
		`SELECT 1::BIGINT FROM industry_facility_profiles WHERE workspace_id = $1 AND name = $2`)
	profileCount = pg.Static("industry.profiles.count",
		`SELECT COUNT(*) FROM industry_facility_profiles WHERE workspace_id = $1`)
	profileUpsert = pg.Static("industry.profiles.upsert",
		`INSERT INTO industry_facility_profiles (workspace_id, name, system_id, facility_tax_bp,
job_cost_bonus_bp, surcharge_bp, material_modifiers_bp, time_modifiers_bp, is_npc_station)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (workspace_id, name) DO UPDATE SET system_id = EXCLUDED.system_id,
facility_tax_bp = EXCLUDED.facility_tax_bp, job_cost_bonus_bp = EXCLUDED.job_cost_bonus_bp,
surcharge_bp = EXCLUDED.surcharge_bp, material_modifiers_bp = EXCLUDED.material_modifiers_bp,
time_modifiers_bp = EXCLUDED.time_modifiers_bp, is_npc_station = EXCLUDED.is_npc_station`)
	profileList = pg.Static("industry.profiles.list",
		`SELECT name, system_id, facility_tax_bp, job_cost_bonus_bp, surcharge_bp,
material_modifiers_bp, time_modifiers_bp, is_npc_station
FROM industry_facility_profiles WHERE workspace_id = $1 ORDER BY name`)
	profileByName = pg.Static("industry.profiles.by_name",
		`SELECT name, system_id, facility_tax_bp, job_cost_bonus_bp, surcharge_bp,
material_modifiers_bp, time_modifiers_bp, is_npc_station
FROM industry_facility_profiles WHERE workspace_id = $1 AND name = $2`)

	adoptExisting = pg.Static("industry.adopt.existing",
		`SELECT blueprint_id FROM industry_blueprints
WHERE workspace_id = $1 AND source_character_id = $2 AND source_item_id = $3 FOR UPDATE`)
	adoptLive = pg.Static("industry.adopt.live_plan",
		`SELECT 1::BIGINT FROM industry_plans
WHERE blueprint_id = $1 AND state IN ('pending', 'reserved', 'installed') LIMIT 1`)
	adoptUpdate = pg.Static("industry.adopt.update",
		`UPDATE industry_blueprints SET blueprint_type_id = $2, product_type_id = $3,
product_per_run = $4, kind = $5, runs_remaining = $6, me_level = $7, te_level = $8,
owner_character_id = $9, recipe_version = $10, updated_at = $11
WHERE blueprint_id = $1`)
	adoptClearMaterials = pg.Static("industry.adopt.clear_materials",
		`DELETE FROM industry_recipe_materials WHERE blueprint_id = $1`)
	adoptInsert = pg.Static("industry.adopt.insert",
		`INSERT INTO industry_blueprints (blueprint_id, workspace_id, blueprint_type_id,
product_type_id, product_per_run, kind, runs_remaining, me_level, te_level, owner_character_id,
recipe_version, created_at, updated_at, source_character_id, source_item_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12, $10, $13)`)
	adoptedItems = pg.Static("industry.adopt.items",
		`SELECT source_item_id FROM industry_blueprints
WHERE workspace_id = $1 AND source_character_id = $2 AND source_item_id IS NOT NULL`)
	liveAdopted = pg.Static("industry.adopt.live_plans",
		`SELECT p.plan_id, p.runs, b.source_character_id, b.source_item_id
FROM industry_plans p JOIN industry_blueprints b ON b.blueprint_id = p.blueprint_id
WHERE p.workspace_id = $1 AND p.state IN ('reserved', 'installed') AND b.source_item_id IS NOT NULL
ORDER BY p.created_at, p.plan_id`)

	claimedJobs = pg.Static("industry.claims.list",
		`SELECT job_id, plan_id FROM industry_job_claims WHERE workspace_id = $1 AND character_id = $2`)
	claimJob = pg.Static("industry.claims.claim",
		`WITH claim AS (
INSERT INTO industry_job_claims (workspace_id, character_id, job_id, plan_id)
VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING
RETURNING plan_id
)
SELECT plan_id FROM claim
UNION ALL
SELECT plan_id FROM industry_job_claims
WHERE workspace_id = $1 AND character_id = $2 AND job_id = $3
LIMIT 1`)
	releaseClaim = pg.Static("industry.claims.release",
		`DELETE FROM industry_job_claims WHERE plan_id = $1`)

	removeCancelInputs = pg.Static("industry.removal.settle_inputs",
		`UPDATE industry_plan_inputs SET settled = 1
WHERE workspace_id = $1 AND plan_id IN (
SELECT plan_id FROM industry_plans
WHERE workspace_id = $1 AND source_character_id = $2 AND state IN ('pending', 'reserved'))`)
	removeCancelPlans = pg.Static("industry.removal.cancel_plans",
		`UPDATE industry_plans SET state = 'cancelled', version = version + 1
WHERE workspace_id = $1 AND source_character_id = $2 AND state IN ('pending', 'reserved')`)
	removeOwner = pg.Static("industry.removal.drop_owner",
		`UPDATE industry_blueprints SET owner_character_id = NULL
WHERE workspace_id = $1 AND owner_character_id = $2`)
	removeSource = pg.Static("industry.removal.drop_source",
		`UPDATE industry_blueprints SET source_character_id = NULL, source_item_id = NULL
WHERE workspace_id = $1 AND source_character_id = $2`)
	removeStates = pg.Static("industry.removal.delete_states",
		`DELETE FROM industry_observation_state WHERE workspace_id = $1 AND character_id = $2`)

	eraseInputs     = pg.Static("industry.erase.plan_inputs", `DELETE FROM industry_plan_inputs WHERE workspace_id = $1`)
	erasePlans      = pg.Static("industry.erase.plans", `DELETE FROM industry_plans WHERE workspace_id = $1`)
	eraseMaterials  = pg.Static("industry.erase.recipe_materials", `DELETE FROM industry_recipe_materials WHERE workspace_id = $1`)
	eraseBlueprints = pg.Static("industry.erase.blueprints", `DELETE FROM industry_blueprints WHERE workspace_id = $1`)
	eraseObsBp      = pg.Static("industry.erase.character_blueprints", `DELETE FROM industry_character_blueprints WHERE workspace_id = $1`)
	eraseObsJobs    = pg.Static("industry.erase.character_jobs", `DELETE FROM industry_character_jobs WHERE workspace_id = $1`)
	eraseObsSkills  = pg.Static("industry.erase.character_skills", `DELETE FROM industry_character_skills WHERE workspace_id = $1`)
	eraseObsStand   = pg.Static("industry.erase.character_standings", `DELETE FROM industry_character_standings WHERE workspace_id = $1`)
	eraseObsState   = pg.Static("industry.erase.observation_state", `DELETE FROM industry_observation_state WHERE workspace_id = $1`)
	eraseProfiles   = pg.Static("industry.erase.facility_profiles", `DELETE FROM industry_facility_profiles WHERE workspace_id = $1`)
)

func optMillis(p *clock.Millis) *int64 {
	if p == nil {
		return nil
	}
	v := int64(*p)
	return &v
}

func readMillis(p *int64) *clock.Millis {
	if p == nil {
		return nil
	}
	v := clock.Millis(*p)
	return &v
}

// ---- SDE recipes ----

// ReplaceSDERecipes implements application.FillStore.
func (s *Store) ReplaceSDERecipes(ctx context.Context, release, tableVersion string, recipes []application.SDERecipe, now clock.Millis) (bool, error) {
	n := len(recipes)
	blueprint, product := make([]int64, 0, n), make([]int64, 0, n)
	perRun, seconds := make([]int64, 0, n), make([]int64, 0, n)
	mBP, mType, mQty := []int64{}, []int64{}, []int64{}
	for _, r := range recipes {
		pr, err := i64(r.ProductPerRun)
		if err != nil {
			return false, unavailable(err)
		}
		sec, err := i64(r.TimeSeconds)
		if err != nil {
			return false, unavailable(err)
		}
		blueprint = append(blueprint, int64(r.BlueprintType))
		product = append(product, int64(r.ProductType))
		perRun = append(perRun, pr)
		seconds = append(seconds, sec)
		sums := map[id.Type]uint64{}
		for _, m := range r.Materials {
			if v := sums[m.Type] + m.Base; v >= sums[m.Type] {
				sums[m.Type] = v
			} else {
				sums[m.Type] = ^uint64(0)
			}
		}
		types := make([]id.Type, 0, len(sums))
		for t := range sums {
			types = append(types, t)
		}
		sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })
		for _, t := range types {
			q, err := i64(sums[t])
			if err != nil {
				return false, unavailable(err)
			}
			mBP = append(mBP, int64(r.BlueprintType))
			mType = append(mType, int64(t))
			mQty = append(mQty, q)
		}
	}
	replaced := false
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		replaced = false
		var current string
		err := tx.QueryRow(ctx, sdeStateLock).Scan(&current)
		if err != nil && !errors.Is(err, pg.ErrNoRows) {
			return err
		}
		if err == nil && current == tableVersion {
			return nil
		}
		if _, err := tx.Exec(ctx, sdeDeleteRecipes); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, sdeInsertRecipes, blueprint, product, perRun, seconds); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, sdeInsertMaterials, mBP, mType, mQty); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, sdeUpsertState, release, tableVersion, int64(now)); err != nil {
			return err
		}
		replaced = true
		return nil
	})
	if err != nil {
		return false, unavailable(err)
	}
	return replaced, nil
}

// SDEState implements application.FillStore.
func (s *Store) SDEState(ctx context.Context) (application.SDEState, bool, error) {
	var st application.SDEState
	var loaded, checked int64
	err := s.db.QueryRow(ctx, sdeState).Scan(&st.ReleaseID, &st.TableVersion, &loaded, &checked)
	if errors.Is(err, pg.ErrNoRows) {
		return application.SDEState{}, false, nil
	}
	if err != nil {
		return application.SDEState{}, false, unavailable(err)
	}
	st.LoadedAt, st.CheckedAt = clock.Millis(loaded), clock.Millis(checked)
	return st, true, nil
}

// ConfirmSDEVersion implements application.FillStore.
func (s *Store) ConfirmSDEVersion(ctx context.Context, tableVersion string, now clock.Millis) error {
	_, err := s.db.Exec(ctx, sdeConfirm, tableVersion, int64(now))
	return unavailable(err)
}

// SDERecipe implements application.FillStore. Header, materials and release come from one
// snapshot, so a refresh that commits meanwhile cannot mix them.
func (s *Store) SDERecipe(ctx context.Context, blueprintType id.Type) (application.StoredRecipe, string, bool, error) {
	var out application.StoredRecipe
	var release string
	found := false
	err := s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		found = false
		out = application.StoredRecipe{BlueprintType: blueprintType}
		err := tx.QueryRow(ctx, sdeRelease).Scan(&release)
		if errors.Is(err, pg.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var product, perRun, secs int64
		err = tx.QueryRow(ctx, sdeRecipeHead, int64(blueprintType)).Scan(&product, &perRun, &secs)
		if errors.Is(err, pg.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		pt, err := typeID(product)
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
		out.ProductType, out.ProductPerRun, out.TimeSeconds = pt, pr, ts
		rows, err := tx.Query(ctx, sdeRecipeMaterials, int64(blueprintType))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t, q int64
			if err := rows.Scan(&t, &q); err != nil {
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
			out.Materials = append(out.Materials, industry.Material{Type: tt, Base: qq})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return application.StoredRecipe{}, "", false, unavailable(err)
	}
	if !found {
		return application.StoredRecipe{}, "", false, nil
	}
	return out, release, true, nil
}

// ---- public cost data ----

// ReplaceCostData implements application.FillStore.
func (s *Store) ReplaceCostData(ctx context.Context, indices []application.CostIndex, prices []application.Price, indicesObservedAt, pricesObservedAt *clock.Millis, now clock.Millis) error {
	systems, ppb := make([]int64, 0, len(indices)), make([]int64, 0, len(indices))
	for _, c := range indices {
		v, err := i64(c.ManufacturingPPB)
		if err != nil {
			return unavailable(err)
		}
		systems = append(systems, int64(c.SystemID))
		ppb = append(ppb, v)
	}
	types, hundredths := make([]int64, 0, len(prices)), make([]*int64, 0, len(prices))
	for _, p := range prices {
		types = append(types, int64(p.Type))
		if p.Adjusted == nil {
			hundredths = append(hundredths, nil)
			continue
		}
		v, err := i64(*p.Adjusted)
		if err != nil {
			return unavailable(err)
		}
		hundredths = append(hundredths, &v)
	}
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		for _, st := range []pg.Stmt{costDeleteIndices, costDeletePrices} {
			if _, err := tx.Exec(ctx, st); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, costInsertIndices, systems, ppb); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, costInsertPrices, types, hundredths); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, costUpsertState, optMillis(indicesObservedAt), optMillis(pricesObservedAt), int64(now))
		return err
	})
	return unavailable(err)
}

// CostState implements application.FillStore.
func (s *Store) CostState(ctx context.Context) (application.CostState, bool, error) {
	var idx, pr *int64
	var loaded int64
	err := s.db.QueryRow(ctx, costState).Scan(&idx, &pr, &loaded)
	if errors.Is(err, pg.ErrNoRows) {
		return application.CostState{}, false, nil
	}
	if err != nil {
		return application.CostState{}, false, unavailable(err)
	}
	return application.CostState{IndicesObservedAt: readMillis(idx), PricesObservedAt: readMillis(pr), LoadedAt: clock.Millis(loaded)}, true, nil
}

// CostIndex implements application.FillStore.
func (s *Store) CostIndex(ctx context.Context, system uint32) (uint64, bool, error) {
	var v int64
	err := s.db.QueryRow(ctx, costIndex, int64(system)).Scan(&v)
	if errors.Is(err, pg.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, unavailable(err)
	}
	u, err := u64(v)
	if err != nil {
		return 0, false, unavailable(err)
	}
	return u, true, nil
}

// AdjustedPrices implements application.FillStore.
func (s *Store) AdjustedPrices(ctx context.Context, types []id.Type) (map[id.Type]*uint64, error) {
	ids := make([]int64, len(types))
	for i, t := range types {
		ids[i] = int64(t)
	}
	rows, err := s.db.Query(ctx, costPrices, ids)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	out := map[id.Type]*uint64{}
	for rows.Next() {
		var t int64
		var p *int64
		if err := rows.Scan(&t, &p); err != nil {
			return nil, unavailable(err)
		}
		tt, err := typeID(t)
		if err != nil {
			return nil, unavailable(err)
		}
		if p == nil {
			out[tt] = nil
			continue
		}
		v, err := u64(*p)
		if err != nil {
			return nil, unavailable(err)
		}
		out[tt] = &v
	}
	return out, unavailable(rows.Err())
}

// ---- observations ----

// recordState records when a list was observed and how many rows it holds, inside the replacing
// transaction.
func recordState(ctx context.Context, tx *pg.Tx, ws id.Workspace, ch int64, src application.ObsSource, observedAt *clock.Millis, now clock.Millis, rows int) error {
	_, err := tx.Exec(ctx, obsRecordState, ws.String(), ch, src.String(), optMillis(observedAt), int64(now), int64(rows))
	return err
}

// obsList is one list of a character's observations: checked first, then written inside a shared
// transaction.
type obsList interface {
	check() error
	write(ctx context.Context, tx *pg.Tx, ws id.Workspace, ch int64, now clock.Millis) error
}

type blueprintList application.Observed[application.BlueprintObs]

func (l blueprintList) check() error {
	if len(l.Rows) > application.MaxBlueprints {
		return industry.Invalid("too many blueprints to store")
	}
	for _, b := range l.Rows {
		if b.ME > 10 || b.TE > 20 {
			return industry.Invalid("a blueprint level is out of range")
		}
	}
	return nil
}

func (l blueprintList) write(ctx context.Context, tx *pg.Tx, ws id.Workspace, ch int64, now clock.Millis) error {
	n := len(l.Rows)
	item, kind, location := make([]int64, 0, n), make([]int64, 0, n), make([]int64, 0, n)
	flag, quantity, runs := make([]string, 0, n), make([]int64, 0, n), make([]int64, 0, n)
	me, te := make([]int16, 0, n), make([]int16, 0, n)
	for _, b := range l.Rows {
		it, err := i64(b.ItemID)
		if err != nil {
			return err
		}
		loc, err := i64(b.LocationID)
		if err != nil {
			return err
		}
		item, kind, location = append(item, it), append(kind, int64(b.Type)), append(location, loc)
		flag, quantity, runs = append(flag, b.LocationFlag), append(quantity, b.Quantity), append(runs, b.Runs)
		me, te = append(me, int16(b.ME)), append(te, int16(b.TE))
	}
	if _, err := tx.Exec(ctx, bpDelete, ws.String(), ch); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, bpInsert, ws.String(), ch, item, kind, location, flag, quantity, runs, me, te); err != nil {
		return err
	}
	return recordState(ctx, tx, ws, ch, application.ObsBlueprints, l.ObservedAt, now, n)
}

type jobList application.Observed[application.JobObs]

func (l jobList) check() error {
	if len(l.Rows) > application.MaxJobs {
		return industry.Invalid("too many jobs to store")
	}
	for _, j := range l.Rows {
		if j.Runs > domain.MaxJobRuns*100 {
			return industry.Invalid("a job run count is out of range")
		}
	}
	return nil
}

func (l jobList) write(ctx context.Context, tx *pg.Tx, ws id.Workspace, ch int64, now clock.Millis) error {
	n := len(l.Rows)
	job, activity, item := make([]int64, 0, n), make([]int64, 0, n), make([]int64, 0, n)
	bpType, product := make([]int64, 0, n), make([]*int64, 0, n)
	runs, facility := make([]int64, 0, n), make([]int64, 0, n)
	status, starts, ends := make([]string, 0, n), make([]int64, 0, n), make([]int64, 0, n)
	for _, j := range l.Rows {
		jid, err := i64(j.JobID)
		if err != nil {
			return err
		}
		bi, err := i64(j.BlueprintItemID)
		if err != nil {
			return err
		}
		r, err := i64(j.Runs)
		if err != nil {
			return err
		}
		f, err := i64(j.FacilityID)
		if err != nil {
			return err
		}
		var p *int64
		if j.ProductType != nil {
			v := int64(*j.ProductType)
			p = &v
		}
		job, activity, item = append(job, jid), append(activity, int64(j.ActivityID)), append(item, bi)
		bpType, product = append(bpType, int64(j.BlueprintType)), append(product, p)
		runs, facility = append(runs, r), append(facility, f)
		status, starts, ends = append(status, j.Status), append(starts, int64(j.Start)), append(ends, int64(j.End))
	}
	if _, err := tx.Exec(ctx, jobDelete, ws.String(), ch); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, jobInsert, ws.String(), ch, job, activity, item, bpType, product, runs, facility, status, starts, ends); err != nil {
		return err
	}
	return recordState(ctx, tx, ws, ch, application.ObsJobs, l.ObservedAt, now, n)
}

type skillList application.Observed[application.SkillObs]

func (l skillList) check() error {
	if len(l.Rows) > application.MaxSkills {
		return industry.Invalid("too many skills to store")
	}
	for _, k := range l.Rows {
		if k.Level > 5 {
			return industry.Invalid("a skill level is out of range")
		}
	}
	return nil
}

func (l skillList) write(ctx context.Context, tx *pg.Tx, ws id.Workspace, ch int64, now clock.Millis) error {
	ids, levels := make([]int64, 0, len(l.Rows)), make([]int16, 0, len(l.Rows))
	for _, k := range l.Rows {
		ids, levels = append(ids, int64(k.ID)), append(levels, int16(k.Level))
	}
	if _, err := tx.Exec(ctx, skillDelete, ws.String(), ch); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, skillInsert, ws.String(), ch, ids, levels); err != nil {
		return err
	}
	return recordState(ctx, tx, ws, ch, application.ObsSkills, l.ObservedAt, now, len(l.Rows))
}

type standingList application.Observed[application.StandingObs]

func (l standingList) check() error {
	if len(l.Rows) > application.MaxStandings {
		return industry.Invalid("too many standings to store")
	}
	for _, st := range l.Rows {
		if st.StandingMilli > 10_000 || st.StandingMilli < -10_000 {
			return industry.Invalid("a standing is out of range")
		}
	}
	return nil
}

func (l standingList) write(ctx context.Context, tx *pg.Tx, ws id.Workspace, ch int64, now clock.Millis) error {
	from, kind, milli := make([]int64, 0, len(l.Rows)), make([]string, 0, len(l.Rows)), make([]int64, 0, len(l.Rows))
	for _, st := range l.Rows {
		f, err := i64(st.FromID)
		if err != nil {
			return err
		}
		from, kind, milli = append(from, f), append(kind, st.FromType), append(milli, int64(st.StandingMilli))
	}
	if _, err := tx.Exec(ctx, standingDelete, ws.String(), ch); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, standingInsert, ws.String(), ch, from, kind, milli); err != nil {
		return err
	}
	return recordState(ctx, tx, ws, ch, application.ObsStandings, l.ObservedAt, now, len(l.Rows))
}

// replaceLists checks every list, then replaces them in one transaction under the workspace lock.
// A failed write keeps the previous lists.
func (s *Store) replaceLists(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, lists ...obsList) error {
	for _, l := range lists {
		if err := l.check(); err != nil {
			return err
		}
	}
	c, err := ch.ToDB()
	if err != nil {
		return unavailable(err)
	}
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		for _, l := range lists {
			if err := l.write(ctx, tx, ws, c, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceBlueprints implements application.FillStore.
func (s *Store) ReplaceBlueprints(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows application.Observed[application.BlueprintObs]) error {
	return s.replaceLists(ctx, ws, ch, now, blueprintList(rows))
}

// ReplaceJobs implements application.FillStore.
func (s *Store) ReplaceJobs(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows application.Observed[application.JobObs]) error {
	return s.replaceLists(ctx, ws, ch, now, jobList(rows))
}

// ReplaceSkills implements application.FillStore.
func (s *Store) ReplaceSkills(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows application.Observed[application.SkillObs]) error {
	return s.replaceLists(ctx, ws, ch, now, skillList(rows))
}

// ReplaceStandings implements application.FillStore.
func (s *Store) ReplaceStandings(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, rows application.Observed[application.StandingObs]) error {
	return s.replaceLists(ctx, ws, ch, now, standingList(rows))
}

// ReplaceIndustry implements application.FillStore.
func (s *Store) ReplaceIndustry(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, bp application.Observed[application.BlueprintObs], jobs application.Observed[application.JobObs]) error {
	return s.replaceLists(ctx, ws, ch, now, blueprintList(bp), jobList(jobs))
}

// ReplaceSkillsAndStandings implements application.FillStore.
func (s *Store) ReplaceSkillsAndStandings(ctx context.Context, ws id.Workspace, ch id.Character, now clock.Millis, skills application.Observed[application.SkillObs], standings application.Observed[application.StandingObs]) error {
	return s.replaceLists(ctx, ws, ch, now, skillList(skills), standingList(standings))
}

// ObservationState implements application.FillStore.
func (s *Store) ObservationState(ctx context.Context, ws id.Workspace, ch id.Character, src application.ObsSource) (application.ObsState, bool, error) {
	c, err := ch.ToDB()
	if err != nil {
		return application.ObsState{}, false, unavailable(err)
	}
	var observed *int64
	var synced, rows int64
	err = s.db.QueryRow(ctx, obsState, ws.String(), c, src.String()).Scan(&observed, &synced, &rows)
	if errors.Is(err, pg.ErrNoRows) {
		return application.ObsState{}, false, nil
	}
	if err != nil {
		return application.ObsState{}, false, unavailable(err)
	}
	n, err := u64(rows)
	if err != nil {
		return application.ObsState{}, false, unavailable(err)
	}
	return application.ObsState{ObservedAt: readMillis(observed), SyncedAt: clock.Millis(synced), Rows: n}, true, nil
}

// BlueprintsOf implements application.FillStore.
func (s *Store) BlueprintsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]application.BlueprintObs, error) {
	c, err := ch.ToDB()
	if err != nil {
		return nil, unavailable(err)
	}
	rows, err := s.db.Query(ctx, bpSelect, ws.String(), c)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var out []application.BlueprintObs
	for rows.Next() {
		var item, kind, loc, qty, runs int64
		var flag string
		var me, te int16
		if err := rows.Scan(&item, &kind, &loc, &flag, &qty, &runs, &me, &te); err != nil {
			return nil, unavailable(err)
		}
		it, err1 := u64(item)
		lo, err2 := u64(loc)
		t, err3 := typeID(kind)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, unavailable(err)
		}
		out = append(out, application.BlueprintObs{ItemID: it, Type: t, LocationID: lo, LocationFlag: flag,
			Quantity: qty, Runs: runs, ME: uint8(me), TE: uint8(te)})
	}
	return out, unavailable(rows.Err())
}

// JobsOf implements application.FillStore.
func (s *Store) JobsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]application.JobObs, error) {
	c, err := ch.ToDB()
	if err != nil {
		return nil, unavailable(err)
	}
	rows, err := s.db.Query(ctx, jobSelect, ws.String(), c)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var out []application.JobObs
	for rows.Next() {
		var job, activity, item, bpType, runs, facility, starts, ends int64
		var product *int64
		var status string
		if err := rows.Scan(&job, &activity, &item, &bpType, &product, &runs, &facility, &status, &starts, &ends); err != nil {
			return nil, unavailable(err)
		}
		j := application.JobObs{ActivityID: uint32(activity), Status: status, Start: clock.Millis(starts), End: clock.Millis(ends)}
		var errs [5]error
		j.JobID, errs[0] = u64(job)
		j.BlueprintItemID, errs[1] = u64(item)
		j.Runs, errs[2] = u64(runs)
		j.FacilityID, errs[3] = u64(facility)
		j.BlueprintType, errs[4] = typeID(bpType)
		if err := errors.Join(errs[:]...); err != nil {
			return nil, unavailable(err)
		}
		if product != nil {
			p, err := typeID(*product)
			if err != nil {
				return nil, unavailable(err)
			}
			j.ProductType = &p
		}
		out = append(out, j)
	}
	return out, unavailable(rows.Err())
}

// SkillsOf implements application.FillStore.
func (s *Store) SkillsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]application.SkillObs, bool, error) {
	if _, ok, err := s.ObservationState(ctx, ws, ch, application.ObsSkills); err != nil || !ok {
		return nil, false, err
	}
	c, err := ch.ToDB()
	if err != nil {
		return nil, false, unavailable(err)
	}
	rows, err := s.db.Query(ctx, skillSelect, ws.String(), c)
	if err != nil {
		return nil, false, unavailable(err)
	}
	defer rows.Close()
	out := []application.SkillObs{}
	for rows.Next() {
		var sk int64
		var lvl int16
		if err := rows.Scan(&sk, &lvl); err != nil {
			return nil, false, unavailable(err)
		}
		out = append(out, application.SkillObs{ID: uint32(sk), Level: uint8(lvl)})
	}
	if err := rows.Err(); err != nil {
		return nil, false, unavailable(err)
	}
	return out, true, nil
}

// StandingsOf implements application.FillStore.
func (s *Store) StandingsOf(ctx context.Context, ws id.Workspace, ch id.Character) ([]application.StandingObs, error) {
	c, err := ch.ToDB()
	if err != nil {
		return nil, unavailable(err)
	}
	rows, err := s.db.Query(ctx, standingSelect, ws.String(), c)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var out []application.StandingObs
	for rows.Next() {
		var from, milli int64
		var kind string
		if err := rows.Scan(&from, &kind, &milli); err != nil {
			return nil, unavailable(err)
		}
		f, err := u64(from)
		if err != nil {
			return nil, unavailable(err)
		}
		out = append(out, application.StandingObs{FromID: f, FromType: kind, StandingMilli: int32(milli)})
	}
	return out, unavailable(rows.Err())
}

// PurgeCharacterSources implements application.FillStore.
func (s *Store) PurgeCharacterSources(ctx context.Context, ws id.Workspace, ch id.Character, sources []application.ObsSource) (uint64, error) {
	c, err := ch.ToDB()
	if err != nil {
		return 0, unavailable(err)
	}
	var removed uint64
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		for _, src := range sources {
			var st pg.Stmt
			switch src {
			case application.ObsBlueprints:
				st = bpDelete
			case application.ObsJobs:
				st = jobDelete
			case application.ObsSkills:
				st = skillDelete
			case application.ObsStandings:
				st = standingDelete
			default:
				continue
			}
			n, err := tx.Exec(ctx, st, ws.String(), c)
			if err != nil {
				return err
			}
			removed += uint64(n)
			if _, err := tx.Exec(ctx, obsDeleteState, ws.String(), c, src.String()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, unavailable(err)
	}
	return removed, nil
}

// ---- facility profiles ----

// SaveProfile implements application.FillStore. The service has checked the values; the store
// checks the name and the per-workspace cap under the workspace lock.
func (s *Store) SaveProfile(ctx context.Context, ws id.Workspace, p industry.FacilityProfile) error {
	if n := utf8.RuneCountInString(p.Name); n < 1 || n > 80 {
		return industry.Invalid("a profile name is 1 to 80 characters")
	}
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		var one int64
		err := tx.QueryRow(ctx, profileExists, ws.String(), p.Name).Scan(&one)
		if errors.Is(err, pg.ErrNoRows) {
			var count int64
			if err := tx.QueryRow(ctx, profileCount, ws.String()).Scan(&count); err != nil {
				return err
			}
			if count >= application.MaxProfiles {
				return industry.Invalid("too many facility profiles")
			}
		} else if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, profileUpsert, ws.String(), p.Name, int64(p.SystemID), int64(p.FacilityTaxBP),
			int64(p.JobCostBonusBP), int64(p.SurchargeBP), modifiersText(p.MaterialModifiersBP),
			modifiersText(p.TimeModifiersBP), p.IsNPCStation)
		return err
	})
}

func scanProfile(row pg.Row) (industry.FacilityProfile, error) {
	var p industry.FacilityProfile
	var system, tax, bonus, surcharge int64
	var materials, times string
	if err := row.Scan(&p.Name, &system, &tax, &bonus, &surcharge, &materials, &times, &p.IsNPCStation); err != nil {
		return industry.FacilityProfile{}, err
	}
	p.SystemID, p.FacilityTaxBP, p.JobCostBonusBP, p.SurchargeBP = uint32(system), uint32(tax), uint32(bonus), uint32(surcharge)
	var err1, err2 error
	p.MaterialModifiersBP, err1 = modifiersParse(materials)
	p.TimeModifiersBP, err2 = modifiersParse(times)
	return p, errors.Join(err1, err2)
}

// Profiles implements application.FillStore.
func (s *Store) Profiles(ctx context.Context, ws id.Workspace) ([]industry.FacilityProfile, error) {
	rows, err := s.db.Query(ctx, profileList, ws.String())
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var out []industry.FacilityProfile
	for rows.Next() {
		p, err := scanProfile(rows)
		if err != nil {
			return nil, unavailable(err)
		}
		out = append(out, p)
	}
	return out, unavailable(rows.Err())
}

// Profile implements application.FillStore.
func (s *Store) Profile(ctx context.Context, ws id.Workspace, name string) (industry.FacilityProfile, bool, error) {
	p, err := scanProfile(s.db.QueryRow(ctx, profileByName, ws.String(), name))
	if errors.Is(err, pg.ErrNoRows) {
		return industry.FacilityProfile{}, false, nil
	}
	if err != nil {
		return industry.FacilityProfile{}, false, unavailable(err)
	}
	return p, true, nil
}

// ---- adoption ----

// AdoptBlueprintRow implements application.FillStore.
func (s *Store) AdoptBlueprintRow(ctx context.Context, ws id.Workspace, newID string, a application.Adoption, now clock.Millis) (string, error) {
	c, err := a.Character.ToDB()
	if err != nil {
		return "", unavailable(err)
	}
	item, err := i64(a.ItemID)
	if err != nil {
		return "", unavailable(err)
	}
	perRun, err := i64(a.ProductPerRun)
	if err != nil {
		return "", unavailable(err)
	}
	var runs *int64
	if a.RunsRemaining != nil {
		v, err := i64(*a.RunsRemaining)
		if err != nil {
			return "", unavailable(err)
		}
		runs = &v
	}
	mats := make([][2]int64, len(a.Materials))
	for i, m := range a.Materials {
		q, err := i64(m.Base)
		if err != nil {
			return "", unavailable(err)
		}
		mats[i] = [2]int64{int64(m.Type), q}
	}
	var out string
	err = s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		var existing string
		err := tx.QueryRow(ctx, adoptExisting, ws.String(), c, item).Scan(&existing)
		switch {
		case err == nil:
			var one int64
			live := tx.QueryRow(ctx, adoptLive, existing).Scan(&one)
			if live == nil {
				out = existing
				return nil
			}
			if !errors.Is(live, pg.ErrNoRows) {
				return live
			}
			if _, err := tx.Exec(ctx, adoptUpdate, existing, int64(a.BlueprintType), int64(a.ProductType), perRun,
				kindText(a.Kind), runs, int64(a.ME), int64(a.TE), c, a.RecipeVersion, int64(now)); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, adoptClearMaterials, existing); err != nil {
				return err
			}
			out = existing
		case errors.Is(err, pg.ErrNoRows):
			if _, err := tx.Exec(ctx, adoptInsert, newID, ws.String(), int64(a.BlueprintType), int64(a.ProductType), perRun,
				kindText(a.Kind), runs, int64(a.ME), int64(a.TE), c, a.RecipeVersion, int64(now), item); err != nil {
				return err
			}
			out = newID
		default:
			return err
		}
		for _, m := range mats {
			if _, err := tx.Exec(ctx, insertMaterial, out, ws.String(), m[0], m[1]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return out, nil
}

// AdoptedItems implements application.FillStore.
func (s *Store) AdoptedItems(ctx context.Context, ws id.Workspace, ch id.Character) (map[uint64]bool, error) {
	c, err := ch.ToDB()
	if err != nil {
		return nil, unavailable(err)
	}
	rows, err := s.db.Query(ctx, adoptedItems, ws.String(), c)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	out := map[uint64]bool{}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, unavailable(err)
		}
		u, err := u64(v)
		if err != nil {
			return nil, unavailable(err)
		}
		out[u] = true
	}
	return out, unavailable(rows.Err())
}

// LiveAdoptedPlans implements application.FillStore.
func (s *Store) LiveAdoptedPlans(ctx context.Context, ws id.Workspace) ([]application.LiveAdoptedPlan, error) {
	rows, err := s.db.Query(ctx, liveAdopted, ws.String())
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var out []application.LiveAdoptedPlan
	for rows.Next() {
		var plan string
		var runs, ch, item int64
		if err := rows.Scan(&plan, &runs, &ch, &item); err != nil {
			return nil, unavailable(err)
		}
		r, err1 := u64(runs)
		it, err2 := u64(item)
		c, err3 := id.CharacterFromDB(ch)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, unavailable(err)
		}
		out = append(out, application.LiveAdoptedPlan{PlanID: plan, Runs: r, Character: c, ItemID: it})
	}
	return out, unavailable(rows.Err())
}

// ClaimedJobs implements application.FillStore.
func (s *Store) ClaimedJobs(ctx context.Context, ws id.Workspace, ch id.Character) (map[uint64]string, error) {
	c, err := ch.ToDB()
	if err != nil {
		return nil, unavailable(err)
	}
	rows, err := s.db.Query(ctx, claimedJobs, ws.String(), c)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	out := map[uint64]string{}
	for rows.Next() {
		var job int64
		var plan string
		if err := rows.Scan(&job, &plan); err != nil {
			return nil, unavailable(err)
		}
		j, err := u64(job)
		if err != nil {
			return nil, unavailable(err)
		}
		out[j] = plan
	}
	return out, unavailable(rows.Err())
}

// ClaimJob implements application.FillStore.
func (s *Store) ClaimJob(ctx context.Context, ws id.Workspace, ch id.Character, jobID uint64, planID string) (bool, error) {
	c, err := ch.ToDB()
	if err != nil {
		return false, unavailable(err)
	}
	j, err := i64(jobID)
	if err != nil {
		return false, unavailable(err)
	}
	var holder string
	err = s.db.QueryRow(ctx, claimJob, ws.String(), c, j, planID).Scan(&holder)
	if errors.Is(err, pg.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, unavailable(err)
	}
	return holder == planID, nil
}

// ReleaseJobClaim implements application.FillStore.
func (s *Store) ReleaseJobClaim(ctx context.Context, planID string) error {
	_, err := s.db.Exec(ctx, releaseClaim, planID)
	return unavailable(err)
}

// ---- deletion ----

// EraseWorkspace implements application.FillStore. Children first; the workspace row's cascade
// would also remove them.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	var removed uint64
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		removed = 0
		for _, st := range []pg.Stmt{eraseInputs, erasePlans, eraseMaterials, eraseBlueprints, eraseObsBp,
			eraseObsJobs, eraseObsSkills, eraseObsStand, eraseObsState, eraseProfiles} {
			n, err := tx.Exec(ctx, st, ws.String())
			if err != nil {
				return err
			}
			removed += uint64(n)
		}
		return nil
	})
	if err != nil {
		return 0, unavailable(err)
	}
	return removed, nil
}

// PurgeRemovedCharacter implements application.FillStore.
func (s *Store) PurgeRemovedCharacter(ctx context.Context, ws id.Workspace, ch id.Character) error {
	c, err := ch.ToDB()
	if err != nil {
		return unavailable(err)
	}
	err = s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		// A workspace that is gone has nothing left to purge, so the lock result does not matter.
		if _, err := s.locked(ctx, tx, ws); err != nil {
			return err
		}
		for _, st := range []pg.Stmt{removeCancelInputs, removeCancelPlans, removeOwner, removeSource} {
			if _, err := tx.Exec(ctx, st, ws.String(), c); err != nil {
				return err
			}
		}
		for _, st := range []pg.Stmt{bpDelete, jobDelete, skillDelete, standingDelete, removeStates} {
			if _, err := tx.Exec(ctx, st, ws.String(), c); err != nil {
				return err
			}
		}
		return nil
	})
	return unavailable(err)
}
