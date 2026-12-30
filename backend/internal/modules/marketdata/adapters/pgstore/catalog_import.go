package pgstore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
)

// The catalog import replaces the three catalog tables and the release record in one transaction
// (L02 reference: modules/market-data/src/postgres/catalog.rs). Rows go in as one array statement
// per table, so a release of tens of thousands of types is a handful of round trips rather than one
// per row. No network is read inside the transaction: the data is already in memory.

var (
	storedFingerprint = pg.Static("marketdata.catalog_import.fingerprint",
		`SELECT fingerprint FROM market_data_sde_release WHERE id = 1`)
	clearTypes    = pg.Static("marketdata.catalog_import.clear_types", `DELETE FROM market_data_types`)
	clearRegions  = pg.Static("marketdata.catalog_import.clear_regions", `DELETE FROM market_data_regions`)
	clearStations = pg.Static("marketdata.catalog_import.clear_stations", `DELETE FROM market_data_stations`)
	insertTypes   = pg.Static("marketdata.catalog_import.insert_types",
		`INSERT INTO market_data_types (type_id, name, name_lower, market_group_id, marketable, volume_micro_m3, category_id)
SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[], $4::bigint[], $5::bigint[], $6::bigint[], $7::bigint[])`)
	insertRegions = pg.Static("marketdata.catalog_import.insert_regions",
		`INSERT INTO market_data_regions (region_id, name, name_lower)
SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[])`)
	insertStations = pg.Static("marketdata.catalog_import.insert_stations",
		`INSERT INTO market_data_stations (station_id, name, name_lower, region_id)
SELECT * FROM unnest($1::bigint[], $2::text[], $3::text[], $4::bigint[])`)
	putRelease = pg.Static("marketdata.catalog_import.put_release",
		`INSERT INTO market_data_sde_release (id, release_id, fingerprint, imported_at)
VALUES (1, $1, $2, $3)
ON CONFLICT (id) DO UPDATE SET release_id = excluded.release_id,
fingerprint = excluded.fingerprint, imported_at = excluded.imported_at`)
)

var _ application.CatalogStore = (*Store)(nil)

// StoredFingerprint is the fingerprint of the stored catalog. ok is false when none is stored (a
// fresh database, or a migration that cleared the release so the next sync imports again).
func (s *Store) StoredFingerprint(ctx context.Context) (string, bool, error) {
	var fp string
	switch err := s.db.QueryRow(ctx, storedFingerprint).Scan(&fp); {
	case err == nil:
		return fp, true, nil
	case errors.Is(err, pg.ErrNoRows):
		return "", false, nil
	default:
		return "", false, infra("stored fingerprint", err)
	}
}

func optInt(v *uint32) *int64 {
	if v == nil {
		return nil
	}
	x := int64(*v)
	return &x
}

// columns are the arrays of one import, built before the transaction opens.
type columns struct {
	typeIDs, typeMarketable                 []int64
	typeNames, typeLower                    []string
	typeGroups, typeVolumes, typeCategories []*int64
	regionIDs                               []int64
	regionNames, regionLower                []string
	stationIDs, stationRegions              []int64
	stationNames, stationLower              []string
}

// arrays checks every value against its column and lays the catalog out column by column.
// Unpublished types are left out; a type is marketable when it has a market group.
func arrays(d application.CatalogData) (columns, error) {
	var c columns
	for _, t := range d.Types {
		if !t.Published {
			continue
		}
		var vol *int64
		if t.VolumeMicroM3 != nil {
			if *t.VolumeMicroM3 > math.MaxInt64 {
				return c, fault.New(fault.Validation, fmt.Sprintf("market data store: the volume of type %d does not fit", t.ID))
			}
			v := int64(*t.VolumeMicroM3)
			vol = &v
		}
		c.typeIDs = append(c.typeIDs, int64(t.ID))
		c.typeNames = append(c.typeNames, t.Name)
		c.typeLower = append(c.typeLower, strings.ToLower(t.Name))
		c.typeGroups = append(c.typeGroups, optInt(t.MarketGroup))
		c.typeMarketable = append(c.typeMarketable, flag(t.MarketGroup != nil))
		c.typeVolumes = append(c.typeVolumes, vol)
		c.typeCategories = append(c.typeCategories, optInt(t.Category))
	}
	for _, r := range d.Regions {
		c.regionIDs = append(c.regionIDs, int64(r.ID))
		c.regionNames = append(c.regionNames, r.Name)
		c.regionLower = append(c.regionLower, strings.ToLower(r.Name))
	}
	for _, s := range d.Stations {
		if s.ID > math.MaxInt64 {
			return c, fault.New(fault.Validation, fmt.Sprintf("market data store: station %d does not fit", s.ID))
		}
		c.stationIDs = append(c.stationIDs, int64(s.ID))
		c.stationNames = append(c.stationNames, s.Name)
		c.stationLower = append(c.stationLower, strings.ToLower(s.Name))
		c.stationRegions = append(c.stationRegions, int64(s.Region))
	}
	return c, nil
}

// ReplaceCatalog replaces the catalog and its release record in one transaction: a reader sees the
// old catalog or the new one, never a mixture, and a failure keeps the old one. A value that does
// not fit its column is refused before the transaction opens.
func (s *Store) ReplaceCatalog(ctx context.Context, d application.CatalogData, at clock.Millis) error {
	c, err := arrays(d)
	if err != nil {
		return err
	}
	err = s.db.InTx(ctx, pg.TxOptions{}, func(ctx context.Context, tx *pg.Tx) error {
		for _, clear := range []pg.Stmt{clearTypes, clearRegions, clearStations} {
			if _, err := tx.Exec(ctx, clear); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, insertTypes, c.typeIDs, c.typeNames, c.typeLower, c.typeGroups, c.typeMarketable, c.typeVolumes, c.typeCategories); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, insertRegions, c.regionIDs, c.regionNames, c.regionLower); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, insertStations, c.stationIDs, c.stationNames, c.stationLower, c.stationRegions); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, putRelease, d.Release.ID, d.Release.Fingerprint, int64(at))
		return err
	})
	return infra("replace catalog", err)
}
