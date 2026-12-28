// Package actor is what domain and application code see of a verified identity. It has no
// constructor: actors come from internal/kernel/authority, which those layers may not import.
package actor

import "github.com/kaije5/eve-discord/backend/internal/kernel/authority"

// Actor identifies the verified workspace of a request. Every use case takes one and derives the
// workspace from it, never from a request field.
type Actor = authority.Actor
