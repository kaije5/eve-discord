// Package pgstore is the PostgreSQL adapter of planning. It owns the planning_* tables. Every
// query filters on the workspace: another workspace's id answers "not found". Writes lock the
// workspace row (FOR NO KEY UPDATE) and then the goal row, so a refresh, an edit and an export of
// one goal are decided one after the other. Reads use one REPEATABLE READ snapshot. Nothing here
// logs names, types or quantities, and no transaction spans a call to another module.
package pgstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

const maxAttempts = 4

// Store implements application.Store.
type Store struct{ db *pg.Pool }

// New returns the store over the pool.
func New(db *pg.Pool) *Store { return &Store{db: db} }

var _ application.Store = (*Store)(nil)

// answer passes the module's own errors through and turns everything else into ErrUnavailable,
// keeping the cause for the log.
func answer(err error) error {
	var (
		invalid  application.Invalid
		exceeded *application.Exceeds
	)
	switch {
	case err == nil, fault.IsCancellation(err):
		return err
	case errors.Is(err, application.ErrNotFound), errors.Is(err, application.ErrConflict),
		errors.Is(err, application.ErrSuggestionsOff), errors.Is(err, application.ErrUnavailable),
		errors.As(err, &invalid), errors.As(err, &exceeded):
		return err
	}
	return application.Unavailable(err)
}

func (s *Store) update(ctx context.Context, fn func(ctx context.Context, tx *pg.Tx) error) error {
	return answer(s.db.InTx(ctx, pg.TxOptions{MaxAttempts: maxAttempts}, fn))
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

func u32(v int64) (uint32, error) {
	if v < 0 || v > 1<<32-1 {
		return 0, errors.New("value out of range")
	}
	return uint32(v), nil
}

func typeOf(v int64) (id.Type, error) {
	n, err := u32(v)
	return id.Type(n), err
}

func optMillis(v *int64) *clock.Millis {
	if v == nil {
		return nil
	}
	m := clock.Millis(*v)
	return &m
}

func optInt(v *clock.Millis) *int64 {
	if v == nil {
		return nil
	}
	n := int64(*v)
	return &n
}

// lockBoth takes the workspace row and then the goal row. It returns the goal's state and
// version; ErrNotFound when the workspace or the goal is not there.
func lockBoth(ctx context.Context, tx *pg.Tx, ws id.Workspace, goal string) (state string, version int64, err error) {
	var one int64
	if err := tx.QueryRow(ctx, lockWorkspace, ws.String()).Scan(&one); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return "", 0, application.ErrNotFound
		}
		return "", 0, err
	}
	if err := tx.QueryRow(ctx, lockGoal, ws.String(), goal).Scan(&state, &version); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return "", 0, application.ErrNotFound
		}
		return "", 0, err
	}
	return state, version, nil
}

// lockActive is lockBoth plus the version guard and the requirement that the goal is active.
func lockActive(ctx context.Context, tx *pg.Tx, ws id.Workspace, goal string, version uint64) error {
	state, stored, err := lockBoth(ctx, tx, ws, goal)
	if err != nil {
		return err
	}
	want, err := i64(version)
	if err != nil || stored != want || state != string(application.GoalActive) {
		return application.ErrConflict
	}
	return nil
}

func bump(ctx context.Context, tx *pg.Tx, goal string, now clock.Millis) error {
	_, err := tx.Exec(ctx, bumpGoal, goal, int64(now))
	return err
}

// supersede closes the open suggestions of lines (all lines when nil). Committed, fulfilled,
// missed and replanned ones are never touched.
func supersede(ctx context.Context, tx *pg.Tx, goal string, lines []int64, now clock.Millis) (int64, error) {
	if lines == nil {
		return tx.Exec(ctx, supersedeAll, goal, int64(now))
	}
	return tx.Exec(ctx, supersedeLines, goal, lines, int64(now))
}

// checkCycle rejects a goal whose product would need itself through the active goals of the
// workspace. It runs under the workspace lock, so two concurrent writes cannot each pass on the
// old graph.
func checkCycle(ctx context.Context, tx *pg.Tx, ws id.Workspace, skip string, product id.Type, lines []application.LineSpec) error {
	rows, err := tx.Query(ctx, cycleEdges, ws.String(), skip)
	if err != nil {
		return err
	}
	edges := map[id.Type][]id.Type{}
	for rows.Next() {
		var from, to int64
		if err := rows.Scan(&from, &to); err != nil {
			rows.Close()
			return err
		}
		f, ferr := typeOf(from)
		t, terr := typeOf(to)
		if ferr == nil && terr == nil {
			edges[f] = append(edges[f], t)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, l := range lines {
		edges[product] = append(edges[product], l.TypeID)
	}
	if domain.CreatesCycle(edges, product) {
		return application.Invalid("That would make a product need itself through another goal.")
	}
	return nil
}

// buildGoalArg is the child goal of a line as a nullable column value.
func buildGoalArg(l application.LineSpec) *string {
	if l.BuildGoal == "" {
		return nil
	}
	return &l.BuildGoal
}

// checkBuildChild refuses a build line whose child goal is not an active goal of this workspace
// that makes the line's part. It runs under the workspace lock, so the child cannot be cancelled
// between the check and the write. A line of another policy names no child; the service has
// already refused one that does.
func checkBuildChild(ctx context.Context, tx *pg.Tx, ws id.Workspace, l application.LineSpec) error {
	if l.Policy != domain.Build {
		return nil
	}
	var product int64
	var state string
	if err := tx.QueryRow(ctx, buildChild, ws.String(), l.BuildGoal).Scan(&product, &state); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return application.Invalid("A part to build needs its own goal in this workspace.")
		}
		return err
	}
	if product != int64(l.TypeID) {
		return application.Invalid("The goal that builds a part must make that part.")
	}
	if state != string(application.GoalActive) {
		return application.Invalid("The goal that builds a part must be active.")
	}
	return nil
}

func insertLineRow(ctx context.Context, tx *pg.Tx, ws id.Workspace, goal string, no int64, l application.LineSpec) error {
	q, err := i64(l.Quantity)
	if err != nil {
		return err
	}
	if err := checkBuildChild(ctx, tx, ws, l); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, insertLine, goal, ws.String(), no, int64(l.TypeID), q, string(l.Policy), buildGoalArg(l))
	return err
}

// InsertGoal adds a goal with its starting lines.
func (s *Store) InsertGoal(ctx context.Context, ws id.Workspace, g application.NewGoalRow, now clock.Millis) error {
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockWs(ctx, tx, ws); err != nil {
			return err
		}
		var live int64
		if err := tx.QueryRow(ctx, countActive, ws.String()).Scan(&live); err != nil {
			return err
		}
		if err := checkCycle(ctx, tx, ws, "", g.Product, g.Lines); err != nil {
			return err
		}
		if live >= application.MaxActiveGoals {
			return application.Invalid("Too many active goals. Finish or cancel one first.")
		}
		return insertGoalRows(ctx, tx, ws, g, now)
	})
}

// lockWs takes the workspace row; ErrNotFound when it is gone.
func lockWs(ctx context.Context, tx *pg.Tx, ws id.Workspace) error {
	var one int64
	if err := tx.QueryRow(ctx, lockWorkspace, ws.String()).Scan(&one); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return application.ErrNotFound
		}
		return err
	}
	return nil
}

// insertGoalRows writes a goal and its lines. The caller holds the workspace lock and has checked
// the cycle and the goal limit.
func insertGoalRows(ctx context.Context, tx *pg.Tx, ws id.Workspace, g application.NewGoalRow, now clock.Millis) error {
	units, err := i64(g.Units)
	if err != nil {
		return err
	}
	location, err := i64(g.LocationID)
	if err != nil {
		return err
	}
	kind, character := "manual", (*int64)(nil)
	if c, ok := g.Source.Character(); ok {
		raw, err := c.ToDB()
		if err != nil {
			return err
		}
		kind, character = "character", &raw
	}
	if _, err := tx.Exec(ctx, insertGoal, g.ID, ws.String(), g.Name, int64(g.Product), units, kind, character,
		location, int64(len(g.Lines)+1), int64(now)); err != nil {
		return err
	}
	for i, l := range g.Lines {
		if err := insertLineRow(ctx, tx, ws, g.ID, int64(i+1), l); err != nil {
			return err
		}
	}
	return nil
}

// EditGoal replaces the goal's name, units and lines under the version guard.
func (s *Store) EditGoal(ctx context.Context, ws id.Workspace, goal string, version uint64, name string, units uint64, lines []application.LineSpec, now clock.Millis) error {
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockActive(ctx, tx, ws, goal, version); err != nil {
			return err
		}
		return editGoalRows(ctx, tx, ws, goal, name, units, lines, now)
	})
}

// editGoalRows replaces name, units and lines of a goal the caller has locked and version-checked.
func editGoalRows(ctx context.Context, tx *pg.Tx, ws id.Workspace, goal, name string, units uint64, lines []application.LineSpec, now clock.Millis) error {
	u, err := i64(units)
	if err != nil {
		return err
	}
	{
		var raw int64
		if err := tx.QueryRow(ctx, goalProduct, goal).Scan(&raw); err != nil {
			return err
		}
		product, err := typeOf(raw)
		if err != nil {
			return err
		}
		if err := checkCycle(ctx, tx, ws, goal, product, lines); err != nil {
			return err
		}
		type existing struct {
			no, typ, qty int64
			policy       string
			buildGoal    *string
			active       bool
		}
		rows, err := tx.Query(ctx, linesForEdit, goal)
		if err != nil {
			return err
		}
		var have []existing
		for rows.Next() {
			var e existing
			var revision, active int64
			if err := rows.Scan(&e.no, &e.typ, &e.qty, &e.policy, &e.buildGoal, &revision, &active); err != nil {
				rows.Close()
				return err
			}
			e.active = active == 1
			have = append(have, e)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		touched := []int64{}
		kept := map[int64]bool{}
		for _, spec := range lines {
			t := int64(spec.TypeID)
			q, err := i64(spec.Quantity)
			if err != nil {
				return err
			}
			var live *existing
			for i := range have {
				if have[i].typ == t && have[i].active {
					live = &have[i]
				}
			}
			if live != nil {
				kept[live.no] = true
				child := ""
				if live.buildGoal != nil {
					child = *live.buildGoal
				}
				if live.qty != q || live.policy != string(spec.Policy) || child != spec.BuildGoal {
					if err := checkBuildChild(ctx, tx, ws, spec); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, changeLine, goal, live.no, q, string(spec.Policy), buildGoalArg(spec)); err != nil {
						return err
					}
					touched = append(touched, live.no)
				}
				continue
			}
			var no int64
			if err := tx.QueryRow(ctx, nextLineNo, goal).Scan(&no); err != nil {
				return err
			}
			if err := insertLineRow(ctx, tx, ws, goal, no, spec); err != nil {
				return err
			}
		}
		for _, e := range have {
			if e.active && !kept[e.no] {
				if _, err := tx.Exec(ctx, retireLine, goal, e.no); err != nil {
					return err
				}
				touched = append(touched, e.no)
			}
		}
		if _, err := supersede(ctx, tx, goal, touched, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, updateHeader, goal, name, u); err != nil {
			return err
		}
		return bump(ctx, tx, goal, now)

	}
}

// Replan closes a line's missed pickups as replanned, raises the line's revision, sets the policy
// and supersedes its open suggestions. Committed suggestions stay.
func (s *Store) Replan(ctx context.Context, ws id.Workspace, goal string, version uint64, line uint32, p domain.Policy, now clock.Millis) error {
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockActive(ctx, tx, ws, goal, version); err != nil {
			return err
		}
		n, err := tx.Exec(ctx, replanLine, goal, int64(line), string(p))
		if err != nil {
			return err
		}
		if n != 1 {
			return application.ErrNotFound
		}
		if _, err := tx.Exec(ctx, closeMissed, goal, int64(line), int64(now)); err != nil {
			return err
		}
		if _, err := supersede(ctx, tx, goal, []int64{int64(line)}, now); err != nil {
			return err
		}
		return bump(ctx, tx, goal, now)
	})
}

// SetPlan links an industry plan. One job backs one goal: its reservation, output and export
// allowance are not shared.
func (s *Store) SetPlan(ctx context.Context, ws id.Workspace, goal string, version uint64, plan string, now clock.Millis) error {
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockActive(ctx, tx, ws, goal, version); err != nil {
			return err
		}
		var taken int64
		if err := tx.QueryRow(ctx, planTaken, ws.String(), plan, goal).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			return application.Invalid("That industry plan already backs another goal.")
		}
		if _, err := tx.Exec(ctx, setPlan, goal, plan); err != nil {
			return err
		}
		return bump(ctx, tx, goal, now)
	})
}

// Cancel closes the goal and its open suggestions. Committed suggestions and receipts stay.
func (s *Store) Cancel(ctx context.Context, ws id.Workspace, goal string, version uint64, now clock.Millis) error {
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockActive(ctx, tx, ws, goal, version); err != nil {
			return err
		}
		return cancelGoalRows(ctx, tx, goal, now)
	})
}

func cancelGoalRows(ctx context.Context, tx *pg.Tx, goal string, now clock.Millis) error {
	if _, err := tx.Exec(ctx, cancelGoal, goal); err != nil {
		return err
	}
	if _, err := supersede(ctx, tx, goal, nil, now); err != nil {
		return err
	}
	return bump(ctx, tx, goal, now)
}

// ApplyRefresh applies one refresh under the version the caller computed it from. A goal edited
// meanwhile answers ErrConflict and nothing is written. Every write is idempotent, and a refresh
// that wrote something advances the version, so one computed from older state cannot be applied
// after it.
func (s *Store) ApplyRefresh(ctx context.Context, ws id.Workspace, goal string, version uint64, w application.RefreshWrite, now clock.Millis) error {
	want, err := i64(version)
	if err != nil {
		return answer(err)
	}
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		_, stored, err := lockBoth(ctx, tx, ws, goal)
		if err != nil {
			return err
		}
		if stored != want {
			return application.ErrConflict
		}
		var changed int64
		add := func(n int64, err error) error { changed += n; return err }
		for _, r := range w.Receipts {
			q, err := i64(r.Quantity)
			if err != nil {
				return err
			}
			// A record already attributed to another goal stays with that goal; the same goal only
			// ever raises the stored total.
			if err := add(tx.Exec(ctx, upsertReceipt, ws.String(), goal, int64(r.LineNo), string(r.Kind), r.SourceID, q, int64(now))); err != nil {
				return err
			}
		}
		if w.Consumed {
			if err := add(tx.Exec(ctx, markConsumed, goal, int64(now))); err != nil {
				return err
			}
		}
		if w.DeliveredOutput != nil {
			out, err := i64(*w.DeliveredOutput)
			if err != nil {
				return err
			}
			if err := add(tx.Exec(ctx, setOutput, goal, out)); err != nil {
				return err
			}
		}
		if w.Completed {
			if err := add(tx.Exec(ctx, completeGoal, goal)); err != nil {
				return err
			}
		}
		if w.ClearPlan {
			if err := add(tx.Exec(ctx, clearPlan, goal)); err != nil {
				return err
			}
		}
		if w.SupersedeOpen {
			if err := add(supersede(ctx, tx, goal, nil, now)); err != nil {
				return err
			}
		}
		for _, sg := range w.Suggestions {
			q, err := i64(sg.Quantity)
			if err != nil {
				return err
			}
			if err := add(tx.Exec(ctx, upsertSuggestion, sg.ID, goal, ws.String(), int64(sg.LineNo), int64(sg.Revision),
				string(sg.Kind), int64(sg.TypeID), q, optInt(sg.DueAt), int64(now))); err != nil {
				return err
			}
		}
		for _, c := range w.StatusChanges {
			if err := add(tx.Exec(ctx, changeStatus, c.ID, string(c.From), string(c.To), int64(now), goal)); err != nil {
				return err
			}
		}
		if changed > 0 {
			return bump(ctx, tx, goal, now)
		}
		return nil
	})
}

// CommitSuggestion moves an open suggestion to committed and returns its goal. The receipts of its
// kind already on the line become its baseline: it is fulfilled only by what arrives afterwards.
func (s *Store) CommitSuggestion(ctx context.Context, ws id.Workspace, suggestion string, now clock.Millis) (string, error) {
	var goal string
	err := s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		var one int64
		if err := tx.QueryRow(ctx, lockWorkspace, ws.String()).Scan(&one); err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return application.ErrNotFound
			}
			return err
		}
		err := tx.QueryRow(ctx, commitSuggestion, ws.String(), suggestion, int64(now)).Scan(&goal)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pg.ErrNoRows) {
			return err
		}
		var status string
		err = tx.QueryRow(ctx, suggestionStatus, ws.String(), suggestion).Scan(&goal, &status)
		switch {
		case errors.Is(err, pg.ErrNoRows):
			return application.ErrNotFound
		case err != nil:
			return err
		case status == string(application.Committed):
			return nil
		}
		return application.ErrConflict
	})
	return goal, err
}

// RecordExport records an export of delivered surplus, at most the export limit in total, checked
// under the goal row lock. The same key with the same quantity succeeds and records nothing.
func (s *Store) RecordExport(ctx context.Context, ws id.Workspace, goal string, quantity uint64, key string, now clock.Millis) error {
	q, err := i64(quantity)
	if err != nil {
		return answer(err)
	}
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		var one int64
		if err := tx.QueryRow(ctx, lockWorkspace, ws.String()).Scan(&one); err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return application.ErrNotFound
			}
			return err
		}
		var rawUnits int64
		var rawDelivered *int64
		if err := tx.QueryRow(ctx, lockForExport, ws.String(), goal).Scan(&rawUnits, &rawDelivered); err != nil {
			if errors.Is(err, pg.ErrNoRows) {
				return application.ErrNotFound
			}
			return err
		}
		var stored int64
		switch err := tx.QueryRow(ctx, exportOfKey, goal, key).Scan(&stored); {
		case err == nil:
			if stored == q {
				return nil
			}
			return application.ErrConflict
		case !errors.Is(err, pg.ErrNoRows):
			return err
		}
		var exported int64
		if err := tx.QueryRow(ctx, exportTotal, goal).Scan(&exported); err != nil {
			return err
		}
		units, _ := u64(rawUnits)
		var delivered *uint64
		if rawDelivered != nil {
			if d, err := u64(*rawDelivered); err == nil {
				delivered = &d
			}
		}
		done, _ := u64(exported)
		if limit := domain.ExportLimit(delivered, units, done); quantity > limit {
			return &application.Exceeds{Available: limit}
		}
		if _, err := tx.Exec(ctx, insertExport, goal, ws.String(), key, q, int64(now)); err != nil {
			return err
		}
		return bump(ctx, tx, goal, now)
	})
}

// EraseWorkspace removes every planning row of the workspace; it returns the goals removed. The
// lines, suggestions, receipts and exports go with their goals; the tree goals and picks go with
// their trees. The profit finder's rows (L04) are removed table by table.
func (s *Store) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	var removed uint64
	err := s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if _, err := tx.Exec(ctx, eraseTrees, ws.String()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, eraseTreeSettings, ws.String()); err != nil {
			return err
		}
		for _, st := range eraseProfit {
			if _, err := tx.Exec(ctx, st, ws.String()); err != nil {
				return err
			}
		}
		n, err := tx.Exec(ctx, eraseGoals, ws.String())
		removed = uint64(n)
		return err
	})
	return removed, err
}

// Snapshot reads every goal of the workspace, with lines, suggestions and receipts, in one
// snapshot.
func (s *Store) Snapshot(ctx context.Context, ws id.Workspace) (application.Snapshot, error) {
	var out application.Snapshot
	err := answer(s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: maxAttempts},
		func(ctx context.Context, tx *pg.Tx) error {
			var err error
			out, err = readSnapshot(ctx, tx, ws)
			return err
		}))
	return out, err
}

func readSnapshot(ctx context.Context, tx *pg.Tx, ws id.Workspace) (application.Snapshot, error) {
	var snap application.Snapshot
	index := map[string]int{}
	rows, err := tx.Query(ctx, snapGoals, ws.String())
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var (
			g                                 application.GoalRow
			product, units, location, version int64
			kind, state                       string
			character, consumed, delivered    *int64
		)
		if err := rows.Scan(&g.ID, &g.Name, &product, &units, &kind, &character, &location, &state, &g.PlanID, &consumed, &delivered, &version); err != nil {
			rows.Close()
			return snap, err
		}
		var perr error
		if g.Product, perr = typeOf(product); perr != nil {
			rows.Close()
			return snap, perr
		}
		if g.Units, perr = u64(units); perr != nil {
			rows.Close()
			return snap, perr
		}
		if g.LocationID, perr = u64(location); perr != nil {
			rows.Close()
			return snap, perr
		}
		if g.Version, perr = u64(version); perr != nil {
			rows.Close()
			return snap, perr
		}
		switch kind {
		case "character":
			if character == nil {
				rows.Close()
				return snap, errors.New("character goal without a character")
			}
			c, cerr := id.CharacterFromDB(*character)
			if cerr != nil {
				rows.Close()
				return snap, cerr
			}
			g.Source = inventory.CharacterSource(c)
		default:
			g.Source = inventory.ManualSource()
		}
		switch application.GoalState(state) {
		case application.GoalActive, application.GoalCompleted, application.GoalCancelled:
			g.State = application.GoalState(state)
		default:
			rows.Close()
			return snap, fmt.Errorf("goal state %q", state)
		}
		g.ConsumedAt = optMillis(consumed)
		if delivered != nil {
			d, derr := u64(*delivered)
			if derr != nil {
				rows.Close()
				return snap, derr
			}
			g.DeliveredOutput = &d
		}
		index[g.ID] = len(snap.Goals)
		snap.Goals = append(snap.Goals, g)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return snap, err
	}

	if err := each(ctx, tx, snapLines, ws, func(r pg.Rows) error {
		var goal, policy string
		var buildGoal *string
		var l application.LineRow
		var no, typ, qty, rev, active int64
		if err := r.Scan(&goal, &no, &typ, &qty, &policy, &buildGoal, &rev, &active); err != nil {
			return err
		}
		if buildGoal != nil {
			l.BuildGoal = *buildGoal
		}
		var err error
		if l.LineNo, err = u32(no); err != nil {
			return err
		}
		if l.TypeID, err = typeOf(typ); err != nil {
			return err
		}
		if l.Quantity, err = u64(qty); err != nil {
			return err
		}
		if l.Revision, err = u32(rev); err != nil {
			return err
		}
		p, ok := domain.ParsePolicy(policy)
		if !ok {
			return fmt.Errorf("policy %q", policy)
		}
		l.Policy, l.Active = p, active == 1
		if i, ok := index[goal]; ok {
			snap.Goals[i].Lines = append(snap.Goals[i].Lines, l)
		}
		return nil
	}); err != nil {
		return snap, err
	}

	if err := each(ctx, tx, snapSuggestions, ws, func(r pg.Rows) error {
		var goal, kind, status string
		var sg application.SuggestionRow
		var no, rev, typ, qty, baseline int64
		var due, committed *int64
		if err := r.Scan(&sg.ID, &goal, &no, &rev, &kind, &typ, &qty, &status, &due, &committed, &baseline); err != nil {
			return err
		}
		var err error
		if sg.LineNo, err = u32(no); err != nil {
			return err
		}
		if sg.LineRevision, err = u32(rev); err != nil {
			return err
		}
		if sg.TypeID, err = typeOf(typ); err != nil {
			return err
		}
		if sg.Quantity, err = u64(qty); err != nil {
			return err
		}
		if sg.ReceivedBaseline, err = u64(baseline); err != nil {
			return err
		}
		sg.Kind, sg.Status = application.SuggestionKind(kind), application.SuggestionStatus(status)
		sg.DueAt, sg.CommittedAt = optMillis(due), optMillis(committed)
		if i, ok := index[goal]; ok {
			snap.Goals[i].Suggestions = append(snap.Goals[i].Suggestions, sg)
		}
		return nil
	}); err != nil {
		return snap, err
	}

	if err := each(ctx, tx, snapReceipts, ws, func(r pg.Rows) error {
		var rc application.ReceiptRow
		var no, qty int64
		var kind string
		if err := r.Scan(&rc.GoalID, &no, &kind, &rc.SourceID, &qty); err != nil {
			return err
		}
		var err error
		if rc.LineNo, err = u32(no); err != nil {
			return err
		}
		if rc.Quantity, err = u64(qty); err != nil {
			return err
		}
		rc.Kind = application.ReceiptKind(kind)
		snap.Receipts = append(snap.Receipts, rc)
		return nil
	}); err != nil {
		return snap, err
	}

	err = each(ctx, tx, snapExports, ws, func(r pg.Rows) error {
		var goal string
		var total int64
		if err := r.Scan(&goal, &total); err != nil {
			return err
		}
		n, err := u64(total)
		if err != nil {
			return err
		}
		if i, ok := index[goal]; ok {
			snap.Goals[i].Exported = n
		}
		return nil
	})
	return snap, err
}

// each runs a query of one workspace and calls fn for every row.
func each(ctx context.Context, tx *pg.Tx, st pg.Stmt, ws id.Workspace, fn func(pg.Rows) error) error {
	rows, err := tx.Query(ctx, st, ws.String())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
