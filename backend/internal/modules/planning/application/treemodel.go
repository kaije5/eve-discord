package application

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

// Limits of the trees of one workspace (L03 design 4.6).
const MaxActiveTrees = 10

// MaxListedTrees bounds the list of a workspace's trees. Cancelled trees are kept, so the list
// shows the newest this many.
const MaxListedTrees = 50

// TreeState is where a tree stands. The values are the wire names.
type TreeState string

const (
	TreeActive    TreeState = "active"
	TreeCancelled TreeState = "cancelled"
)

// ---- stored rows

// TreeGoalRow ties a goal to its tree: the node it builds, its depth and its place in the creation
// order (leaves first, from 1).
type TreeGoalRow struct {
	GoalID   string
	Node     id.Type
	Depth    int
	Position int
}

// PickRow is the pilot's override of the stock group that supplies a node, with the free units
// of that group when it was made.
type PickRow struct {
	Node      id.Type
	Key       inventory.GroupKey
	FreeUnits uint64
}

// TreeRow is a tree as stored.
type TreeRow struct {
	ID         string
	Root       id.Type
	Units      uint64
	Source     inventory.Source
	LocationID uint64
	State      TreeState
	Version    uint64
	Goals      []TreeGoalRow
	Picks      []PickRow
}

// NewTreeRow is a tree to insert.
type NewTreeRow struct {
	ID         string
	Root       id.Type
	Units      uint64
	Source     inventory.Source
	LocationID uint64
}

// TreeGoalInsert is a goal to create for a node, in creation order.
type TreeGoalInsert struct {
	Goal  NewGoalRow
	Node  id.Type
	Depth int
}

// GoalEditWrite replaces the header and lines of a goal under the goal's version.
type GoalEditWrite struct {
	Goal    string
	Version uint64
	Name    string
	Units   uint64
	Lines   []LineSpec
}

// GoalCancelWrite cancels a goal under the goal's version.
type GoalCancelWrite struct {
	Goal    string
	Version uint64
}

// TreeWrite is everything one tree change writes, in one transaction: a new tree row or the guard
// of an existing one, new goals leaves-first, edits and cancels of existing goals, and the picks to
// drop. A guard that no longer holds answers ErrConflict and nothing is written.
type TreeWrite struct {
	// Create inserts the tree at version 1. Otherwise Tree and Version name the tree and the version
	// the caller computed this from.
	Create  *NewTreeRow
	Tree    string
	Version uint64
	Inserts []TreeGoalInsert
	Edits   []GoalEditWrite
	Cancels []GoalCancelWrite
	// CancelTree marks the tree cancelled.
	CancelTree bool
}

// TreeSummary is the header of a tree for the list: no goals, picks or prices. Goals counts the
// goals the tree made (the root and every part built).
type TreeSummary struct {
	ID         string
	Root       id.Type
	Units      uint64
	Source     inventory.Source
	LocationID uint64
	State      TreeState
	Version    uint64
	Goals      int
	CreatedAt  clock.Millis
	UpdatedAt  clock.Millis
}
