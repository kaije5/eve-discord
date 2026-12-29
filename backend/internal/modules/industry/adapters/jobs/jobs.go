// Package jobs is the worker entry point of industry's reference data (L01, ADR 0038): the daily
// SDE recipe check (IndustryRecipeCheck) and the hourly cost index and adjusted price refresh
// (IndustryCostRefresh), both from schedules on the maintenance queue.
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
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/jobs"
	jobstore "github.com/kaije5/eve-discord/backend/internal/platform/jobs/pgstore"
)

const (
	RecipeCheckType = "IndustryRecipeCheck"
	CostRefreshType = "IndustryCostRefresh"
	// RecipeScheduleKey and CostScheduleKey name the schedules.
	RecipeScheduleKey = "industry-recipe-check"
	CostScheduleKey   = "industry-cost-refresh"
	// RecipeInterval: the recipe table changes a few times a year; a daily look at its version is
	// plenty.
	RecipeInterval = 24 * time.Hour
	// CostInterval: ESI caches both public lists for about an hour.
	CostInterval = time.Hour
	// timeout: the recipe table is a few megabytes; five minutes covers a slow link.
	timeout = 300 * time.Second
)

// Recipes is what the recipe handler needs; nil when that feed is switched off.
type Recipes interface {
	RunOnce(ctx context.Context) (application.RecipeOutcome, error)
}

// Costs is what the cost handler needs; nil when that feed is switched off.
type Costs interface {
	RunOnce(ctx context.Context) (application.CostOutcome, error)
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

func options() jobs.Options { return jobs.Options{Timeout: timeout, Concurrency: 1} }

// Registrations returns both handlers. A nil feed is switched off: its handler still accepts old
// ticks and does nothing, so turning a feed off never leaves a failing schedule behind.
func Registrations(recipes Recipes, costs Costs, log *slog.Logger) []jobs.Registration {
	return []jobs.Registration{
		{
			Type: RecipeCheckType, Queue: jobs.Maintenance, Min: 1, Current: 1, Options: options(),
			Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
				if !strictEmpty(env.Payload) {
					return fault.New(fault.Validation, "malformed "+RecipeCheckType+" payload")
				}
				if recipes == nil {
					return nil
				}
				out, err := recipes.RunOnce(ctx)
				if err != nil {
					return err
				}
				log.Info("industry recipe check done", "correlation_id", jc.CorrelationID,
					"outcome", out.Kind, "recipes", out.Recipes)
				return nil
			},
		},
		{
			Type: CostRefreshType, Queue: jobs.Maintenance, Min: 1, Current: 1, Options: options(),
			Handler: func(ctx context.Context, jc jobs.JobContext, env job.Envelope) error {
				if !strictEmpty(env.Payload) {
					return fault.New(fault.Validation, "malformed "+CostRefreshType+" payload")
				}
				if costs == nil {
					return nil
				}
				out, err := costs.RunOnce(ctx)
				if err != nil {
					return err
				}
				log.Info("industry cost data refreshed", "correlation_id", jc.CorrelationID,
					"systems", out.Systems, "prices", out.Prices, "skipped", out.Skipped)
				return nil
			},
		},
	}
}

func ensure(ctx context.Context, db jobstore.DB, now clock.Millis, key, jobType string, every time.Duration) error {
	spec := jobstore.ScheduleSpec{Key: key, Queue: jobs.Maintenance, JobType: jobType, SchemaVersion: 1,
		Payload: []byte(`{}`), Interval: every, FirstRunAt: now}
	added, err := jobstore.InsertScheduleIfAbsent(ctx, db, spec, now)
	if err != nil {
		return err
	}
	if !added {
		return jobstore.SetScheduleInterval(ctx, db, key, every, now)
	}
	return nil
}

// EnsureSchedules makes sure the enabled runs are scheduled. Safe to run at every start: an
// existing schedule keeps its place and only its interval is brought back to the current one.
func EnsureSchedules(ctx context.Context, db jobstore.DB, now clock.Millis, recipesEnabled, costsEnabled bool) error {
	if recipesEnabled {
		if err := ensure(ctx, db, now, RecipeScheduleKey, RecipeCheckType, RecipeInterval); err != nil {
			return err
		}
	}
	if costsEnabled {
		return ensure(ctx, db, now, CostScheduleKey, CostRefreshType, CostInterval)
	}
	return nil
}
