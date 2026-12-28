// Package authority mints verified actors. Only transport adapters that have checked a
// credential (a session cookie, a Discord signature, a job's owner) may import it; the import
// check refuses it in domain and application packages. They receive the actor.Actor alias and
// can read it but never create one.
package authority

import (
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Actor is the verified identity of a request: the workspace its credential belongs to.
// The zero Actor is unauthenticated.
type Actor struct{ ws id.Workspace }

// Mint binds a workspace the caller has already verified server-side.
func Mint(ws id.Workspace) Actor { return Actor{ws} }

func (a Actor) Workspace() id.Workspace { return a.ws }
func (a Actor) IsZero() bool            { return a.ws.IsZero() }
