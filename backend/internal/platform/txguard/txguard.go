// Package txguard keeps network calls out of database transactions. The transaction runner marks
// the context it hands to the transaction body; every adapter that talks to the network (Redis,
// HTTP clients) refuses to run on a marked context. A transaction that waits on a remote service
// holds locks and a connection for as long as the service takes, and a retry of the transaction
// would repeat the call; both are avoided by making the call impossible, not by convention.
package txguard

import (
	"context"
	"errors"
	"fmt"
)

type key struct{}

// ErrInTransaction is returned by Refuse for a context that belongs to a database transaction.
var ErrInTransaction = errors.New("network call inside a database transaction")

// Mark returns ctx marked as belonging to a database transaction.
func Mark(ctx context.Context) context.Context { return context.WithValue(ctx, key{}, true) }

// Unmark returns a context that is no longer inside a transaction, with the same deadline and
// cancellation. Use it for work that follows the commit.
func Unmark(ctx context.Context) context.Context { return context.WithValue(ctx, key{}, false) }

// In reports whether ctx belongs to a database transaction.
func In(ctx context.Context) bool {
	v, _ := ctx.Value(key{}).(bool)
	return v
}

// Refuse returns an error naming op when ctx is inside a transaction, and nil otherwise.
func Refuse(ctx context.Context, op string) error {
	if In(ctx) {
		return fmt.Errorf("%s: %w", op, ErrInTransaction)
	}
	return nil
}
