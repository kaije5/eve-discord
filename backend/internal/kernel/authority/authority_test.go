package authority_test

import (
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

func TestActorCarriesOnlyTheVerifiedWorkspace(t *testing.T) {
	ws, _ := id.ParseWorkspace(strings.Repeat("a", 32))
	var a actor.Actor = authority.Mint(ws)
	if a.Workspace() != ws {
		t.Fatal("workspace")
	}
	if a.IsZero() {
		t.Fatal("minted actor is not zero")
	}
	var none actor.Actor
	if !none.IsZero() {
		t.Fatal("the zero actor is unauthenticated, never an empty workspace")
	}
}
