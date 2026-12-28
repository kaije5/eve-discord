// Package actors gives tests verified actors without importing the minting package directly.
package actors

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// For returns an actor for a 32-hex workspace id, failing the test on a malformed id.
func For(tb testing.TB, workspace string) actor.Actor {
	tb.Helper()
	return authority.Mint(Workspace(tb, workspace))
}

// Workspace parses a workspace id, failing the test on a malformed one.
func Workspace(tb testing.TB, workspace string) id.Workspace {
	tb.Helper()
	w, err := id.ParseWorkspace(workspace)
	if err != nil {
		tb.Fatal(err)
	}
	return w
}
