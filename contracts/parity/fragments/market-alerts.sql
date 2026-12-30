-- Three alerts on one market (The Forge, Tritanium): two are met by the recorded order book (best
-- sell 120.00), one is not. Creating an alert is a chat command, so the rows a creation writes are
-- seeded: the alert, the market subscription it holds demand on, and the holder that names it.
INSERT INTO market_data_subscriptions (id, region_id, type_id, demand, created_at) VALUES (1, 10000002, 34, 3, 1764990000000);
INSERT INTO market_data_demand_holders (holder, subscription_id, created_at) VALUES
 ('market-alerts:dk-alpha', 1, 1764990000000),
 ('market-alerts:dk-bravo', 1, 1764990000000),
 ('market-alerts:dk-charlie', 1, 1764990000000);
INSERT INTO market_alerts_alerts (alert_id, demand_key, owner_id, region_id, type_id, scope, location_id, side, kind, direction,
  price_threshold, percent_threshold, window_days, repeat, cooldown_ms, hysteresis, status, phase, version, created_at, updated_at) VALUES
 (1, 'dk-alpha',   700000000000000001, 10000002, 34, 'region', NULL, 'sell', 'price', 'above', 10000, NULL, NULL, 1, 3600000, '0', 'active', 'unknown', 0, 1764990000000, 1764990000000),
 (2, 'dk-bravo',   700000000000000002, 10000002, 34, 'region', NULL, 'sell', 'price', 'above', 11000, NULL, NULL, 0, 3600000, '0', 'active', 'unknown', 0, 1764990000000, 1764990000000),
 (3, 'dk-charlie', 700000000000000001, 10000002, 34, 'region', NULL, 'sell', 'price', 'below',  5000, NULL, NULL, 1, 3600000, '0', 'active', 'unknown', 0, 1764990000000, 1764990000000);
