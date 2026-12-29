package pgstore

import (
	"context"
	"errors"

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
