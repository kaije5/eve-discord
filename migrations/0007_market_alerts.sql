-- Market alerts module (Phase 5): alert configuration, evaluation state and durable alert events.
-- Timestamps are UTC unix milliseconds. ISK values are integer hundredths. Percentages are exact
-- decimal strings. See docs/architecture/alert-engine.md.

CREATE TABLE market_alerts_alerts (
    alert_id          INTEGER PRIMARY KEY AUTOINCREMENT,
    -- Random key naming this alert's market-demand holder ("market-alerts:<demand_key>", ADR 0021).
    demand_key        TEXT    NOT NULL UNIQUE,
    owner_id          INTEGER NOT NULL,
    region_id         INTEGER NOT NULL,
    type_id           INTEGER NOT NULL,
    scope             TEXT    NOT NULL CHECK (scope IN ('region', 'npc-stations', 'location')),
    location_id       INTEGER,
    side              TEXT    NOT NULL CHECK (side IN ('sell', 'buy')),
    kind              TEXT    NOT NULL CHECK (kind IN ('price', 'average')),
    direction         TEXT    NOT NULL CHECK (direction IN ('above', 'below')),
    price_threshold   INTEGER,
    percent_threshold TEXT,
    window_days       INTEGER,
    repeat            INTEGER NOT NULL CHECK (repeat IN (0, 1)),
    cooldown_ms       INTEGER NOT NULL CHECK (cooldown_ms >= 0),
    hysteresis        TEXT    NOT NULL DEFAULT '0',
    status            TEXT    NOT NULL CHECK (status IN ('active', 'paused', 'completed', 'deleted')),
    phase             TEXT    NOT NULL DEFAULT 'unknown'
        CHECK (phase IN ('unknown', 'armed', 'met', 'waiting')),
    -- Raised by every state write; evaluation writes only when it read the current version.
    version           INTEGER NOT NULL DEFAULT 0,
    -- Snapshot time of the newest observation evaluated; older observations are rejected.
    last_observed_at  INTEGER,
    last_evaluated_at INTEGER,
    last_trigger_at   INTEGER,
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    CHECK ((scope = 'location') = (location_id IS NOT NULL)),
    CHECK ((kind = 'price' AND price_threshold > 0 AND percent_threshold IS NULL
                AND window_days IS NULL)
        OR (kind = 'average' AND price_threshold IS NULL AND percent_threshold IS NOT NULL
                AND window_days > 0))
);

CREATE INDEX ix_market_alerts_alerts_market
    ON market_alerts_alerts (region_id, type_id) WHERE status = 'active';
CREATE INDEX ix_market_alerts_alerts_owner ON market_alerts_alerts (owner_id, status);

-- One row per crossing. `event_key` is unique, so a retried evaluation cannot record it twice.
-- `delivery` is decided when the event is recorded; Phase 6 sends the 'pending' ones.
CREATE TABLE market_alerts_events (
    event_id    INTEGER PRIMARY KEY AUTOINCREMENT,
    event_key   TEXT    NOT NULL UNIQUE,
    alert_id    INTEGER NOT NULL REFERENCES market_alerts_alerts (alert_id),
    owner_id    INTEGER NOT NULL,
    outcome     TEXT    NOT NULL CHECK (outcome IN ('triggered', 'cooldown')),
    price       INTEGER NOT NULL,
    baseline    INTEGER,
    deviation   TEXT,
    observed_at INTEGER NOT NULL,
    delivery    TEXT    NOT NULL CHECK (delivery IN
        ('pending', 'suppressed_cooldown', 'suppressed_no_consent', 'suppressed_blocked')),
    created_at  INTEGER NOT NULL
);

CREATE INDEX ix_market_alerts_events_alert ON market_alerts_events (alert_id, event_id);
