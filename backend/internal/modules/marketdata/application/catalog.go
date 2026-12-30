package application

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// SyncStaticDataType is the job type of the catalog refresh (contracts/messages).
const SyncStaticDataType = "SyncStaticData"

// ReleaseInfo identifies a published SDE release. The fingerprint changes only when table data
// does, so a new release id with the same tables is not downloaded again. The fingerprint format is
// the reference's, so a catalog stored by the Rust backend still matches after the switch.
type ReleaseInfo struct {
	ID          string
	Fingerprint string
}

// CatalogType is one item type of the SDE.
type CatalogType struct {
	ID id.Type
	// Name is the English name; a type without one is not in the data.
	Name        string
	MarketGroup *uint32
	// Published types are stored; the others are not. A type is marketable when it has a market group.
	Published bool
	// VolumeMicroM3 is the unpackaged volume in micro cubic metres; nil when the SDE has none.
	VolumeMicroM3 *uint64
	// Category is the SDE category of the type's group; nil when unknown.
	Category *uint32
}

// CatalogRegion is one region.
type CatalogRegion struct {
	ID   id.Region
	Name string
}

// CatalogStation is one NPC station and the region of its solar system.
type CatalogStation struct {
	ID     uint64
	Name   string
	Region id.Region
}

// CatalogData is everything one import writes.
type CatalogData struct {
	Release  ReleaseInfo
	Types    []CatalogType
	Regions  []CatalogRegion
	Stations []CatalogStation
}

// CatalogSource is where the catalog comes from (the SDE adapter; tests use fakes).
type CatalogSource interface {
	// Latest reads the current release's identity: one small request.
	Latest(ctx context.Context) (ReleaseInfo, error)
	// Fetch downloads the catalog of that release.
	Fetch(ctx context.Context, release ReleaseInfo) (CatalogData, error)
}

// CatalogStore keeps the catalog and the identity of the release it came from.
type CatalogStore interface {
	// StoredFingerprint is the fingerprint of the stored catalog; ok is false when none is stored.
	StoredFingerprint(ctx context.Context) (fingerprint string, ok bool, err error)
	// ReplaceCatalog replaces types, regions, stations and the release record in one transaction:
	// a reader sees the old catalog or the new one, never a mixture, and a failure keeps the old.
	ReplaceCatalog(ctx context.Context, data CatalogData, at clock.Millis) error
}

// CatalogOutcome is what one import did.
type CatalogOutcome struct {
	// Imported is false when the stored catalog already matched the latest release.
	Imported bool
	Release  string
	// Types counts the stored (published) types.
	Types, Regions, Stations int
}

// CatalogImporter refreshes the catalog when the SDE has a new release.
type CatalogImporter struct {
	store  CatalogStore
	source CatalogSource
	clk    clock.Clock
}

// NewCatalogImporter returns an importer.
func NewCatalogImporter(store CatalogStore, source CatalogSource, clk clock.Clock) *CatalogImporter {
	return &CatalogImporter{store: store, source: source, clk: clk}
}

// Import imports the latest release unless the stored fingerprint already matches. The data is
// checked as a whole before anything is written, so a bad release never replaces a good catalog;
// no transaction is open while the network is read.
func (i *CatalogImporter) Import(ctx context.Context) (CatalogOutcome, error) {
	latest, err := i.source.Latest(ctx)
	if err != nil {
		return CatalogOutcome{}, err
	}
	if latest.ID == "" || latest.Fingerprint == "" {
		return CatalogOutcome{}, refused("the release names no id or no table versions")
	}
	if stored, ok, err := i.store.StoredFingerprint(ctx); err != nil {
		return CatalogOutcome{}, err
	} else if ok && stored == latest.Fingerprint {
		return CatalogOutcome{Release: latest.ID}, nil
	}
	data, err := i.source.Fetch(ctx, latest)
	if err != nil {
		return CatalogOutcome{}, err
	}
	// What was downloaded is stored under the identity it came with: a release published between
	// the index read and the download is stored whole, with its own fingerprint.
	if data.Release.ID == "" || data.Release.Fingerprint == "" {
		return CatalogOutcome{}, refused("the downloaded release names no id or no table versions")
	}
	out, err := validateCatalog(data)
	if err != nil {
		return CatalogOutcome{}, err
	}
	if err := i.store.ReplaceCatalog(ctx, data, i.clk.Now()); err != nil {
		return CatalogOutcome{}, err
	}
	out.Imported = true
	return out, nil
}

func refused(why string) error {
	return fault.New(fault.UpstreamProtocol, "the static data release was refused: "+why)
}

// validateCatalog refuses a catalog that would damage the stored one: an empty one would erase
// every item and region, and a repeated or unstorable id would fail half way. A station whose
// region has no English name stays, as in the reference: the region row is what is missing.
func validateCatalog(d CatalogData) (CatalogOutcome, error) {
	out := CatalogOutcome{Release: d.Release.ID}
	seenType := map[id.Type]bool{}
	for _, t := range d.Types {
		if seenType[t.ID] {
			return out, refused(fmt.Sprintf("type %d appears twice", t.ID))
		}
		seenType[t.ID] = true
		if !t.Published {
			continue
		}
		if unusable(t.Name) {
			return out, refused(fmt.Sprintf("type %d has no name", t.ID))
		}
		if t.VolumeMicroM3 != nil && *t.VolumeMicroM3 > math.MaxInt64 {
			return out, refused(fmt.Sprintf("type %d has a volume that does not fit", t.ID))
		}
		out.Types++
	}
	if out.Types == 0 {
		return out, refused("it holds no published type")
	}
	regions := map[id.Region]bool{}
	for _, r := range d.Regions {
		if regions[r.ID] {
			return out, refused(fmt.Sprintf("region %d appears twice", r.ID))
		}
		regions[r.ID] = true
		if unusable(r.Name) {
			return out, refused(fmt.Sprintf("region %d has no name", r.ID))
		}
	}
	if len(regions) == 0 {
		return out, refused("it holds no region")
	}
	out.Regions = len(regions)
	stations := map[uint64]bool{}
	for _, s := range d.Stations {
		if stations[s.ID] {
			return out, refused(fmt.Sprintf("station %d appears twice", s.ID))
		}
		stations[s.ID] = true
		if s.ID > math.MaxInt64 {
			return out, refused(fmt.Sprintf("station %d does not fit", s.ID))
		}
		if unusable(s.Name) {
			return out, refused(fmt.Sprintf("station %d has no name", s.ID))
		}
	}
	out.Stations = len(stations)
	return out, nil
}

// unusable is a name that is blank or holds a NUL byte, which PostgreSQL text cannot store: left to
// the database it would fail the whole import after the old rows were deleted, and be retried.
func unusable(name string) bool {
	return strings.TrimSpace(name) == "" || strings.ContainsRune(name, 0)
}
