// Package jobs is the worker entry point of the grants module: the handler of the grants.sync job
// (contracts/messages/grants.sync). The payload names a grant, never a workspace: the actor the use
// case runs for is minted here from the workspace the grant row belongs to, so a forged or stale
// payload cannot reach another workspace's credential.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
)

// SyncJobType is the contracted job type.
const SyncJobType = "grants.sync"

// Service is what the handler needs from the grants use cases.
type Service interface {
	Lookup(ctx context.Context, g id.Grant) (domain.Grant, error)
	SyncGrant(ctx context.Context, a actor.Actor, g id.Grant, source string, expectedGen int64) error
}

type syncPayload struct {
	GrantID    string `json:"grant_id"`
	Source     string `json:"source"`
	Generation *int64 `json:"expected_generation"`
}

func invalid() error { return fault.New(fault.Validation, "malformed grants.sync payload") }

// SyncHandler runs one source for one grant. Work that no longer applies (the grant is gone,
// replaced or needs consent again) finishes without error: retrying cannot make it valid.
func SyncHandler(svc Service) jobs.Handler {
	return func(ctx context.Context, _ jobs.JobContext, env job.Envelope) error {
		var p syncPayload
		dec := json.NewDecoder(bytes.NewReader(env.Payload))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil || p.Source == "" || p.Generation == nil || *p.Generation < 0 {
			return invalid()
		}
		gid, err := id.ParseGrant(p.GrantID)
		if err != nil {
			return invalid()
		}
		g, err := svc.Lookup(ctx, gid)
		if err != nil {
			return outcome(err)
		}
		return outcome(svc.SyncGrant(ctx, authority.Mint(g.Workspace), gid, p.Source, *p.Generation))
	}
}

// outcome maps a use-case result to the job system's classes.
func outcome(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrStale), errors.Is(err, domain.ErrNeedsReauth):
		slog.Info("grants.sync dropped: the grant no longer applies")
		return nil
	case errors.Is(err, domain.ErrBusy), errors.Is(err, domain.ErrUnavailable):
		return fault.New(fault.TransientInfra, "grants temporarily unavailable")
	default:
		return err
	}
}

// SyncRegistration registers grants.sync on the AuthRefresh queue.
func SyncRegistration(svc Service) jobs.Registration {
	return jobs.Registration{Type: SyncJobType, Queue: jobs.AuthRefresh, Min: 1, Current: 1, Handler: SyncHandler(svc)}
}
