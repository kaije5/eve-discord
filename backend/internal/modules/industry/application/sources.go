package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
)

// The two grant features of industry (ADR 0038). Each has its own scopes, so consent asks only for
// what the pilot enabled.
const (
	IndustryFeature = "industry"
	SkillsFeature   = "industry_skills"
	BlueprintsScope = "esi-characters.read_blueprints.v1"
	JobsScope       = "esi-industry.read_character_jobs.v1"
	SkillsScope     = "esi-skills.read_skills.v1"
	StandingsScope  = "esi-characters.read_standings.v1"
	// IndustryInterval: ESI caches blueprints for an hour; half an hour keeps a finished job from
	// waiting long.
	IndustryInterval = 30 * time.Minute
	SkillsInterval   = 6 * time.Hour
)

// complete refuses a list with unreadable rows: it would pass for complete, and a missing skill
// reads as level zero. The previous data stays and the next run tries again.
func complete(what string, skipped int) error {
	if skipped == 0 {
		return nil
	}
	return fault.New(fault.TransientInfra, fmt.Sprintf("ESI sent %d unreadable %s rows; keeping the previous list", skipped, what))
}

// storeFault classifies a store failure of a sync commit.
func storeFault(err error) error {
	var invalid *industry.InvalidError
	switch {
	case err == nil:
		return nil
	case fault.IsCancellation(err):
		return err
	case errors.Is(err, industry.ErrNotFound):
		// The workspace is gone: retrying cannot help and must not recreate anything.
		return fault.New(fault.MissingData, "the workspace no longer exists")
	case errors.As(err, &invalid):
		// Retrying cannot make room or fix a value; surface it instead of looping.
		return fault.New(fault.PermanentInfra, invalid.Message)
	}
	var f *fault.Error
	if errors.As(err, &f) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "the industry data could not be saved", err)
}

func connected(ctx context.Context, g Guard, ws id.Workspace, ch id.Character, feature string) error {
	ok, err := g.Connected(ctx, ws, ch, feature)
	if err != nil {
		if fault.IsCancellation(err) {
			return err
		}
		return fault.Wrap(fault.TransientInfra, "the grant could not be checked", err)
	}
	if !ok {
		return fault.New(fault.Authorization, "the character is no longer connected")
	}
	return nil
}

// IndustrySource reads a character's blueprints and live jobs (feature "industry"). A run stages
// both lists or fails; a failed run leaves the previous observations.
type IndustrySource struct {
	api   IndustryAPI
	store FillStore
	guard Guard
	clk   clock.Clock
}

// NewIndustrySource returns the source.
func NewIndustrySource(api IndustryAPI, store FillStore, guard Guard, clk clock.Clock) *IndustrySource {
	return &IndustrySource{api: api, store: store, guard: guard, clk: clk}
}

func (*IndustrySource) Name() string    { return "industry" }
func (*IndustrySource) Feature() string { return IndustryFeature }

// Interval is how often the grants scheduler runs this source.
func (*IndustrySource) Interval() time.Duration { return IndustryInterval }

// Sync implements grants' Source.
func (s *IndustrySource) Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (grantsync.Report, error) {
	bps, err := s.api.Blueprints(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	if err := complete("blueprint", bps.SkippedInvalid); err != nil {
		return grantsync.Report{}, err
	}
	jobs, err := s.api.Jobs(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	if err := complete("job", jobs.SkippedInvalid); err != nil {
		return grantsync.Report{}, err
	}
	if err := connected(ctx, s.guard, a.Workspace(), ch, IndustryFeature); err != nil {
		return grantsync.Report{}, err
	}
	now := s.clk.Now()
	if err := storeFault(s.store.ReplaceIndustry(ctx, a.Workspace(), ch, now,
		Observed[BlueprintObs]{ObservedAt: bps.ObservedAt, Rows: bps.Rows},
		Observed[JobObs]{ObservedAt: jobs.ObservedAt, Rows: jobs.Rows})); err != nil {
		return grantsync.Report{}, err
	}
	return grantsync.Report{NextEligibleIn: grantsync.Until(grantsync.Later(bps.Expires, jobs.Expires), now)}, nil
}

// SkillsSource reads a character's skills and standings (feature "industry_skills").
type SkillsSource struct {
	api   SkillsAPI
	store FillStore
	guard Guard
	clk   clock.Clock
}

// NewSkillsSource returns the source.
func NewSkillsSource(api SkillsAPI, store FillStore, guard Guard, clk clock.Clock) *SkillsSource {
	return &SkillsSource{api: api, store: store, guard: guard, clk: clk}
}

func (*SkillsSource) Name() string    { return "industry_skills" }
func (*SkillsSource) Feature() string { return SkillsFeature }

// Interval is how often the grants scheduler runs this source.
func (*SkillsSource) Interval() time.Duration { return SkillsInterval }

// Sync implements grants' Source.
func (s *SkillsSource) Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (grantsync.Report, error) {
	skills, err := s.api.Skills(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	if err := complete("skill", skills.SkippedInvalid); err != nil {
		return grantsync.Report{}, err
	}
	standings, err := s.api.Standings(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	if err := complete("standing", standings.SkippedInvalid); err != nil {
		return grantsync.Report{}, err
	}
	if err := connected(ctx, s.guard, a.Workspace(), ch, SkillsFeature); err != nil {
		return grantsync.Report{}, err
	}
	now := s.clk.Now()
	if err := storeFault(s.store.ReplaceSkillsAndStandings(ctx, a.Workspace(), ch, now,
		Observed[SkillObs]{ObservedAt: skills.ObservedAt, Rows: skills.Rows},
		Observed[StandingObs]{ObservedAt: standings.ObservedAt, Rows: standings.Rows})); err != nil {
		return grantsync.Report{}, err
	}
	return grantsync.Report{NextEligibleIn: grantsync.Until(grantsync.Later(skills.Expires, standings.Expires), now)}, nil
}
