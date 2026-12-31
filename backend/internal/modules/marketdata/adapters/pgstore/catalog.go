package pgstore

import (
	"context"
	"errors"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// The catalog reads below serve the stock console of the inventory module. Inventory never reads
// market data tables itself: the composition root hands it these methods through ports it defines.

var (
	typeVolume = pg.Static("marketdata.catalog.type_volume",
		`SELECT volume_micro_m3 FROM market_data_types WHERE type_id = $1`)
	typeCategories = pg.Static("marketdata.catalog.type_categories",
		`SELECT type_id, category_id FROM market_data_types WHERE type_id = ANY($1) AND category_id IS NOT NULL`)
)

// StationName is the catalog name of an NPC station. Structures and unknown ids are not found.
func (s *Store) StationName(ctx context.Context, station uint64) (string, bool, error) {
	if station > 1<<63-1 {
		return "", false, nil
	}
	var n string
	switch err := s.db.QueryRow(ctx, stationRow, int64(station)).Scan(&n, new(int64)); {
	case errors.Is(err, pg.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, infra("station name", err)
	}
	return n, true, nil
}

// Volume is the unpacked volume of one unit of a type in micro cubic metres. A type the catalog
// does not know, or one with no stored volume, is not known: a volume is never guessed.
func (s *Store) Volume(ctx context.Context, t id.Type) (uint64, bool, error) {
	var v *int64
	switch err := s.db.QueryRow(ctx, typeVolume, int64(t)).Scan(&v); {
	case errors.Is(err, pg.ErrNoRows):
		return 0, false, nil
	case err != nil:
		return 0, false, infra("volume", err)
	}
	if v == nil {
		return 0, false, nil
	}
	if *v < 0 {
		return 0, false, corrupt("volume")
	}
	return uint64(*v), true, nil
}

// Categories answers the SDE category of each given type. A type with no stored category is absent
// from the answer, so "unknown" stays distinguishable from every real category.
func (s *Store) Categories(ctx context.Context, types []id.Type) (map[id.Type]uint32, error) {
	out := make(map[id.Type]uint32, len(types))
	if len(types) == 0 {
		return out, nil
	}
	ids := make([]int64, len(types))
	for i, t := range types {
		ids[i] = int64(t)
	}
	rows, err := s.db.Query(ctx, typeCategories, ids)
	if err != nil {
		return nil, infra("categories", err)
	}
	defer rows.Close()
	for rows.Next() {
		var t, c int64
		if err := rows.Scan(&t, &c); err != nil {
			return nil, infra("categories", err)
		}
		if t < 0 || t > 0xFFFFFFFF || c < 0 || c > 0xFFFFFFFF {
			return nil, corrupt("category")
		}
		out[id.Type(t)] = uint32(c)
	}
	if err := rows.Err(); err != nil {
		return nil, infra("categories", err)
	}
	return out, nil
}

// Hit is one catalog search result.
type Hit struct {
	ID   uint64
	Name string
}

const (
	maxSearchText  = 64
	maxSearchLimit = 25
)

// The searches serve the Discord autocompletes. A user's % and _ are escaped so they match
// themselves; prefix matches sort first, then by name.
var (
	searchItems = pg.Static("marketdata.catalog.search_items",
		`SELECT type_id, name FROM market_data_types
WHERE marketable = 1 AND name_lower LIKE $1 ESCAPE '\'
ORDER BY (name_lower LIKE $2 ESCAPE '\') DESC, name_lower COLLATE "C" LIMIT $3`)
	searchRegions = pg.Static("marketdata.catalog.search_regions",
		`SELECT region_id, name FROM market_data_regions
WHERE name_lower LIKE $1 ESCAPE '\'
ORDER BY (name_lower LIKE $2 ESCAPE '\') DESC, name_lower COLLATE "C" LIMIT $3`)
	searchStations = pg.Static("marketdata.catalog.search_stations",
		`SELECT station_id, name FROM market_data_stations
WHERE name_lower LIKE $1 ESCAPE '\'
ORDER BY (name_lower LIKE $2 ESCAPE '\') DESC, name_lower COLLATE "C" LIMIT $3`)
)

func searchPatterns(text string) (contains, prefix string) {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		b.WriteString(escapeLike(r))
	}
	s := b.String()
	return "%" + s + "%", s + "%"
}

func escapeLike(r rune) string {
	if r == '%' || r == '_' || r == '\\' {
		return `\` + string(r)
	}
	return string(r)
}

func (s *Store) search(ctx context.Context, st pg.Stmt, text string, limit int) ([]Hit, error) {
	if r := []rune(text); len(r) > maxSearchText {
		text = string(r[:maxSearchText])
	}
	limit = min(max(limit, 1), maxSearchLimit)
	contains, prefix := searchPatterns(text)
	rows, err := s.db.Query(ctx, st, contains, prefix, int64(limit))
	if err != nil {
		return nil, infra("search", err)
	}
	defer rows.Close()
	var out []Hit
	for rows.Next() {
		var idv int64
		var h Hit
		if err := rows.Scan(&idv, &h.Name); err != nil {
			return nil, infra("search", err)
		}
		if idv < 0 {
			return nil, corrupt("search id")
		}
		h.ID = uint64(idv)
		out = append(out, h)
	}
	return out, infra("search", rows.Err())
}

// SearchItems finds marketable item types by name.
func (s *Store) SearchItems(ctx context.Context, text string, limit int) ([]Hit, error) {
	return s.search(ctx, searchItems, text, limit)
}

// SearchRegions finds regions by name.
func (s *Store) SearchRegions(ctx context.Context, text string, limit int) ([]Hit, error) {
	return s.search(ctx, searchRegions, text, limit)
}

// SearchStations finds NPC stations by name.
func (s *Store) SearchStations(ctx context.Context, text string, limit int) ([]Hit, error) {
	return s.search(ctx, searchStations, text, limit)
}

// The name reads serve the build planner page. They take at most what the caller bounded; an id the
// catalog does not hold is left out of the answer, so "unknown" is never a guessed name.
var (
	typeNames = pg.Static("marketdata.catalog.type_names",
		`SELECT type_id, name FROM market_data_types WHERE type_id = ANY($1)`)
	stationNames = pg.Static("marketdata.catalog.station_names",
		`SELECT station_id, name FROM market_data_stations WHERE station_id = ANY($1)`)
	regionNames = pg.Static("marketdata.catalog.region_names",
		`SELECT region_id, name FROM market_data_regions WHERE region_id = ANY($1)`)
)

// names runs one of the statements above for the ids that fit a signed 64-bit column.
func names(ctx context.Context, db *pg.Pool, st pg.Stmt, what string, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := db.Query(ctx, st, ids)
	if err != nil {
		return nil, infra(what, err)
	}
	defer rows.Close()
	for rows.Next() {
		var k int64
		var n string
		if err := rows.Scan(&k, &n); err != nil {
			return nil, infra(what, err)
		}
		out[k] = n
	}
	if err := rows.Err(); err != nil {
		return nil, infra(what, err)
	}
	return out, nil
}

// TypeNames gives the catalog name of each given type, marketable or not.
func (s *Store) TypeNames(ctx context.Context, types []id.Type) (map[id.Type]string, error) {
	ids := make([]int64, len(types))
	for i, t := range types {
		ids[i] = int64(t)
	}
	got, err := names(ctx, s.db, typeNames, "type names", ids)
	if err != nil {
		return nil, err
	}
	out := make(map[id.Type]string, len(got))
	for k, n := range got {
		out[id.Type(k)] = n
	}
	return out, nil
}

// StationNames gives the catalog name of each given NPC station. Structures and ids that do not
// fit a signed 64-bit column are not found.
func (s *Store) StationNames(ctx context.Context, stations []uint64) (map[uint64]string, error) {
	ids := make([]int64, 0, len(stations))
	for _, st := range stations {
		if st <= 1<<63-1 {
			ids = append(ids, int64(st))
		}
	}
	got, err := names(ctx, s.db, stationNames, "station names", ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uint64]string, len(got))
	for k, n := range got {
		out[uint64(k)] = n
	}
	return out, nil
}

// RegionNames gives the catalog name of each given region.
func (s *Store) RegionNames(ctx context.Context, regions []id.Region) (map[id.Region]string, error) {
	ids := make([]int64, len(regions))
	for i, r := range regions {
		ids[i] = int64(r)
	}
	got, err := names(ctx, s.db, regionNames, "region names", ids)
	if err != nil {
		return nil, err
	}
	out := make(map[id.Region]string, len(got))
	for k, n := range got {
		out[id.Region(k)] = n
	}
	return out, nil
}
