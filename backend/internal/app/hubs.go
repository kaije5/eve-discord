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

// The holders planning registers with market data. A holder key is "planning:<kind>:<key>"; each
// market it holds is named "<holder key>:<region>:<type>". The trailing colon of the prefix keeps
// the tree "t-1" from matching the holders of "t-10".
const (
	holderTree   = "tree"   // one build tree: planning:tree:{tree}
	holderProfit = "profit" // one workspace's profit finder: planning:profit:{workspace}
)

// checkHolder accepts exactly planning:tree:{key} and planning:profit:{key} with a key that holds
// no colon. A shorter or looser key ("planning:tree", "planning:") would be a prefix of every
// tree's or workspace's holders, and replacing by it would release all of them.
func checkHolder(holder string) error {
	parts := strings.Split(holder, ":")
	if len(parts) != 3 || parts[0] != "planning" || (parts[1] != holderTree && parts[1] != holderProfit) || parts[2] == "" {
		return fault.New(fault.Validation, "invalid holder key")
	}
	return nil
}

// HubMarkets is what planning's build trees use for hub prices: it registers the markets a tree's
// nodes need through market data's shared demand holders (ADR 0021) and reads station ladders. It
// never collects anything itself: a market is collected once per region and type however many
// hubs, trees or holders want it (ADR 0008).
type HubMarkets struct {
	demand   *marketapp.Demand
	depth    *marketapp.DepthReader
	reader   *marketapp.Reader
	stations marketapp.Stations
}

// NewHubMarkets returns the adapter over market data's capabilities.
func NewHubMarkets(demand *marketapp.Demand, depth *marketapp.DepthReader, reader *marketapp.Reader, stations marketapp.Stations) *HubMarkets {
	return &HubMarkets{demand: demand, depth: depth, reader: reader, stations: stations}
}

// Held says what Hold registered.
type Held struct {
	// Markets is how many distinct (region, type) markets the holder now holds.
	Markets int
	// NoPriceHubs are the hubs that are not NPC stations of the static data (a structure or an
	// unknown id). They have no region to collect and answer unknown_location, never a price.
	NoPriceHubs []uint64
	// Skipped are the holders market data refused (an unknown region or an item that cannot be
	// traded); those markets are not collected.
	Skipped []string
}

// HeldTree is what HoldTree reports: the same as Hold.
type HeldTree = Held

// HoldTree makes the holds of tree exactly the markets of its hubs and types, one per
// (region, type) however many hubs share a region. Calling it again with the same input changes
// nothing; calling it with fewer hubs or types releases what is no longer needed.
func (h *HubMarkets) HoldTree(ctx context.Context, tree string, hubs []uint64, types []id.Type) (HeldTree, error) {
	if err := checkTreeKey(tree); err != nil {
		return Held{}, err
	}
	return h.Hold(ctx, "planning:"+holderTree+":"+tree, hubs, types)
}

// Hold makes the holds of holder exactly the markets of its hubs and types, one per (region, type)
// however many hubs share a region, replacing whatever the holder held before in one transaction.
// An empty hub or type list releases everything. The holder is planning:tree:{tree} or
// planning:profit:{workspace}; any other key is a validation error, so one feature can never
// replace another's markets. Calling it again with the same input changes nothing.
func (h *HubMarkets) Hold(ctx context.Context, holder string, hubs []uint64, types []id.Type) (Held, error) {
	if err := checkHolder(holder); err != nil {
		return Held{}, err
	}
	regions := map[id.Region]struct{}{}
	var out Held
	for _, hub := range hubs {
		_, region, found, err := h.stations.Station(ctx, hub)
		if err != nil {
			return Held{}, err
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
	prefix := holder + ":"
	holds := make([]kmarket.Hold, 0, len(markets))
	for _, m := range markets {
		holds = append(holds, kmarket.Hold{Holder: fmt.Sprintf("%s%d:%d", prefix, uint32(m.Region), uint32(m.Type)), Market: m})
	}
	skipped, err := h.demand.ReplaceHolds(ctx, prefix, holds)
	if err != nil {
		return Held{}, err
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
	return h.Release(ctx, "planning:"+holderTree+":"+tree)
}

// Release removes every hold of holder. A holder that holds nothing is not an error.
func (h *HubMarkets) Release(ctx context.Context, holder string) error {
	if err := checkHolder(holder); err != nil {
		return err
	}
	_, err := h.demand.ReplaceHolds(ctx, holder+":", nil)
	return err
}

// Ladder is the ask and bid ladder of a type at a hub station: quoted with its age and freshness,
// not collected yet, or unknown_location for a structure or an unknown station. It starts no
// collection; HoldTree does.
func (h *HubMarkets) Ladder(ctx context.Context, station uint64, t id.Type) (kmarket.DepthQuote, error) {
	return h.depth.Depth(ctx, station, t)
}

// HubPair is one question of a batch read: an item at a hub station.
type HubPair struct {
	Station uint64
	Type    id.Type
}

// Ladders is Ladder for many pairs in one round trip to the store. Every distinct pair is in the
// answer with exactly the quote Ladder gives it (quoted, not collected, or unknown_location). It
// starts no collection.
func (h *HubMarkets) Ladders(ctx context.Context, pairs []HubPair) (map[HubPair]kmarket.DepthQuote, error) {
	keys := make([]marketapp.DepthKey, len(pairs))
	for i, p := range pairs {
		keys[i] = marketapp.DepthKey{Location: p.Station, Type: p.Type}
	}
	quotes, err := h.depth.Depths(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[HubPair]kmarket.DepthQuote, len(quotes))
	for k, q := range quotes {
		out[HubPair{Station: k.Location, Type: k.Type}] = q
	}
	return out, nil
}

// BaselineState says what a baseline read found for one pair.
type BaselineState uint8

const (
	// BaselineKnown: the region has a volume-weighted average over the window.
	BaselineKnown BaselineState = iota + 1
	// BaselineNoHistory: the market is a real NPC-station market but has no usable history (never
	// collected, or no complete day in the window). There is no baseline, and it is never zero.
	BaselineNoHistory
	// BaselineUnknownLocation: the station is not an NPC station of the static data (a structure or
	// an unknown id), so its region cannot be named.
	BaselineUnknownLocation
)

// HubBaseline is the regional baseline behind one hub pair. History is regional, so every station of
// a region shares it. Baseline is meaningful only when State is BaselineKnown.
type HubBaseline struct {
	State    BaselineState
	Baseline kmarket.Baseline
}

// Baselines reads the regional volume-weighted average over windowDays complete UTC days for every
// pair, in one store read. It is the reference the outlier flag compares an instant price against;
// it flags and never gates. It starts no collection.
func (h *HubMarkets) Baselines(ctx context.Context, pairs []HubPair, windowDays uint32) (map[HubPair]HubBaseline, error) {
	out := make(map[HubPair]HubBaseline, len(pairs))
	regions := map[uint64]*id.Region{}
	marketOf := map[HubPair]kmarket.Market{}
	var ms []kmarket.Market
	for _, p := range pairs {
		if _, done := out[p]; done {
			continue
		}
		region, seen := regions[p.Station]
		if !seen {
			_, rg, found, err := h.stations.Station(ctx, p.Station)
			if err != nil {
				return nil, err
			}
			if found {
				region = &rg
			}
			regions[p.Station] = region
		}
		if region == nil {
			out[p] = HubBaseline{State: BaselineUnknownLocation}
			continue
		}
		m := kmarket.Market{Region: *region, Type: p.Type}
		marketOf[p] = m
		out[p] = HubBaseline{State: BaselineNoHistory}
		ms = append(ms, m)
	}
	found, err := h.reader.Baselines(ctx, ms, windowDays)
	if err != nil {
		return nil, err
	}
	for p, m := range marketOf {
		if b, ok := found[m]; ok {
			out[p] = HubBaseline{State: BaselineKnown, Baseline: b}
		}
	}
	return out, nil
}

// checkTreeKey refuses a key that could reach another tree's holders through the prefix.
func checkTreeKey(tree string) error {
	if tree == "" || strings.Contains(tree, ":") {
		return fault.New(fault.Validation, "invalid tree key")
	}
	return nil
}

// Region names the region of a hub that is an NPC station of the static data. found is false for a
// structure or an unknown id: it has no region to collect. The profit finder counts its markets by
// region, so hubs of one region count once.
func (h *HubMarkets) Region(ctx context.Context, station uint64) (id.Region, bool, error) {
	_, region, found, err := h.stations.Station(ctx, station)
	if err != nil {
		return 0, false, err
	}
	return region, found, nil
}
