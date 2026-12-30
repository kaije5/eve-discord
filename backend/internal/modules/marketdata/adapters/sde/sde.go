// Package sde is the SDE adapter of the market data catalog (L02 reference:
// crates/platform-eve/src/sde.rs and modules/market-data/src/sde_source.rs). It reads seven tables
// of CCP's static data export (types, groups, regions, solar systems, NPC stations, NPC
// corporations, station operations) and assembles the item, region and station catalog. The
// index is one small request, so Latest only names the release and fingerprints the table
// versions; Fetch downloads the tables. A row that cannot be read stops the load and names its
// table and line: a half-read table would lose or invent catalog rows. Transport, the same-origin
// rule and failure categories are the shared platform/sdeexport reader's.
package sde

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"sync"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/sdeexport"
)

// tables are the tables the catalog reads, in the order the reference lists them. The fingerprint
// names them bytewise-sorted (the reference keeps them in a BTreeMap).
var tables = [...]string{"types", "groups", "mapRegions", "mapSolarSystems", "npcStations", "npcCorporations", "stationOperations"}

// maxVolumeM3 is the largest volume kept, in m³: far above any real item, below where a float64
// loses integers.
const maxVolumeM3 = 1e9

// Source implements application.CatalogSource over the export.
type Source struct {
	x    *sdeexport.Client
	mu   sync.Mutex
	last *release
}

var _ application.CatalogSource = (*Source)(nil)

// release is an index read once: Fetch reuses it when it asks for the release Latest just named.
type release struct {
	info   application.ReleaseInfo
	tables map[string]sdeexport.Table
}

// New builds a source; the base URL must be an absolute http(s) URL.
func New(cfg sdeexport.Config) (*Source, error) {
	x, err := sdeexport.New(cfg)
	if err != nil {
		return nil, err
	}
	return &Source{x: x}, nil
}

// readRelease reads the index and requires every table the catalog needs.
func (s *Source) readRelease(ctx context.Context) (*release, error) {
	idx, err := s.x.Index(ctx)
	if err != nil {
		return nil, err
	}
	r := &release{tables: make(map[string]sdeexport.Table, len(tables))}
	versions := make([]string, 0, len(tables))
	for _, name := range tables {
		t, ok, err := idx.Table(name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, sdeexport.Missing("table " + name)
		}
		r.tables[name] = t
		versions = append(versions, name+"="+t.Version)
	}
	sort.Strings(versions)
	r.info = application.ReleaseInfo{ID: idx.Release, Fingerprint: strings.Join(versions, ";")}
	return r, nil
}

// Latest names the current release and fingerprints its table versions.
func (s *Source) Latest(ctx context.Context) (application.ReleaseInfo, error) {
	r, err := s.readRelease(ctx)
	if err != nil {
		return application.ReleaseInfo{}, err
	}
	s.mu.Lock()
	s.last = r
	s.mu.Unlock()
	return r.info, nil
}

// Fetch downloads the catalog of a release. The index Latest read is reused when it is the
// release asked for; otherwise the index is read again. The data carries the identity of what
// was downloaded.
func (s *Source) Fetch(ctx context.Context, want application.ReleaseInfo) (application.CatalogData, error) {
	s.mu.Lock()
	r := s.last
	s.mu.Unlock()
	if r == nil || r.info.ID != want.ID {
		var err error
		if r, err = s.readRelease(ctx); err != nil {
			return application.CatalogData{}, err
		}
	}
	out := application.CatalogData{Release: r.info}

	categories := map[uint32]uint32{}
	if err := load(ctx, s.x, r, "groups", func(g groupRow) {
		if g.Category != nil {
			categories[*g.Group] = *g.Category
		}
	}); err != nil {
		return out, err
	}
	if err := load(ctx, s.x, r, "types", func(t typeRow) {
		name, ok := english(t.Name)
		if !ok {
			return
		}
		ct := application.CatalogType{ID: id.Type(*t.ID), Name: name, MarketGroup: t.MarketGroup, Published: t.Published}
		if t.Volume != nil {
			ct.VolumeMicroM3 = microM3(*t.Volume)
		}
		if t.Group != nil {
			if c, found := categories[*t.Group]; found {
				ct.Category = &c
			}
		}
		out.Types = append(out.Types, ct)
	}); err != nil {
		return out, err
	}
	if err := load(ctx, s.x, r, "mapRegions", func(g regionRow) {
		if name, ok := english(g.Name); ok {
			out.Regions = append(out.Regions, application.CatalogRegion{ID: id.Region(*g.Region), Name: name})
		}
	}); err != nil {
		return out, err
	}
	type system struct {
		name   string
		region uint32
	}
	systems := map[uint32]system{}
	if err := load(ctx, s.x, r, "mapSolarSystems", func(g systemRow) {
		if name, ok := english(g.Name); ok {
			systems[*g.System] = system{name, *g.Region}
		}
	}); err != nil {
		return out, err
	}
	corporations := map[uint32]string{}
	if err := load(ctx, s.x, r, "npcCorporations", func(g corporationRow) {
		if name, ok := english(g.Name); ok {
			corporations[*g.Corporation] = name
		}
	}); err != nil {
		return out, err
	}
	operations := map[uint32]string{}
	if err := load(ctx, s.x, r, "stationOperations", func(g operationRow) {
		if name, ok := english(g.Name); ok {
			operations[*g.Operation] = name
		}
	}); err != nil {
		return out, err
	}
	if err := load(ctx, s.x, r, "npcStations", func(g stationRow) {
		sys, okSys := systems[*g.System]
		corp, okCorp := corporations[*g.Owner]
		if !okSys || !okCorp {
			return
		}
		name := sys.name + " - " + corp
		if op, found := operations[*g.Operation]; found && g.UseOperationName {
			name += " " + op
		}
		out.Stations = append(out.Stations, application.CatalogStation{ID: *g.Station, Name: name, Region: id.Region(sys.region)})
	}); err != nil {
		return out, err
	}
	return out, nil
}

// row is a decoded line that knows whether its required fields were all present.
type row interface{ complete() bool }

// load downloads one table of the release and calls fn for each of its rows. A line that is not
// JSON of the row's shape, or lacks a required field, stops the load.
func load[T row](ctx context.Context, x *sdeexport.Client, r *release, table string, fn func(T)) error {
	body, err := x.Download(ctx, r.tables[table])
	if err != nil {
		return err
	}
	return sdeexport.Lines(table, body, func(line []byte) error {
		var v T
		if err := json.Unmarshal(line, &v); err != nil {
			return err
		}
		if !v.complete() {
			return errors.New("a required field is missing")
		}
		fn(v)
		return nil
	})
}

type names struct {
	En *string `json:"en"`
}

// english is the trimmed English name; a row without one is left out.
func english(n *names) (string, bool) {
	if n == nil || n.En == nil {
		return "", false
	}
	s := strings.TrimSpace(*n.En)
	return s, s != ""
}

// microM3 converts a volume in m³ to whole micro cubic metres; nil when it is negative, not
// finite or implausibly large.
func microM3(v float64) *uint64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxVolumeM3 {
		return nil
	}
	m := uint64(math.Round(v * 1e6))
	return &m
}

type typeRow struct {
	ID          *uint32  `json:"typeID"`
	Name        *names   `json:"name"`
	MarketGroup *uint32  `json:"marketGroupID"`
	Published   bool     `json:"published"`
	Volume      *float64 `json:"volume"`
	Group       *uint32  `json:"groupID"`
}

func (r typeRow) complete() bool { return r.ID != nil }

type groupRow struct {
	Group    *uint32 `json:"groupID"`
	Category *uint32 `json:"categoryID"`
}

func (r groupRow) complete() bool { return r.Group != nil }

type regionRow struct {
	Region *uint32 `json:"regionID"`
	Name   *names  `json:"name"`
}

func (r regionRow) complete() bool { return r.Region != nil }

type systemRow struct {
	System *uint32 `json:"solarSystemID"`
	Region *uint32 `json:"regionID"`
	Name   *names  `json:"name"`
}

func (r systemRow) complete() bool { return r.System != nil && r.Region != nil }

type stationRow struct {
	Station          *uint64 `json:"stationID"`
	System           *uint32 `json:"solarSystemID"`
	Owner            *uint32 `json:"ownerID"`
	Operation        *uint32 `json:"operationID"`
	UseOperationName bool    `json:"useOperationName"`
}

func (r stationRow) complete() bool {
	return r.Station != nil && r.System != nil && r.Owner != nil && r.Operation != nil
}

type corporationRow struct {
	Corporation *uint32 `json:"corporationID"`
	Name        *names  `json:"name"`
}

func (r corporationRow) complete() bool { return r.Corporation != nil }

type operationRow struct {
	Operation *uint32 `json:"operationID"`
	Name      *names  `json:"operationName"`
}

func (r operationRow) complete() bool { return r.Operation != nil }
