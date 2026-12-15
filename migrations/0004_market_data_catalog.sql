-- Market data module (Phase 4): the item, region and station catalog imported from the SDE.
-- Timestamps are UTC unix milliseconds. Only published types are stored; a type is marketable
-- when it has a market group.

CREATE TABLE market_data_sde_release (
    id          INTEGER PRIMARY KEY CHECK (id = 1),
    release_id  TEXT    NOT NULL,
    fingerprint TEXT    NOT NULL,
    imported_at INTEGER NOT NULL
);

CREATE TABLE market_data_types (
    type_id         INTEGER PRIMARY KEY,
    name            TEXT    NOT NULL,
    name_lower      TEXT    NOT NULL,
    market_group_id INTEGER,
    marketable      INTEGER NOT NULL CHECK (marketable IN (0, 1))
);
CREATE INDEX ix_market_data_types_name ON market_data_types (marketable, name_lower);

CREATE TABLE market_data_regions (
    region_id  INTEGER PRIMARY KEY,
    name       TEXT    NOT NULL,
    name_lower TEXT    NOT NULL
);
CREATE INDEX ix_market_data_regions_name ON market_data_regions (name_lower);

CREATE TABLE market_data_stations (
    station_id INTEGER PRIMARY KEY,
    name       TEXT    NOT NULL,
    name_lower TEXT    NOT NULL,
    region_id  INTEGER NOT NULL
);
CREATE INDEX ix_market_data_stations_name ON market_data_stations (name_lower);
CREATE INDEX ix_market_data_stations_region ON market_data_stations (region_id);
