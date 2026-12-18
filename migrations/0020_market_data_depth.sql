-- Market data depth (P04, ADR 0031): the best price levels of each location's order book, so an
-- appraisal can walk depth instead of reusing one best price. At most 10 levels per side are kept
-- (`MAX_LEVELS`); `*_truncated` says more units exist beyond the last stored level. The rows
-- belong to the snapshot: they are replaced with it and removed with it.

ALTER TABLE market_data_snapshots ADD COLUMN levels_stored INTEGER NOT NULL DEFAULT 0
    CHECK (levels_stored IN (0, 1));
ALTER TABLE market_data_snapshot_locations ADD COLUMN asks_truncated INTEGER NOT NULL DEFAULT 0
    CHECK (asks_truncated IN (0, 1));
ALTER TABLE market_data_snapshot_locations ADD COLUMN bids_truncated INTEGER NOT NULL DEFAULT 0
    CHECK (bids_truncated IN (0, 1));

CREATE TABLE market_data_snapshot_levels (
    subscription_id INTEGER NOT NULL
        REFERENCES market_data_snapshots (subscription_id) ON DELETE CASCADE,
    location_id     INTEGER NOT NULL,
    side            TEXT    NOT NULL CHECK (side IN ('ask', 'bid')),
    -- 0 is the best level of the side.
    rank            INTEGER NOT NULL CHECK (rank >= 0),
    price           INTEGER NOT NULL CHECK (price > 0),
    volume          INTEGER NOT NULL CHECK (volume > 0),
    PRIMARY KEY (subscription_id, location_id, side, rank)
) WITHOUT ROWID;
