-- Market demand by named holder (ADR 0021). A holder is one interested party, such as one alert
-- ("market-alerts:<key>"). Holding and releasing are idempotent, so a caller that crashed between
-- its own commit and the demand call can repeat the call. `market_data_subscriptions.demand` stays
-- as the holder count, recomputed in the same transaction as every holder change.
CREATE TABLE market_data_demand_holders (
    holder          TEXT    PRIMARY KEY,
    subscription_id INTEGER NOT NULL REFERENCES market_data_subscriptions (id),
    created_at      INTEGER NOT NULL
);

CREATE INDEX ix_market_data_demand_holders_subscription
    ON market_data_demand_holders (subscription_id);

-- Before this migration nothing in production raised demand (no module consumed markets yet), so
-- any count is test residue without a holder. Align the count with the holders (none).
UPDATE market_data_subscriptions SET demand = 0;
