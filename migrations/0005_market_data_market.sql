-- Market data module (Phase 4): shared subscriptions, order snapshots, history and baselines.
-- Timestamps are UTC unix milliseconds. ISK values are integer hundredths.

CREATE TABLE market_data_subscriptions (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    region_id  INTEGER NOT NULL,
    type_id    INTEGER NOT NULL,
    demand     INTEGER NOT NULL DEFAULT 0 CHECK (demand >= 0),
    created_at INTEGER NOT NULL,
    UNIQUE (region_id, type_id)
);

-- The latest complete order snapshot of a market (one row per subscription).
CREATE TABLE market_data_snapshots (
    subscription_id INTEGER PRIMARY KEY REFERENCES market_data_subscriptions (id),
    observed_at     INTEGER NOT NULL,
    fetched_at      INTEGER NOT NULL,
    etag            TEXT,
    expires_at      INTEGER,
    order_count     INTEGER NOT NULL
);

-- Best prices per location for that snapshot; region and NPC scopes are derived from these rows.
CREATE TABLE market_data_snapshot_locations (
    subscription_id INTEGER NOT NULL REFERENCES market_data_subscriptions (id),
    location_id     INTEGER NOT NULL,
    best_sell       INTEGER,
    sell_volume     INTEGER NOT NULL,
    best_buy        INTEGER,
    buy_volume      INTEGER NOT NULL,
    PRIMARY KEY (subscription_id, location_id)
);

CREATE TABLE market_data_history (
    subscription_id INTEGER NOT NULL REFERENCES market_data_subscriptions (id),
    day             INTEGER NOT NULL,
    average         INTEGER NOT NULL,
    volume          INTEGER NOT NULL,
    order_count     INTEGER NOT NULL,
    PRIMARY KEY (subscription_id, day)
);

CREATE TABLE market_data_history_state (
    subscription_id INTEGER PRIMARY KEY REFERENCES market_data_subscriptions (id),
    etag            TEXT,
    expires_at      INTEGER,
    fetched_at      INTEGER NOT NULL
);

CREATE TABLE market_data_baselines (
    subscription_id INTEGER NOT NULL REFERENCES market_data_subscriptions (id),
    window_days     INTEGER NOT NULL,
    average         INTEGER NOT NULL,
    days_used       INTEGER NOT NULL,
    total_volume    INTEGER NOT NULL,
    computed_at     INTEGER NOT NULL,
    PRIMARY KEY (subscription_id, window_days)
);
