package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
)

// SyncScheduleKey names the catalog refresh schedule (the reference's SDE_SYNC_KEY).
const SyncScheduleKey = "sde-sync"

// syncTimeout covers a slow download of the seven tables, as in the reference.
const syncTimeout = 300 * time.Second

// CatalogImporter is what the handler needs from the import use case.
type CatalogImporter interface {
	Import(ctx context.Context) (application.CatalogOutcome, error)
}

// strictEmpty accepts exactly one JSON object with no members (contracts/messages/SyncStaticData).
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

// SyncRegistration registers SyncStaticData on the static-data queue: one run at a time, five
// minutes at most. A failure is returned unchanged, so the job system retries by its category (a
// bad release or a down host is retried later; the catalog stays as it was).
func SyncRegistration(i CatalogImporter, log *slog.Logger) jobs.Registration {
	return jobs.Registration{
		Type: application.SyncStaticDataType, Queue: jobs.StaticData, Min: 1, Current: 1,
		Options: jobs.Options{Timeout: syncTimeout, Concurrency: 1},
		Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
			if !strictEmpty(env.Payload) {
				return fault.New(fault.Validation, "malformed "+application.SyncStaticDataType+" payload")
			}
			out, err := i.Import(ctx)
			if err != nil {
				return err
			}
			if out.Imported {
				log.Info("static data imported", "correlation_id", jc.CorrelationID, "release", out.Release,
					"types", out.Types, "regions", out.Regions, "stations", out.Stations)
			} else {
				log.Info("static data unchanged", "correlation_id", jc.CorrelationID, "release", out.Release)
			}
			return nil
		},
	}
}

// EnsureSyncSchedule makes sure the catalog refresh is scheduled and due at once, as the
// reference does at every start: the stored fingerprint makes a run with nothing new a single
// small request, and a first start or a cleared release loads the catalog without waiting a day.
// The schedule is rewritten whole, so a changed interval takes effect.
func EnsureSyncSchedule(ctx context.Context, db jobstore.SchedDB, now clock.Millis, every time.Duration) error {
	return jobstore.NewSchedules(db).Upsert(ctx, jobstore.ScheduleSpec{
		Key: SyncScheduleKey, Queue: jobs.StaticData, JobType: application.SyncStaticDataType, SchemaVersion: 1,
		Payload: json.RawMessage(`{}`), Interval: every, FirstRunAt: now}, now)
}
