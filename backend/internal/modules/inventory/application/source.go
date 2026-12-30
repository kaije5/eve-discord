package application

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/grantsync"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

const (
	// AssetsFeature is the grant feature that lets the workspace read a character's assets.
	AssetsFeature = "assets"
	// AssetsScope is the one ESI scope that feature needs.
	AssetsScope = "esi-assets.read_assets.v1"
	// SourceName names the sync source; the grants runner schedules it per grant.
	SourceName = "assets"
	// SyncInterval is how often a character's assets are read. ESI caches them for an hour; the
	// grants runner waits for that expiry, never less than half this interval.
	SyncInterval = time.Hour
)

// Fetched is one complete read of a character's assets, without ESI types.
type Fetched struct {
	Rows []domain.AssetRow
	// ObservedAt is when ESI generated the list; nil when it did not say.
	ObservedAt *clock.Millis
	// Expires is when ESI's cache of the list ends (the first page's Expires); nil when it did not say.
	Expires *clock.Millis
	// SkippedInvalid counts rows dropped for missing or malformed fields.
	SkippedInvalid uint32
}

// AssetsAPI reads a character's assets. A failure carries its fault class (rate limit, refused
// token, outage); the source passes it on unchanged. A partial read is an error, never a result.
type AssetsAPI interface {
	CharacterAssets(ctx context.Context, ch id.Character, token secret.Secret) (Fetched, error)
}

// AssetsSource is the grants runner's view of inventory: it reads a character's assets with the
// grant's access token, resolves and groups them and publishes them as one snapshot.
type AssetsSource struct {
	api   AssetsAPI
	cats  TypeCategories
	store SnapshotStore
	clock clock.Clock
}

// NewAssetsSource builds the source.
func NewAssetsSource(api AssetsAPI, cats TypeCategories, store SnapshotStore, c clock.Clock) *AssetsSource {
	return &AssetsSource{api: api, cats: cats, store: store, clock: c}
}

// Name is the source's name in a sync job.
func (*AssetsSource) Name() string { return SourceName }

// Feature is the grant feature the source needs.
func (*AssetsSource) Feature() string { return AssetsFeature }

// Interval is how often the grants scheduler runs this source for a connected character.
func (*AssetsSource) Interval() time.Duration { return SyncInterval }

// Sync reads, resolves and publishes. Nothing is published unless every step succeeded; the
// previous snapshot stays until then. The report carries ESI's cache expiry.
func (s *AssetsSource) Sync(ctx context.Context, a actor.Actor, ch id.Character, token secret.Secret) (grantsync.Report, error) {
	fetched, err := s.api.CharacterAssets(ctx, ch, token)
	if err != nil {
		return grantsync.Report{}, err
	}
	types := make([]id.Type, 0, len(fetched.Rows))
	for _, r := range fetched.Rows {
		types = append(types, r.TypeID)
	}
	slices.Sort(types)
	types = slices.Compact(types)
	// One lookup for every distinct type. A failure ends the run: publishing without categories
	// would silently turn every loose module and blueprint into "not counted" until the next sync.
	categories, err := s.cats.Categories(ctx, types)
	if err != nil {
		if fault.IsCancellation(err) {
			return grantsync.Report{}, err
		}
		return grantsync.Report{}, fault.Wrap(fault.TransientInfra, "item categories are temporarily unavailable", err)
	}
	resolved, stats := domain.Resolve(fetched.Rows, categories)
	slog.Info("asset chains resolved",
		"assets", len(fetched.Rows),
		"structure_roots", stats.StructureRoots,
		"missing_parent", stats.MissingParent,
		"unknown_flag", stats.UnknownFlag,
		"missing_parent_flags", stats.MissingParentFlags,
		"unknown_flags", stats.UnknownFlags)
	now := s.clock.Now()
	err = s.store.Commit(ctx, SnapshotCommit{
		Workspace: a.Workspace(), Character: ch, ObservedAt: fetched.ObservedAt, Now: now,
		SkippedInvalid: fetched.SkippedInvalid, Groups: domain.Group(resolved),
	})
	switch {
	case err == nil:
		return grantsync.Report{NextEligibleIn: grantsync.Until(fetched.Expires, now)}, nil
	case errors.Is(err, ErrWorkspaceGone):
		slog.Info("asset sync dropped: the workspace was erased meanwhile")
		return grantsync.Report{}, nil
	case fault.IsCancellation(err):
		return grantsync.Report{}, fault.Ambiguous(err)
	}
	return grantsync.Report{}, fault.Wrap(fault.TransientInfra, "stock is temporarily unavailable", err)
}

// Eraser is inventory's part of every deletion path: the workspace eraser, the character removal
// listener and the grants purger. All three are idempotent and work with the feature switched off.
type Eraser struct{ store SnapshotStore }

// NewEraser builds the deletion hooks.
func NewEraser(store SnapshotStore) *Eraser { return &Eraser{store: store} }

func transient(err error, safe string) error {
	if err == nil {
		return nil
	}
	if fault.IsCancellation(err) {
		return err
	}
	return fault.Wrap(fault.TransientInfra, safe, err)
}

// Module names the eraser in the accounts deletion log.
func (*Eraser) Module() string { return "inventory" }

// EraseWorkspace deletes everything the workspace has in inventory and returns the rows removed.
func (e *Eraser) EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error) {
	n, err := e.store.EraseWorkspace(ctx, ws)
	return n, transient(err, "stock could not be erased")
}

// CharacterRemoved drops the character's snapshots and reservations: the stock they held no
// longer belongs to the workspace. Manual stock, aliases and floors stay.
func (e *Eraser) CharacterRemoved(ctx context.Context, ws id.Workspace, ch id.Character) error {
	return transient(e.store.RemoveCharacter(ctx, ws, ch), "stock could not be removed")
}

// Name names the purger for the grants log.
func (*Eraser) Name() string { return "inventory" }

// Purge removes the character's imported snapshots after its grant was disconnected, when that
// grant had the assets feature. Reservations stay: a disconnect is not a removal.
func (e *Eraser) Purge(ctx context.Context, ws id.Workspace, ch id.Character, features []string) error {
	if !slices.Contains(features, AssetsFeature) {
		return nil
	}
	return transient(e.store.PurgeCharacter(ctx, ws, ch), "imported stock could not be removed")
}

// Observations tells another module when a character's assets were last observed, so a settled
// contract is reviewed only against a fresh asset read.
type Observations struct{ store SnapshotStore }

// NewObservations builds the read.
func NewObservations(store SnapshotStore) *Observations { return &Observations{store} }

// Latest is ESI's own generation time of the character's latest snapshot when it sent one, else the
// commit time; found is false when the character has no snapshot.
func (o *Observations) Latest(ctx context.Context, ws id.Workspace, ch id.Character) (clock.Millis, bool, error) {
	at, found, err := o.store.LatestObservation(ctx, ws, ch)
	if err != nil {
		return 0, false, transient(err, "asset snapshot lookup failed")
	}
	return at, found, nil
}
