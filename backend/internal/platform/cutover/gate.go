package cutover

import (
	"context"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// ErrNotComplete means the database has no completion marker: the cutover never finished (or
// never ran), so no Go worker may start on it.
var ErrNotComplete = errors.New("the cutover has not completed on this database")

// ErrNamespaceMismatch means the marker binds the database to a different Redis namespace than
// the one configured, so the Go services would run on a namespace the reset did not prepare.
var ErrNamespaceMismatch = errors.New("the Redis namespace is not the one the cutover recorded")

// RequireComplete is the start gate of the Go services. It succeeds only when the completion
// marker exists and names namespace. The marker is the last write of the cutover, so a crash at
// any earlier point leaves this failing.
func RequireComplete(ctx context.Context, url secret.Secret, namespace string) error {
	conn, err := connect(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var present bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('cutover.marker') IS NOT NULL`).Scan(&present); err != nil {
		return fmt.Errorf("cutover: look for the marker: %w", err)
	}
	if !present {
		return ErrNotComplete
	}
	var recorded *string
	if err := conn.QueryRow(ctx, `SELECT (SELECT redis_namespace FROM cutover.marker)`).Scan(&recorded); err != nil {
		return fmt.Errorf("cutover: read the marker: %w", err)
	}
	switch {
	case recorded == nil:
		return ErrNotComplete
	case *recorded != namespace:
		return ErrNamespaceMismatch
	}
	return nil
}
