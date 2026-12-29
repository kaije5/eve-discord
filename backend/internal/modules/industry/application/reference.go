package application

import (
	"context"
	"errors"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
)

// RecipeOutcome is what a recipe check did.
type RecipeOutcome struct {
	Kind RecipeOutcomeKind
	// Recipes is how many were loaded, for RecipesLoaded.
	Recipes int
}

// RecipeOutcomeKind says how a recipe check ended.
type RecipeOutcomeKind uint8

const (
	// RecipesUnchanged: the stored table version is already the current one; nothing was downloaded.
	RecipesUnchanged RecipeOutcomeKind = iota + 1
	// RecipesNotInRelease: the release has no blueprints table; the stored snapshot stays.
	RecipesNotInRelease
	RecipesLoaded
)

func storeFailure(err error) error {
	if err == nil || fault.IsCancellation(err) {
		return err
	}
	var f *fault.Error
	if errors.As(err, &f) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, "the industry reference data could not be saved", err)
}

// RecipeSync is the daily check that keeps the SDE recipe snapshot current: a download happens only
// when the table's version changed, and an empty table never replaces what is stored.
type RecipeSync struct {
	feed  RecipeFeed
	store FillStore
	clk   clock.Clock
}

// NewRecipeSync returns the check.
func NewRecipeSync(feed RecipeFeed, store FillStore, clk clock.Clock) *RecipeSync {
	return &RecipeSync{feed: feed, store: store, clk: clk}
}

// RunOnce checks and, if needed, reloads the snapshot.
func (r *RecipeSync) RunOnce(ctx context.Context) (RecipeOutcome, error) {
	_, version, ok, err := r.feed.Version(ctx)
	if err != nil {
		return RecipeOutcome{}, err
	}
	if !ok {
		return RecipeOutcome{Kind: RecipesNotInRelease}, nil
	}
	stored, have, err := r.store.SDEState(ctx)
	if err != nil {
		return RecipeOutcome{}, storeFailure(err)
	}
	if have && stored.TableVersion == version {
		if err := r.store.ConfirmSDEVersion(ctx, version, r.clk.Now()); err != nil {
			return RecipeOutcome{}, storeFailure(err)
		}
		return RecipeOutcome{Kind: RecipesUnchanged}, nil
	}
	fetched, err := r.feed.Fetch(ctx)
	if err != nil {
		return RecipeOutcome{}, err
	}
	if len(fetched.Recipes) == 0 {
		// A release that lost every recipe is a broken download, not a real change.
		return RecipeOutcome{}, fault.New(fault.UpstreamProtocol, "the SDE blueprints table has no usable recipe")
	}
	if _, err := r.store.ReplaceSDERecipes(ctx, fetched.ReleaseID, fetched.TableVersion, fetched.Recipes, r.clk.Now()); err != nil {
		return RecipeOutcome{}, storeFailure(err)
	}
	return RecipeOutcome{Kind: RecipesLoaded, Recipes: len(fetched.Recipes)}, nil
}

// CostOutcome is what a cost refresh loaded.
type CostOutcome struct {
	Systems, Prices int
	// Skipped counts rows ESI sent that were not usable.
	Skipped int
}

// CostRefresh is the hourly refresh of cost indices and adjusted prices. A run that cannot read
// both lists replaces nothing, and an empty list never wipes what is stored.
type CostRefresh struct {
	feed  CostFeed
	store FillStore
	clk   clock.Clock
}

// NewCostRefresh returns the refresh.
func NewCostRefresh(feed CostFeed, store FillStore, clk clock.Clock) *CostRefresh {
	return &CostRefresh{feed: feed, store: store, clk: clk}
}

// RunOnce reads both lists and replaces the stored cost data.
func (c *CostRefresh) RunOnce(ctx context.Context) (CostOutcome, error) {
	systems, err := c.feed.Systems(ctx)
	if err != nil {
		return CostOutcome{}, err
	}
	prices, err := c.feed.Prices(ctx)
	if err != nil {
		return CostOutcome{}, err
	}
	if len(systems.Rows) == 0 || len(prices.Rows) == 0 {
		return CostOutcome{}, fault.New(fault.UpstreamProtocol, "ESI sent an empty cost index or price list")
	}
	if err := c.store.ReplaceCostData(ctx, systems.Rows, prices.Rows, systems.ObservedAt, prices.ObservedAt, c.clk.Now()); err != nil {
		return CostOutcome{}, storeFailure(err)
	}
	return CostOutcome{Systems: len(systems.Rows), Prices: len(prices.Rows), Skipped: systems.SkippedInvalid + prices.SkippedInvalid}, nil
}
