package app

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	kmarket "github.com/kaije5/eve-discord/backend/internal/kernel/market"
	marketapp "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
)

// treeHolderPrefix is the start of every holder name of one build tree. The trailing colon keeps
// the tree "t-1" from matching the holders of "t-10".
func treeHolderPrefix(tree string) string { return "planning:tree:" + tree + ":" }

// HubMarkets is what planning's build trees use for hub prices: it registers the markets a tree's
// nodes need through market data's shared demand holders (ADR 0021) and reads station ladders. It
// never collects anything itself: a market is collected once per region and type however many
// hubs, trees or holders want it (ADR 0008).
type HubMarkets struct {
	demand   *marketapp.Demand
	depth    *marketapp.DepthReader
	stations marketapp.Stations
}

// NewHubMarkets returns the adapter over market data's capabilities.
func NewHubMarkets(demand *marketapp.Demand, depth *marketapp.DepthReader, stations marketapp.Stations) *HubMarkets {
	return &HubMarkets{demand: demand, depth: depth, stations: stations}
}

// HeldTree says what HoldTree registered.
type HeldTree struct {
	// Markets is how many distinct (region, type) markets the tree now holds.
	Markets int
	// NoPriceHubs are the hubs that are not NPC stations of the static data (a structure or an
	// unknown id). They have no region to collect and answer unknown_location, never a price.
	NoPriceHubs []uint64
	// Skipped are the holders market data refused (an unknown region or an item that cannot be
	// traded); those markets are not collected.
	Skipped []string
}

// HoldTree makes the holds of tree exactly the markets of its hubs and types, one per
// (region, type) however many hubs share a region. Calling it again with the same input changes
// nothing; calling it with fewer hubs or types releases what is no longer needed.
func (h *HubMarkets) HoldTree(ctx context.Context, tree string, hubs []uint64, types []id.Type) (HeldTree, error) {
	if err := checkTreeKey(tree); err != nil {
		return HeldTree{}, err
	}
	regions := map[id.Region]struct{}{}
	var out HeldTree
	for _, hub := range hubs {
		_, region, found, err := h.stations.Station(ctx, hub)
		if err != nil {
			return HeldTree{}, err
		}
		if !found {
			if !slices.Contains(out.NoPriceHubs, hub) {
				out.NoPriceHubs = append(out.NoPriceHubs, hub)
			}
			continue
		}
		regions[region] = struct{}{}
	}
	wanted := map[kmarket.Market]struct{}{}
	for region := range regions {
		for _, t := range types {
			wanted[kmarket.Market{Region: region, Type: t}] = struct{}{}
		}
	}
	markets := make([]kmarket.Market, 0, len(wanted))
	for m := range wanted {
		markets = append(markets, m)
	}
	slices.SortFunc(markets, func(a, b kmarket.Market) int {
		if a.Region != b.Region {
			return int(a.Region) - int(b.Region)
		}
		return int(a.Type) - int(b.Type)
	})
	prefix := treeHolderPrefix(tree)
	holds := make([]kmarket.Hold, 0, len(markets))
	for _, m := range markets {
		holds = append(holds, kmarket.Hold{Holder: fmt.Sprintf("%s%d:%d", prefix, uint32(m.Region), uint32(m.Type)), Market: m})
	}
	skipped, err := h.demand.ReplaceHolds(ctx, prefix, holds)
	if err != nil {
		return HeldTree{}, err
	}
	out.Skipped = skipped
	out.Markets = len(holds) - len(skipped)
	return out, nil
}

// ReleaseTree removes every hold of tree. A tree that holds nothing is not an error.
func (h *HubMarkets) ReleaseTree(ctx context.Context, tree string) error {
	if err := checkTreeKey(tree); err != nil {
		return err
	}
	_, err := h.demand.ReplaceHolds(ctx, treeHolderPrefix(tree), nil)
	return err
}

// Ladder is the ask and bid ladder of a type at a hub station: quoted with its age and freshness,
// not collected yet, or unknown_location for a structure or an unknown station. It starts no
// collection; HoldTree does.
func (h *HubMarkets) Ladder(ctx context.Context, station uint64, t id.Type) (kmarket.DepthQuote, error) {
	return h.depth.Depth(ctx, station, t)
}

// checkTreeKey refuses a key that could reach another tree's holders through the prefix.
func checkTreeKey(tree string) error {
	if tree == "" || strings.Contains(tree, ":") {
		return fault.New(fault.Validation, "invalid tree key")
	}
	return nil
}
