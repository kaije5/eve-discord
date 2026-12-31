package application

import (
	"context"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// defaultHubNames are the five trade hubs of the L03 spec ("default Jita, Amarr, Dodixie, Rens,
// Hek"), as the start of the station name in the static data. Jita first: it values owned stock.
var defaultHubNames = [...]string{
	"Jita IV - Moon 4",
	"Amarr VIII (Oris)",
	"Dodixie IX - Moon 20",
	"Rens VI - Moon 8",
	"Hek VIII - Moon 12",
}

// DefaultHubNames is the name each default hub's station starts with.
func DefaultHubNames() []string { return append([]string(nil), defaultHubNames[:]...) }

// settings reads the workspace's hub settings. When none are saved and a catalog is wired it makes
// them: each default name is looked up in the static data and kept only when exactly one station
// starts with it (a name that is missing or ambiguous is left out, never guessed); the first hub
// found values owned stock, Jita when it is there. They are saved when at least one hub was found,
// and the markets of the workspace's active trees are held at once; a catalog that has none of them
// saves nothing, so the next read looks again. A failed catalog fails the read.
func (t *Trees) settings(ctx context.Context, ws id.Workspace) (HubSettings, error) {
	set, ok, err := t.d.Store.Settings(ctx, ws)
	if err != nil || ok || t.d.Catalog == nil {
		return set, err
	}
	var hubs []uint64
	for _, name := range defaultHubNames {
		hits, err := t.d.Catalog.FindStations(ctx, name)
		if err != nil {
			return HubSettings{}, treeFailure(err)
		}
		var found []uint64
		for _, h := range hits {
			if len(h.Name) >= len(name) && strings.EqualFold(h.Name[:len(name)], name) {
				found = append(found, h.ID)
			}
		}
		if len(found) == 1 {
			hubs = append(hubs, found[0])
		}
	}
	if len(hubs) == 0 {
		return HubSettings{}, nil
	}
	def := HubSettings{Hubs: hubs, ValuationHub: hubs[0]}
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
