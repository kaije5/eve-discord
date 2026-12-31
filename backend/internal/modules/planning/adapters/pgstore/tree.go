package pgstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

var _ application.TreeStore = (*Store)(nil)

// sourceColumns is a stock source as the two nullable columns the tree tables keep.
func sourceColumns(src inventory.Source) (kind string, character *int64, err error) {
	if c, ok := src.Character(); ok {
		raw, err := c.ToDB()
		if err != nil {
			return "", nil, err
		}
		return "character", &raw, nil
	}
	return "manual", nil, nil
}

func sourceOf(kind string, character *int64) (inventory.Source, error) {
	switch kind {
	case "character":
		if character == nil {
			return inventory.Source{}, errors.New("character source without a character")
		}
		c, err := id.CharacterFromDB(*character)
		if err != nil {
			return inventory.Source{}, err
		}
		return inventory.CharacterSource(c), nil
	case "manual":
		return inventory.ManualSource(), nil
	}
	return inventory.Source{}, fmt.Errorf("source kind %q", kind)
}

// lockTreeGuard takes the tree row and checks it is active at the version the caller computed from.
func lockTreeGuard(ctx context.Context, tx *pg.Tx, ws id.Workspace, tree string, version uint64) error {
	var state string
	var stored int64
	if err := tx.QueryRow(ctx, lockTree, ws.String(), tree).Scan(&state, &stored); err != nil {
		if errors.Is(err, pg.ErrNoRows) {
			return application.ErrNotFound
		}
		return err
	}
	want, err := i64(version)
	if err != nil || stored != want || state != string(application.TreeActive) {
		return application.ErrConflict
	}
	return nil
}

// ApplyTree applies one tree change atomically. The workspace row is locked first, then the tree,
// then each goal, so two changes of one tree are decided one after the other. New goals go in
// leaves first and before the edits that point at them; edits go before the cancels they replace.
func (s *Store) ApplyTree(ctx context.Context, ws id.Workspace, w application.TreeWrite, now clock.Millis) error {
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockWs(ctx, tx, ws); err != nil {
			return err
		}
		tree := w.Tree
		if c := w.Create; c != nil {
			tree = c.ID
			var live int64
			if err := tx.QueryRow(ctx, countActiveTrees, ws.String()).Scan(&live); err != nil {
				return err
			}
			if live >= application.MaxActiveTrees {
				return application.Invalid("Too many active build trees. Cancel one first.")
			}
			units, err := i64(c.Units)
			if err != nil {
				return err
			}
			location, err := i64(c.LocationID)
			if err != nil {
				return err
			}
			kind, character, err := sourceColumns(c.Source)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, insertTree, c.ID, ws.String(), int64(c.Root), units, kind, character, location, int64(now)); err != nil {
				return err
			}
		} else if err := lockTreeGuard(ctx, tx, ws, tree, w.Version); err != nil {
			return err
		}
		var live int64
		if err := tx.QueryRow(ctx, countActive, ws.String()).Scan(&live); err != nil {
			return err
		}
		if live+int64(len(w.Inserts))-int64(len(w.Cancels)) > application.MaxActiveGoals {
			return application.Invalid("Too many active goals. Finish or cancel one first.")
		}
		for _, in := range w.Inserts {
			if err := checkCycle(ctx, tx, ws, "", in.Goal.Product, in.Goal.Lines); err != nil {
				return err
			}
			if err := insertGoalRows(ctx, tx, ws, in.Goal, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, insertTreeGoal, tree, in.Goal.ID, ws.String(), int64(in.Node), int64(in.Depth)); err != nil {
				return err
			}
		}
		for _, e := range w.Edits {
			if err := lockActive(ctx, tx, ws, e.Goal, e.Version); err != nil {
				return err
			}
			if err := editGoalRows(ctx, tx, ws, e.Goal, e.Name, e.Units, e.Lines, now); err != nil {
				return err
			}
		}
		for _, c := range w.Cancels {
			if err := lockActive(ctx, tx, ws, c.Goal, c.Version); err != nil {
				return err
			}
			if err := cancelGoalRows(ctx, tx, c.Goal, now); err != nil {
				return err
			}
			// A goal dropped by a flip leaves the tree; its committed suggestions and receipts stay with
			// the goal. A cancelled tree keeps its goals, so it can still be read.
			if !w.CancelTree {
				if _, err := tx.Exec(ctx, deleteTreeGoal, tree, c.Goal, ws.String()); err != nil {
					return err
				}
			}
		}
		if w.CancelTree {
			if _, err := tx.Exec(ctx, cancelTree, tree); err != nil {
				return err
			}
		}
		if w.Create == nil {
			if _, err := tx.Exec(ctx, bumpTree, tree, int64(now)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Trees reads every tree of the workspace with its goals and picks in one snapshot.
func (s *Store) Trees(ctx context.Context, ws id.Workspace) ([]application.TreeRow, error) {
	var out []application.TreeRow
	err := answer(s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: maxAttempts},
		func(ctx context.Context, tx *pg.Tx) error {
			var err error
			out, err = readTrees(ctx, tx, ws)
			return err
		}))
	return out, err
}

func readTrees(ctx context.Context, tx *pg.Tx, ws id.Workspace) ([]application.TreeRow, error) {
	var out []application.TreeRow
	index := map[string]int{}
	if err := each(ctx, tx, snapTrees, ws, func(r pg.Rows) error {
		var (
			t                              application.TreeRow
			root, units, location, version int64
			kind, state                    string
			character                      *int64
		)
		if err := r.Scan(&t.ID, &root, &units, &kind, &character, &location, &state, &version); err != nil {
			return err
		}
		var err error
		if t.Root, err = typeOf(root); err != nil {
			return err
		}
		if t.Units, err = u64(units); err != nil {
			return err
		}
		if t.LocationID, err = u64(location); err != nil {
			return err
		}
		if t.Version, err = u64(version); err != nil {
			return err
		}
		if t.Source, err = sourceOf(kind, character); err != nil {
			return err
		}
		switch application.TreeState(state) {
		case application.TreeActive, application.TreeCancelled:
			t.State = application.TreeState(state)
		default:
			return fmt.Errorf("tree state %q", state)
		}
		index[t.ID] = len(out)
		out = append(out, t)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := each(ctx, tx, snapTreeGoals, ws, func(r pg.Rows) error {
		var tree string
		var g application.TreeGoalRow
		var node, depth, position int64
		if err := r.Scan(&tree, &g.GoalID, &node, &depth, &position); err != nil {
			return err
		}
		var err error
		if g.Node, err = typeOf(node); err != nil {
			return err
		}
		g.Depth, g.Position = int(depth), int(position)
		if i, ok := index[tree]; ok {
			out[i].Goals = append(out[i].Goals, g)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := each(ctx, tx, snapTreePicks, ws, func(r pg.Rows) error {
		var tree, kind string
		var p application.PickRow
		var node, location, free int64
		var character *int64
		if err := r.Scan(&tree, &node, &kind, &character, &location, &free); err != nil {
			return err
		}
		var err error
		if p.Node, err = typeOf(node); err != nil {
			return err
		}
		src, err := sourceOf(kind, character)
		if err != nil {
			return err
		}
		loc, err := u64(location)
		if err != nil {
			return err
		}
		if p.FreeUnits, err = u64(free); err != nil {
			return err
		}
		p.Key = inventory.GroupKey{Source: src, LocationID: loc, TypeID: p.Node}
		if i, ok := index[tree]; ok {
			out[i].Picks = append(out[i].Picks, p)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// WritePick sets or clears the pilot's pick of a node under the tree's version.
func (s *Store) WritePick(ctx context.Context, ws id.Workspace, tree string, version uint64, node id.Type, p *application.PickRow, now clock.Millis) error {
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockWs(ctx, tx, ws); err != nil {
			return err
		}
		if err := lockTreeGuard(ctx, tx, ws, tree, version); err != nil {
			return err
		}
		if p == nil {
			if _, err := tx.Exec(ctx, deletePicks, tree, ws.String(), []int64{int64(node)}); err != nil {
				return err
			}
		} else {
			kind, character, err := sourceColumns(p.Key.Source)
			if err != nil {
				return err
			}
			location, err := i64(p.Key.LocationID)
			if err != nil {
				return err
			}
			free, err := i64(p.FreeUnits)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, upsertPick, tree, ws.String(), int64(node), kind, character, location, free, int64(now)); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, bumpTree, tree, int64(now))
		return err
	})
}

// DropPicks removes the picks of nodes whose evidence changed. The tree version stays.
func (s *Store) DropPicks(ctx context.Context, ws id.Workspace, tree string, nodes []id.Type) error {
	raw := make([]int64, len(nodes))
	for i, n := range nodes {
		raw[i] = int64(n)
	}
	return s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		_, err := tx.Exec(ctx, deletePicks, tree, ws.String(), raw)
		return err
	})
}

// Settings reads the workspace's hub settings.
func (s *Store) Settings(ctx context.Context, ws id.Workspace) (application.HubSettings, bool, error) {
	var out application.HubSettings
	var found bool
	err := answer(s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: maxAttempts},
		func(ctx context.Context, tx *pg.Tx) error {
			var hubs []int64
			var valuation int64
			var rate *int64
			var profile *string
			err := tx.QueryRow(ctx, getSettings, ws.String()).Scan(&hubs, &valuation, &rate, &profile)
			if errors.Is(err, pg.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			for _, h := range hubs {
				v, err := u64(h)
				if err != nil {
					return err
				}
				out.Hubs = append(out.Hubs, v)
			}
			if out.ValuationHub, err = u64(valuation); err != nil {
				return err
			}
			out.HaulingRate = rate
			if profile != nil {
				out.FacilityProfile = *profile
			}
			return nil
		}))
	return out, found, err
}

// PutSettings replaces the workspace's hub settings.
func (s *Store) PutSettings(ctx context.Context, ws id.Workspace, set application.HubSettings, now clock.Millis) error {
	_, err := s.putSettings(ctx, ws, set, now, putSettings)
	return err
}

// PutDefaultSettings saves the settings only when the workspace has none, so a choice the pilot
// saved in the meantime is never replaced. It says whether it saved them.
func (s *Store) PutDefaultSettings(ctx context.Context, ws id.Workspace, set application.HubSettings, now clock.Millis) (bool, error) {
	return s.putSettings(ctx, ws, set, now, putDefaultSettings)
}

func (s *Store) putSettings(ctx context.Context, ws id.Workspace, set application.HubSettings, now clock.Millis, st pg.Stmt) (bool, error) {
	hubs := make([]int64, len(set.Hubs))
	for i, h := range set.Hubs {
		v, err := i64(h)
		if err != nil {
			return false, answer(err)
		}
		hubs[i] = v
	}
	valuation, err := i64(set.ValuationHub)
	if err != nil {
		return false, answer(err)
	}
	var profile *string
	if set.FacilityProfile != "" {
		profile = &set.FacilityProfile
	}
	var saved bool
	err = s.update(ctx, func(ctx context.Context, tx *pg.Tx) error {
		if err := lockWs(ctx, tx, ws); err != nil {
			return err
		}
		n, err := tx.Exec(ctx, st, ws.String(), hubs, valuation, set.HaulingRate, profile, int64(now))
		saved = n > 0
		return err
	})
	return saved, err
}

// TreeSummaries reads the headers of the workspace's newest trees, newest first.
func (s *Store) TreeSummaries(ctx context.Context, ws id.Workspace, limit int) ([]application.TreeSummary, error) {
	var out []application.TreeSummary
	err := answer(s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: maxAttempts},
		func(ctx context.Context, tx *pg.Tx) error {
			out = nil
			rows, err := tx.Query(ctx, listTrees, ws.String(), limit)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var (
					t                                                       application.TreeSummary
					root, units, location, version, goals, created, updated int64
					kind, state                                             string
					character                                               *int64
				)
				if err := rows.Scan(&t.ID, &root, &units, &kind, &character, &location, &state, &version, &goals, &created, &updated); err != nil {
					return err
				}
				var err error
				if t.Root, err = typeOf(root); err != nil {
					return err
				}
				if t.Units, err = u64(units); err != nil {
					return err
				}
				if t.LocationID, err = u64(location); err != nil {
					return err
				}
				if t.Version, err = u64(version); err != nil {
					return err
				}
				if t.Source, err = sourceOf(kind, character); err != nil {
					return err
				}
				switch application.TreeState(state) {
				case application.TreeActive, application.TreeCancelled:
					t.State = application.TreeState(state)
				default:
					return fmt.Errorf("tree state %q", state)
				}
				t.Goals = int(goals)
				t.CreatedAt, t.UpdatedAt = clock.Millis(created), clock.Millis(updated)
				out = append(out, t)
			}
			return rows.Err()
		}))
	return out, err
}

// ActiveTrees lists every active tree of every workspace.
func (s *Store) ActiveTrees(ctx context.Context) ([]application.TreeRef, error) {
	var out []application.TreeRef
	err := answer(s.db.InTx(ctx, pg.TxOptions{Isolation: pg.RepeatableRead, ReadOnly: true, MaxAttempts: maxAttempts},
		func(ctx context.Context, tx *pg.Tx) error {
			rows, err := tx.Query(ctx, activeTreesAll)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var wsRaw, tree string
				if err := rows.Scan(&wsRaw, &tree); err != nil {
					return err
				}
				ws, err := id.ParseWorkspace(wsRaw)
				if err != nil {
					return err
				}
				out = append(out, application.TreeRef{Workspace: ws, Tree: tree})
			}
			return rows.Err()
		}))
	return out, err
}
