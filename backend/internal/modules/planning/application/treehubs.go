package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// JitaStation is the Jita 4-4 station: the hub that values owned stock when it is a default hub.
const JitaStation uint64 = 60003760

// defaultHubStations are the five trade hubs of the L03 spec ("default Jita, Amarr, Dodixie, Rens,
// Hek") by NPC station id. The static data names stations "system - owner", so two stations can
// share a name (Jita has two) and a name cannot find a hub; the ids are fixed (ADR 0046).
var defaultHubStations = [...]uint64{JitaStation, 60008494, 60011866, 60004588, 60005686}

// DefaultHubStations is the station id of each default hub, Jita first.
func DefaultHubStations() []uint64 { return append([]uint64(nil), defaultHubStations[:]...) }

// settings reads the workspace's hub settings. When none are saved and a catalog is wired it makes
// them: each default station id is kept when the static data has it. An id the catalog lacks is
// left out, never replaced by a guess, and does not stop the others. Jita values owned stock, or the
// first hub found when Jita is not there. They are saved when at least one hub was found, and the
// markets of the workspace's active trees are held at once; a catalog that has none of them saves
// nothing, so the next read looks again. A failed catalog fails the read.
func (t *Trees) settings(ctx context.Context, ws id.Workspace) (HubSettings, error) {
	set, ok, err := t.d.Store.Settings(ctx, ws)
	if err != nil || ok || t.d.Catalog == nil {
		return set, err
	}
	var hubs []uint64
	for _, station := range defaultHubStations {
		known, err := t.d.Catalog.HasStation(ctx, station)
		if err != nil {
			return HubSettings{}, treeFailure(err)
		}
		if known {
			hubs = append(hubs, station)
		}
	}
	if len(hubs) == 0 {
		return HubSettings{}, nil
	}
	valuation := hubs[0]
	for _, h := range hubs {
		if h == JitaStation {
			valuation = h
		}
	}
	def := HubSettings{Hubs: hubs, ValuationHub: valuation}
	made, err := t.d.Store.PutDefaultSettings(ctx, ws, def, t.d.Clock.Now())
	if err != nil {
		return HubSettings{}, err
	}
	if !made {
		// The pilot saved a choice while the catalog was read: theirs stands.
		saved, _, err := t.d.Store.Settings(ctx, ws)
		return saved, err
	}
	rows, err := t.d.Store.Trees(ctx, ws)
	if err != nil {
		return HubSettings{}, err
	}
	for _, row := range rows {
		if row.State == TreeActive {
			t.hold(ctx, ws, row.ID)
		}
	}
	return def, nil
}
