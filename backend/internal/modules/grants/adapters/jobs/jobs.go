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
	"io"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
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

const (
	// RotateJobType is the contracted job type of the maintenance run.
	RotateJobType = "grants.rotate_keys"
	// RotateScheduleKey names the schedule that fires it.
	RotateScheduleKey = "grants-rotate-keys"
	// RotateInterval is how often credentials of another key are looked for and owed purges retried.
	RotateInterval = time.Hour
	rotateTimeout  = 120 * time.Second
)

// Maintainer is what the handler needs from the maintenance: one pass of key rotation and purge
// retries.
type Maintainer interface {
	Run(ctx context.Context) (application.RotationReport, error)
}

// strictEmpty accepts exactly one JSON object with no members.
func strictEmpty(raw []byte) bool {
	if t := bytes.TrimSpace(raw); len(t) == 0 || t[0] != '{' {
		return false // null is not an object
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var p struct{}
	if err := dec.Decode(&p); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

// RotateRegistration registers grants.rotate_keys on the Maintenance queue, one run at a time. The
// run re-seals credentials of another key and retries owed purges; it works whatever the grants and
// import switches say, because a credential or an owed purge that exists must still be looked after.
// A failure is transient: the next run, or the retry, does the rest.
func RotateRegistration(m Maintainer) jobs.Registration {
	return jobs.Registration{
		Type: RotateJobType, Queue: jobs.Maintenance, Min: 1, Current: 1,
		Options: jobs.Options{Timeout: rotateTimeout, Concurrency: 1},
		Handler: func(ctx context.Context, _ jobs.JobContext, env job.Envelope) error {
			if !strictEmpty(env.Payload) {
				return invalidRotate()
			}
			if _, err := m.Run(ctx); err != nil {
				return fault.New(fault.TransientInfra, "grants maintenance did not finish")
			}
			return nil
		},
	}
}

func invalidRotate() error { return fault.New(fault.Validation, "malformed "+RotateJobType+" payload") }

// EnsureSchedule makes sure the maintenance run is scheduled hourly. Safe at every start: an
// existing schedule keeps its place and only its interval is brought back to the current one.
func EnsureSchedule(ctx context.Context, db jobstore.DB, now clock.Millis) error {
	spec := jobstore.ScheduleSpec{Key: RotateScheduleKey, Queue: jobs.Maintenance, JobType: RotateJobType, SchemaVersion: 1,
		Payload: []byte(`{}`), Interval: RotateInterval, FirstRunAt: now}
	added, err := jobstore.InsertScheduleIfAbsent(ctx, db, spec, now)
	if err != nil {
		return err
	}
	if !added {
		return jobstore.SetScheduleInterval(ctx, db, RotateScheduleKey, RotateInterval, now)
	}
	return nil
}
