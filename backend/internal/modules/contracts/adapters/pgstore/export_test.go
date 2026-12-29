package pgstore

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
)

// ListWithHook is List with a function that runs between the read of the obligations and the
// read of their items and evidence, to let a test commit a change at that moment.
func ListWithHook(s *Store, ctx context.Context, ws id.Workspace, hook func()) ([]application.Obligation, error) {
	return s.list(ctx, ws, hook)
}
