// Package pgstore is the PostgreSQL adapter of industry. It owns the industry_* tables. Every
// query is scoped to a workspace. Writes that read first lock the workspace row (FOR NO KEY
// UPDATE), as inventory and logistics do, so two requests for one workspace cannot both pass the
// same check. Nothing here logs recipes, quantities or place ids, and no transaction spans a
// network call.
package pgstore

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var (
	lockWorkspace = pg.Static("industry.workspace.lock",
		`SELECT 1::bigint FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE`)

	insertBlueprint = pg.Static("industry.blueprints.insert",
		`INSERT INTO industry_blueprints (blueprint_id, workspace_id, blueprint_type_id,
product_type_id, product_per_run, kind, runs_remaining, me_level, te_level,
owner_character_id, recipe_version, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)`)
	insertMaterial = pg.Static("industry.blueprints.insert_material",
		`INSERT INTO industry_recipe_materials (blueprint_id, workspace_id, type_id, base_quantity)
VALUES ($1, $2, $3, $4)`)
	blueprintByID = pg.Static("industry.blueprints.by_id",
		`SELECT blueprint_id, blueprint_type_id, product_type_id, product_per_run, kind,
runs_remaining, me_level, te_level, owner_character_id, recipe_version
FROM industry_blueprints WHERE workspace_id = $1 AND blueprint_id = $2`)
	blueprintMaterials = pg.Static("industry.blueprints.materials",
		`SELECT type_id, base_quantity FROM industry_recipe_materials
WHERE workspace_id = $1 AND blueprint_id = $2 ORDER BY type_id`)
	blueprintCommitted = pg.Static("industry.blueprints.committed_runs",
		`SELECT SUM(runs)::bigint FROM industry_plans
WHERE workspace_id = $1 AND blueprint_id = $2 AND state IN ('pending', 'reserved', 'installed')`)
	blueprintIDs = pg.Static("industry.blueprints.ids",
		`SELECT blueprint_id FROM industry_blueprints WHERE workspace_id = $1
ORDER BY created_at, blueprint_id`)
	lockBlueprint = pg.Static("industry.blueprints.lock",
		`SELECT 1::bigint FROM industry_blueprints
WHERE workspace_id = $1 AND blueprint_id = $2 FOR UPDATE`)

	insertPlan = pg.Static("industry.plans.insert_pending",
		`INSERT INTO industry_plans (plan_id, workspace_id, blueprint_id, name, runs,
modifiers_bp, install_fee_hundredths, source_kind, source_character_id,
location_id, state, version, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'pending', 1, $11, $11)`)
	insertPlanInput = pg.Static("industry.plans.insert_input",
		`INSERT INTO industry_plan_inputs (plan_id, workspace_id, type_id, quantity)
VALUES ($1, $2, $3, $4)`)
	planByID = pg.Static("industry.plans.by_id",
		`SELECT p.plan_id, p.blueprint_id, p.name, p.runs,
p.modifiers_bp, p.install_fee_hundredths, p.source_kind, p.source_character_id,
p.location_id, p.state, p.ends_at, p.delivered_quantity, p.version,
b.product_type_id, b.product_per_run
FROM industry_plans p JOIN industry_blueprints b ON b.blueprint_id = p.blueprint_id
WHERE p.workspace_id = $1 AND p.plan_id = $2`)
	planInputs = pg.Static("industry.plans.inputs",
		`SELECT type_id, quantity, reservation_id, settled FROM industry_plan_inputs
WHERE workspace_id = $1 AND plan_id = $2 ORDER BY type_id`)
	planIDs = pg.Static("industry.plans.ids",
		`SELECT plan_id FROM industry_plans WHERE workspace_id = $1 AND state <> 'pending'
ORDER BY created_at DESC, plan_id`)
	markReserved = pg.Static("industry.plans.mark_reserved",
		`UPDATE industry_plans SET state = 'reserved', version = version + 1, updated_at = $3
WHERE plan_id = $1 AND workspace_id = $2 AND state = 'pending'`)
	setReservation = pg.Static("industry.plans.set_reservation",
		`UPDATE industry_plan_inputs SET reservation_id = $4
WHERE plan_id = $1 AND workspace_id = $2 AND type_id = $3`)
	pendingForUpdate = pg.Static("industry.plans.pending_lock",
		`SELECT plan_id FROM industry_plans
WHERE plan_id = $1 AND workspace_id = $2 AND state = 'pending' FOR UPDATE`)
	deletePlanInputs = pg.Static("industry.plans.delete_inputs",
		`DELETE FROM industry_plan_inputs WHERE plan_id = $1`)
	deletePlan = pg.Static("industry.plans.delete", `DELETE FROM industry_plans WHERE plan_id = $1`)
	cancelPlan = pg.Static("industry.plans.cancel",
		`UPDATE industry_plans SET state = 'cancelled', version = version + 1, updated_at = $3
WHERE plan_id = $1 AND workspace_id = $2 AND state = ANY($4)`)
	settleUnheld = pg.Static("industry.plans.settle_unheld",
		`UPDATE industry_plan_inputs SET settled = 1
WHERE plan_id = $1 AND workspace_id = $2 AND reservation_id IS NULL`)
	installPlan = pg.Static("industry.plans.install",
		`UPDATE industry_plans SET state = 'installed', ends_at = $4,
version = version + 1, updated_at = $5
WHERE plan_id = $1 AND workspace_id = $2 AND state = 'reserved' AND version = $3`)
	spendCopyRuns = pg.Static("industry.plans.spend_copy_runs",
		`UPDATE industry_blueprints b SET runs_remaining = b.runs_remaining - p.runs, updated_at = $3
FROM industry_plans p
WHERE p.plan_id = $1 AND p.workspace_id = $2 AND b.blueprint_id = p.blueprint_id
AND b.kind = 'copy' AND b.runs_remaining >= p.runs`)
	planBlueprintKind = pg.Static("industry.plans.blueprint_kind",
		`SELECT b.kind FROM industry_plans p
JOIN industry_blueprints b ON b.blueprint_id = p.blueprint_id
WHERE p.plan_id = $1 AND p.workspace_id = $2`)
	deliverPlan = pg.Static("industry.plans.deliver",
		`UPDATE industry_plans SET state = 'delivered', delivered_quantity = $3,
version = version + 1, updated_at = $4
WHERE plan_id = $1 AND workspace_id = $2 AND state = 'installed'`)
	settleInput = pg.Static("industry.plans.settle_input",
		`UPDATE industry_plan_inputs SET settled = 1
WHERE plan_id = $1 AND workspace_id = $2 AND type_id = $3`)
	unsettledPlans = pg.Static("industry.plans.unsettled",
		`SELECT DISTINCT p.workspace_id, p.plan_id FROM industry_plans p
WHERE (p.plan_id > $3 AND p.state IN ('installed', 'delivered', 'cancelled') AND EXISTS (
SELECT 1 FROM industry_plan_inputs i
WHERE i.plan_id = p.plan_id AND i.settled = 0 AND i.reservation_id IS NOT NULL))
OR (p.plan_id > $3 AND p.state = 'pending' AND p.updated_at < $1)
ORDER BY p.plan_id LIMIT $2`)
)

// Store implements application.Store and the other industry ports.
type Store struct {
	db *pg.Pool
}

var _ application.Store = (*Store)(nil)

// New returns the store.
func New(db *pg.Pool) *Store { return &Store{db: db} }

// unavailable classifies a storage failure. The text names no recipe or quantity; the cause stays
// in the chain for logs.
func unavailable(err error) error {
	if err == nil || fault.IsCancellation(err) {
		return err
	}
	var f *fault.Error
	if errors.As(err, &f) {
		return err
	}
	if errors.Is(err, industry.ErrNotFound) || errors.Is(err, industry.ErrConflict) {
		return err
	}
	var inv *industry.InvalidError
	if errors.As(err, &inv) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "industry storage failure", err)
}

// guardLost reports a guarded update that no longer matched.
func guardLost(err error) error {
	var na *pg.NotAppliedError
	if errors.As(err, &na) {
		return industry.ErrConflict
	}
	return err
}

func i64(v uint64) (int64, error) {
	if v > 1<<63-1 {
		return 0, errors.New("value out of range")
	}
	return int64(v), nil
}

func u64(v int64) (uint64, error) {
	if v < 0 {
		return 0, errors.New("value out of range")
	}
	return uint64(v), nil
}

// querier is what Pool and Tx share for reads.
type querier interface {
	Query(ctx context.Context, st pg.Stmt, args ...any) (pg.Rows, error)
	QueryRow(ctx context.Context, st pg.Stmt, args ...any) pg.Row
}

func (s *Store) locked(ctx context.Context, tx *pg.Tx, ws id.Workspace) (bool, error) {
	var one int64
	err := tx.QueryRow(ctx, lockWorkspace, ws.String()).Scan(&one)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, pg.ErrNoRows):
		return false, nil
	}
	return false, err
}

// inWorkspace runs fn in a retried transaction that holds the workspace lock; a vanished
// workspace is industry.ErrNotFound.
func (s *Store) inWorkspace(ctx context.Context, ws id.Workspace, fn func(ctx context.Context, tx *pg.Tx) error) error {
	err := s.db.InTx(ctx, pg.TxOptions{MaxAttempts: 4}, func(ctx context.Context, tx *pg.Tx) error {
		ok, err := s.locked(ctx, tx, ws)
		if err != nil {
			return err
		}
		if !ok {
			return industry.ErrNotFound
		}
		return fn(ctx, tx)
	})
	return unavailable(guardLost(err))
}

func kindText(k industry.BlueprintKind) string {
	if k == industry.Copy {
		return "copy"
	}
	return "original"
}

func modifiersText(m []uint32) string {
	parts := make([]string, len(m))
	for i, v := range m {
		parts[i] = strconv.FormatUint(uint64(v), 10)
	}
	return strings.Join(parts, ",")
}

func modifiersParse(text string) ([]uint32, error) {
	if text == "" {
		return nil, nil
	}
	var out []uint32
	for _, p := range strings.Split(text, ",") {
		v, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			return nil, err
		}
		out = append(out, uint32(v))
	}
	return out, nil
}

func typeID(raw int64) (id.Type, error) {
	if raw < 0 || raw > 1<<32-1 {
		return 0, errors.New("type id out of range")
	}
	return id.Type(raw), nil
}

// InsertBlueprint implements application.Store.
func (s *Store) InsertBlueprint(ctx context.Context, ws id.Workspace, blueprintID string, b industry.NewBlueprint, now clock.Millis) error {
	perRun, err := i64(b.ProductPerRun)
	if err != nil {
		return unavailable(err)
	}
	var runs, owner *int64
	if b.RunsRemaining != nil {
		v, err := i64(*b.RunsRemaining)
		if err != nil {
			return unavailable(err)
		}
		runs = &v
	}
	if b.Owner != nil {
		v, err := b.Owner.ToDB()
		if err != nil {
			return unavailable(err)
		}
		owner = &v
	}
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := tx.Exec(ctx, insertBlueprint, blueprintID, ws.String(), int64(b.BlueprintType), int64(b.ProductType),
			perRun, kindText(b.Kind), runs, int64(b.ME), int64(b.TE), owner, b.RecipeVersion, int64(now)); err != nil {
			return err
		}
		for _, m := range b.Materials {
			base, err := i64(m.Base)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, insertMaterial, blueprintID, ws.String(), int64(m.Type), base); err != nil {
				return err
			}
		}
		return nil
	})
}

func readBlueprint(ctx context.Context, q querier, ws id.Workspace, blueprintID string) (application.BlueprintRow, bool, error) {
	var (
		bid, kind, version     string
		bt, pt, perRun, me, te int64
		runs, owner            *int64
	)
	err := q.QueryRow(ctx, blueprintByID, ws.String(), blueprintID).Scan(&bid, &bt, &pt, &perRun, &kind, &runs, &me, &te, &owner, &version)
	if errors.Is(err, pg.ErrNoRows) {
		return application.BlueprintRow{}, false, nil
	}
	if err != nil {
		return application.BlueprintRow{}, false, err
	}
	row := application.BlueprintRow{ID: bid, RecipeVersion: version, ME: uint8(me), TE: uint8(te), Kind: industry.Original}
	var e1, e2, e3 error
	row.BlueprintType, e1 = typeID(bt)
	row.ProductType, e2 = typeID(pt)
	row.ProductPerRun, e3 = u64(perRun)
	if err := errors.Join(e1, e2, e3); err != nil {
		return application.BlueprintRow{}, false, err
	}
	if kind == "copy" {
		row.Kind = industry.Copy
	}
	if runs != nil {
		v, err := u64(*runs)
		if err != nil {
			return application.BlueprintRow{}, false, err
		}
		row.RunsRemaining = &v
	}
	if owner != nil {
		c, err := id.CharacterFromDB(*owner)
		if err != nil {
			return application.BlueprintRow{}, false, err
		}
		row.Owner = &c
	}
	rows, err := q.Query(ctx, blueprintMaterials, ws.String(), blueprintID)
	if err != nil {
		return application.BlueprintRow{}, false, err
	}
	for rows.Next() {
		var t, base int64
		if err := rows.Scan(&t, &base); err != nil {
			rows.Close()
			return application.BlueprintRow{}, false, err
		}
		ty, err1 := typeID(t)
		b, err2 := u64(base)
		if err := errors.Join(err1, err2); err != nil {
			rows.Close()
			return application.BlueprintRow{}, false, err
		}
		row.Materials = append(row.Materials, industry.Material{Type: ty, Base: b})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return application.BlueprintRow{}, false, err
	}
	var committed *int64
	if err := q.QueryRow(ctx, blueprintCommitted, ws.String(), blueprintID).Scan(&committed); err != nil {
		return application.BlueprintRow{}, false, err
	}
	if committed != nil {
		if row.CommittedRuns, err = u64(*committed); err != nil {
			return application.BlueprintRow{}, false, err
		}
	}
	return row, true, nil
}

// Blueprint implements application.Store.
func (s *Store) Blueprint(ctx context.Context, ws id.Workspace, blueprintID string) (application.BlueprintRow, bool, error) {
	row, ok, err := readBlueprint(ctx, s.db, ws, blueprintID)
	return row, ok, unavailable(err)
}

// Blueprints implements application.Store.
func (s *Store) Blueprints(ctx context.Context, ws id.Workspace) ([]application.BlueprintRow, error) {
	rows, err := s.db.Query(ctx, blueprintIDs, ws.String())
	if err != nil {
		return nil, unavailable(err)
	}
	var ids []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			rows.Close()
			return nil, unavailable(err)
		}
		ids = append(ids, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, unavailable(err)
	}
	var out []application.BlueprintRow
	for _, b := range ids {
		row, ok, err := readBlueprint(ctx, s.db, ws, b)
		if err != nil {
			return nil, unavailable(err)
		}
		if ok {
			out = append(out, row)
		}
	}
	return out, nil
}

// InsertPending implements application.Store. The blueprint row is locked so two plans for it, or
// two plans racing for the last runs of a copy, are decided one after the other.
func (s *Store) InsertPending(ctx context.Context, ws id.Workspace, planID string, p industry.NewPlan, inputs []domain.Need, now clock.Millis) error {
	kind, character := "manual", (*int64)(nil)
	if c, ok := p.Source.Character(); ok {
		v, err := c.ToDB()
		if err != nil {
			return unavailable(err)
		}
		kind, character = "character", &v
	}
	runs, err1 := i64(p.Runs)
	location, err2 := i64(p.LocationID)
	if err := errors.Join(err1, err2); err != nil {
		return unavailable(err)
	}
	var fee *int64
	if p.InstallFee != nil {
		v := p.InstallFee.Hundredths()
		fee = &v
	}
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		var one int64
		if err := tx.QueryRow(ctx, lockBlueprint, ws.String(), p.BlueprintID).Scan(&one); err != nil && !errors.Is(err, pg.ErrNoRows) {
			return err
		}
		bp, ok, err := readBlueprint(ctx, tx, ws, p.BlueprintID)
		if err != nil {
			return err
		}
		if !ok {
			return industry.ErrNotFound
		}
		if bp.CommittedRuns > 0 {
			return industry.ErrConflict
		}
		if err := domain.ValidateRuns(bp.Kind, bp.RunsRemaining, bp.CommittedRuns, p.Runs); err != nil {
			return application.RuleError(err)
		}
		if _, err := tx.Exec(ctx, insertPlan, planID, ws.String(), p.BlueprintID, p.Name, runs,
			modifiersText(p.FacilityModifiersBP), fee, kind, character, location, int64(now)); err != nil {
			return err
		}
		for _, in := range inputs {
			q, err := i64(in.Quantity)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, insertPlanInput, planID, ws.String(), int64(in.Type), q); err != nil {
				return err
			}
		}
		return nil
	})
}

func readPlan(ctx context.Context, q querier, ws id.Workspace, planID string) (application.PlanRow, bool, error) {
	var (
		pid, blueprint, name, modifiers, sourceKind, state string
		runs, location, version, productType, perRun       int64
		fee, character, ends, delivered                    *int64
	)
	err := q.QueryRow(ctx, planByID, ws.String(), planID).Scan(&pid, &blueprint, &name, &runs, &modifiers, &fee,
		&sourceKind, &character, &location, &state, &ends, &delivered, &version, &productType, &perRun)
	if errors.Is(err, pg.ErrNoRows) {
		return application.PlanRow{}, false, nil
	}
	if err != nil {
		return application.PlanRow{}, false, err
	}
	phase, ok := application.ParsePhase(state)
	if !ok {
		return application.PlanRow{}, false, errors.New("unknown plan state")
	}
	row := application.PlanRow{ID: pid, Workspace: ws, BlueprintID: blueprint, Name: name, Phase: phase, Source: inventory.ManualSource()}
	var errs [6]error
	row.Runs, errs[0] = u64(runs)
	row.LocationID, errs[1] = u64(location)
	row.Version, errs[2] = u64(version)
	row.ProductType, errs[3] = typeID(productType)
	row.ProductPerRun, errs[4] = u64(perRun)
	row.ModifiersBP, errs[5] = modifiersParse(modifiers)
	if err := errors.Join(errs[:]...); err != nil {
		return application.PlanRow{}, false, err
	}
	if sourceKind == "character" && character != nil {
		c, err := id.CharacterFromDB(*character)
		if err != nil {
			return application.PlanRow{}, false, err
		}
		row.Source = inventory.CharacterSource(c)
	}
	if fee != nil {
		p, err := money.NewPrice(*fee)
		if err != nil {
			return application.PlanRow{}, false, err
		}
		row.InstallFee = &p
	}
	if ends != nil {
		m := clock.Millis(*ends)
		row.EndsAt = &m
	}
	if delivered != nil {
		d, err := u64(*delivered)
		if err != nil {
			return application.PlanRow{}, false, err
		}
		row.Delivered = &d
	}
	rows, err := q.Query(ctx, planInputs, ws.String(), planID)
	if err != nil {
		return application.PlanRow{}, false, err
	}
	for rows.Next() {
		var t, qty, settled int64
		var reservation *string
		if err := rows.Scan(&t, &qty, &reservation, &settled); err != nil {
			rows.Close()
			return application.PlanRow{}, false, err
		}
		ty, err1 := typeID(t)
		qu, err2 := u64(qty)
		if err := errors.Join(err1, err2); err != nil {
			rows.Close()
			return application.PlanRow{}, false, err
		}
		in := application.InputRow{Type: ty, Quantity: qu, Settled: settled == 1}
		if reservation != nil {
			in.Reservation = *reservation
		}
		row.Inputs = append(row.Inputs, in)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return application.PlanRow{}, false, err
	}
	return row, true, nil
}

// Plan implements application.Store.
func (s *Store) Plan(ctx context.Context, ws id.Workspace, planID string) (application.PlanRow, bool, error) {
	row, ok, err := readPlan(ctx, s.db, ws, planID)
	return row, ok, unavailable(err)
}

// Plans implements application.Store.
func (s *Store) Plans(ctx context.Context, ws id.Workspace) ([]application.PlanRow, error) {
	rows, err := s.db.Query(ctx, planIDs, ws.String())
	if err != nil {
		return nil, unavailable(err)
	}
	var ids []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, unavailable(err)
		}
		ids = append(ids, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, unavailable(err)
	}
	var out []application.PlanRow
	for _, p := range ids {
		row, ok, err := readPlan(ctx, s.db, ws, p)
		if err != nil {
			return nil, unavailable(err)
		}
		if ok {
			out = append(out, row)
		}
	}
	return out, nil
}

// MarkReserved implements application.Store: it records the reservations and moves pending to
// reserved.
func (s *Store) MarkReserved(ctx context.Context, ws id.Workspace, planID string, held []application.Held, now clock.Millis) error {
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.ExecExpect(ctx, 1, markReserved, planID, ws.String(), int64(now)); err != nil {
			return err
		}
		for _, h := range held {
			if _, err := tx.Exec(ctx, setReservation, planID, ws.String(), int64(h.Type), h.Reservation.String()); err != nil {
				return err
			}
		}
		return nil
	})
}

// DiscardPending implements application.Store: a plan that never got past pending held no stock
// the pilot ever saw, so it leaves no history. It does nothing for a plan in any other state.
func (s *Store) DiscardPending(ctx context.Context, ws id.Workspace, planID string) error {
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		var p string
		err := tx.QueryRow(ctx, pendingForUpdate, planID, ws.String()).Scan(&p)
		if errors.Is(err, pg.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, deletePlanInputs, planID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, deletePlan, planID)
		return err
	})
}

// Cancel implements application.Store. Inputs that hold no reservation count as settled.
func (s *Store) Cancel(ctx context.Context, ws id.Workspace, planID string, from []application.Phase, now clock.Millis) error {
	states := make([]string, len(from))
	for i, p := range from {
		states[i] = p.String()
	}
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.ExecExpect(ctx, 1, cancelPlan, planID, ws.String(), int64(now), states); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, settleUnheld, planID, ws.String())
		return err
	})
}

// Install implements application.Store: reserved to installed, guarded by the version. A copy
// loses the plan's runs in the same transaction, so a repeated install cannot take them twice.
func (s *Store) Install(ctx context.Context, ws id.Workspace, planID string, expectedVersion uint64, endsAt, now clock.Millis) error {
	expected, err := i64(expectedVersion)
	if err != nil {
		return unavailable(err)
	}
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		if err := tx.ExecExpect(ctx, 1, installPlan, planID, ws.String(), expected, int64(endsAt), int64(now)); err != nil {
			return err
		}
		spent, err := tx.Exec(ctx, spendCopyRuns, planID, ws.String(), int64(now))
		if err != nil {
			return err
		}
		var kind string
		err = tx.QueryRow(ctx, planBlueprintKind, planID, ws.String()).Scan(&kind)
		if err != nil && !errors.Is(err, pg.ErrNoRows) {
			return err
		}
		if kind == "copy" && spent != 1 {
			// The copy has fewer runs than the plan: rolled back, nothing installed.
			return industry.ErrConflict
		}
		return nil
	})
}

// Deliver implements application.Store: installed to delivered, guarded by the state.
func (s *Store) Deliver(ctx context.Context, ws id.Workspace, planID string, quantity uint64, now clock.Millis) error {
	q, err := i64(quantity)
	if err != nil {
		return unavailable(err)
	}
	return s.inWorkspace(ctx, ws, func(ctx context.Context, tx *pg.Tx) error {
		return tx.ExecExpect(ctx, 1, deliverPlan, planID, ws.String(), q, int64(now))
	})
}

// SettleInput implements application.Store.
func (s *Store) SettleInput(ctx context.Context, ws id.Workspace, planID string, t id.Type) error {
	_, err := s.db.Exec(ctx, settleInput, planID, ws.String(), int64(t))
	return unavailable(err)
}

// Unsettled implements application.Store.
func (s *Store) Unsettled(ctx context.Context, staleBefore clock.Millis, after string, limit int) ([]application.PlanRef, error) {
	rows, err := s.db.Query(ctx, unsettledPlans, int64(staleBefore), int64(limit), after)
	if err != nil {
		return nil, unavailable(err)
	}
	defer rows.Close()
	var out []application.PlanRef
	for rows.Next() {
		var w, p string
		if err := rows.Scan(&w, &p); err != nil {
			return nil, unavailable(err)
		}
		ws, err := id.ParseWorkspace(w)
		if err != nil {
			return nil, unavailable(err)
		}
		out = append(out, application.PlanRef{Workspace: ws, PlanID: p})
	}
	return out, unavailable(rows.Err())
}
