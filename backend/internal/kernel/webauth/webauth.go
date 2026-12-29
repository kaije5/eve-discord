// Package webauth is how a module's HTTP adapter learns who a browser request acts for. The
// accounts module implements it: one place checks the session cookie, the session's life, the
// workspace's existence, the Origin and the anti-forgery token, and every other module's browser
// routes depend on this interface and on nothing else about sessions.
package webauth

import (
	"net/http"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
)

// Authenticator resolves the actor of a browser request. When it refuses it has already written
// the response (401 unauthenticated, 403 forbidden or 503 unavailable, with the stale session
// cookie cleared where the session is dead) and the caller must write nothing more.
type Authenticator interface {
	// Read authenticates a request that changes nothing.
	Read(w http.ResponseWriter, r *http.Request) (actor.Actor, bool)
	// Mutate authenticates a state-changing request: the same Origin and anti-forgery checks
	// as a sign-out, then the session.
	Mutate(w http.ResponseWriter, r *http.Request) (actor.Actor, bool)
}
