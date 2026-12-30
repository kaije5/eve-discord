-- Synthetic Rust-era population for the G06.6 cutover rehearsal (docs/operations/backup-restore.md).
--
-- Applied to a database that has the L02 / v0.1.0-rc.6 schema (shared migrations 0001 to 0050).
-- Every value is invented: identifiers are counters, names are placeholders, ciphertexts are two
-- bytes and no value comes from a deployment, a backup or a person. Times are the fixed millisecond
-- 1790000000000 (2026-09-22, before any rehearsal clock), so a run does not depend on the clock of the machine.
--
-- It covers every kind of pending effect the cutover tool classifies (ADR 0044): outbox rows in
-- each state, a running attempt, a send that may have left (one `sending` notification), a job
-- that finished but whose outbox row was never acknowledged, grants in two states, a pending
-- purge and a pending character removal, reservations and holds, a reminder, and schedules both
-- overdue and not.

INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES
  ('00000000000000000000000000000001', 1), ('00000000000000000000000000000002', 1);
INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at) VALUES
  (1001, '00000000000000000000000000000001', 1, 1), (1002, '00000000000000000000000000000002', 1, 1);
-- The owner hash of character 9001 is what the fake login of the rehearsal proves again.
INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at, owner_hash) VALUES
  (9001, '00000000000000000000000000000001', 'Alpha', 1, 1, 'owner-Alpha'),
  (9002, '00000000000000000000000000000002', 'Beta', 1, 1, 'owner-Beta');

-- Rust-sealed credentials: two bytes, a key id the Go backend does not know.
INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, scopes, generation, status, refresh_ciphertext, key_id, created_at, updated_at) VALUES
  ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1', '00000000000000000000000000000001', 9001, 'owner-Alpha', 'esi-assets.read_assets.v1', 3, 'active', '\x0102'::bytea, 'rust-key-1', 1, 1),
  ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2', '00000000000000000000000000000002', 9002, 'owner-Beta', 'esi-assets.read_assets.v1', 1, 'needs_reauth', '\x0304'::bytea, 'rust-key-1', 1, 1);
INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1', 'assets', 1);
INSERT INTO grants_sync_state (grant_id, source, error_state) VALUES ('aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1', 'assets', 'ok');
-- Durable obligations the cutover must carry forward untouched.
INSERT INTO grants_pending_purges (workspace_id, character_id, features, seq) VALUES ('00000000000000000000000000000001', 9100, 'assets', 1);
INSERT INTO grants_purge_seq (id, next) VALUES (1, 2) ON CONFLICT DO NOTHING;
INSERT INTO accounts_pending_removals (workspace_id, character_id) VALUES ('00000000000000000000000000000002', 9101);

-- Reference data the market module reads (normally filled by the static-data sync).
INSERT INTO market_data_regions (region_id, name, name_lower) VALUES (10000002, 'The Forge', 'the forge');
INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES (34, 'Tritanium', 'tritanium', 1);
INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES (60003760, 'Jita IV - Moon 4', 'jita iv - moon 4', 10000002);

INSERT INTO market_alerts_alerts (demand_key, owner_id, region_id, type_id, scope, side, kind, direction, price_threshold, repeat, cooldown_ms, status, created_at, updated_at)
  VALUES ('0123456789abcdef0123456789abcdef', 1001, 10000002, 34, 'region', 'sell', 'price', 'below', 500, 1, 0, 'active', 1, 1);
INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
  SELECT 'ev' || g, (SELECT alert_id FROM market_alerts_alerts ORDER BY alert_id LIMIT 1), 1001, 'triggered', 400, 1, 'pending', 1
  FROM generate_series(0, 6) AS g;
-- Seven notifications in seven states. ev2 is `sending`: the Rust process stopped after the claim,
-- so whether the message reached Discord is unknown. It must never be sent again.
INSERT INTO market_alerts_notifications (event_id, state, attempts, updated_at)
  SELECT e.event_id, s.state, s.attempts, 1
  FROM market_alerts_events e
  JOIN (VALUES ('ev0', 'pending', 0), ('ev1', 'pending', 2), ('ev2', 'sending', 1), ('ev3', 'sent', 1),
               ('ev4', 'failed', 4), ('ev5', 'suppressed_no_consent', 0), ('ev6', 'cancelled', 0)) AS s(k, state, attempts)
    ON s.k = e.event_key;

INSERT INTO inventory_reservations (reservation_id, workspace_id, idempotency_key, request_digest, owner_ref, location_id, type_id, quantity, state, created_at, updated_at) VALUES
  ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1', '00000000000000000000000000000001', 'r1', 'd', 'trip:1', 60003760, 34, 100, 'active', 1, 1),
  ('bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2', '00000000000000000000000000000001', 'r2', 'd', 'trip:1', 60003760, 35, 10, 'released', 1, 1);
INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ('00000000000000000000000000000001', 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb3');
INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label, version, created_at, updated_at)
  VALUES ('cccccccccccccccccccccccccccccccc', '00000000000000000000000000000001', 'Synthetic trip', 'A', 'B', 1, 1, 1);
INSERT INTO logistics_holds (hold_id, trip_id, workspace_id, name, capacity_micro_m3, specialised)
  VALUES ('dddddddddddddddddddddddddddddddd', 'cccccccccccccccccccccccccccccccc', '00000000000000000000000000000001', 'Hold', 1000000, 0);
INSERT INTO contracts_obligations (obligation_id, workspace_id, origin, kind, status, title, isk_in, isk_out, collateral, items_state, version, author, created_at, updated_at, deadline_at)
  VALUES ('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', '00000000000000000000000000000001', 'manual', 'courier', 'outstanding', 'Synthetic contract', 0, 12345, 0, 'none', 1, 'tester', 1, 1, 9);
INSERT INTO contracts_reminders (reminder_id, workspace_id, obligation_id, deadline_at, threshold_secs, state, created_at)
  VALUES ('ffffffffffffffffffffffffffffffff', '00000000000000000000000000000001', 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', 9, 3600, 'pending', 1);

-- The Rust outbox. The last hex digit of the event id is the row number.
--   k-settled .............. published and succeeded: history, stays.
--   k-pending-but-done ..... the job finished and its guard exists, but the outbox row was never
--                            acknowledged ("a job committed before acknowledgment"). It must not run again.
INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at) VALUES
  ('00000000000000000000000000000001', 'FetchMarketOrders',    'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-notstarted',       'pending',   1790000000000, 1790000000000),
  ('00000000000000000000000000000002', 'EvaluateMarketAlerts', 'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-published-unrun',  'published', 1790000000000, 1790000000000),
  ('00000000000000000000000000000003', 'SendNotification',     'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-send-unrun',       'pending',   1790000000000, 1790000000000),
  ('00000000000000000000000000000004', 'SendNotification',     'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-send-retry',       'pending',   1790000000000, 1790000000000),
  ('00000000000000000000000000000005', 'SendNotification',     'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-send-running',     'published', 1790000000000, 1790000000000),
  ('00000000000000000000000000000006', 'SendNotification',     'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-send-abandoned',   'published', 1790000000000, 1790000000000),
  ('00000000000000000000000000000007', 'SampleMonitoring',     'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-internal-running', 'published', 1790000000000, 1790000000000),
  ('00000000000000000000000000000008', 'FetchMarketHistory',   'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-settled',          'published', 1790000000000, 1790000000000),
  ('00000000000000000000000000000009', 'SendNotification',     'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-dead',             'published', 1790000000000, 1790000000000),
  ('0000000000000000000000000000000a', 'SyncStaticData',       'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-pending-but-done', 'pending',   1790000000000, 1790000000000),
  ('0000000000000000000000000000000b', 'FetchMarketOrders',    'jobs:maintenance', '{"attempt":0,"payload":{}}', 'k-failed-terminal',  'failed',    1790000000000, 1790000000000);
INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at, finished_at, error_category, retry_at) VALUES
  ('00000000000000000000000000000004', 0, 'SendNotification',   'k-send-retry',       'c', 'retry',         1790000000000, 1790000000000, NULL,        1790000001000),
  ('00000000000000000000000000000005', 0, 'SendNotification',   'k-send-running',     'c', 'running',       1790000000000, NULL,          NULL,        NULL),
  ('00000000000000000000000000000006', 0, 'SendNotification',   'k-send-abandoned',   'c', 'failed',        1790000000000, 1790000000000, 'Abandoned', NULL),
  ('00000000000000000000000000000007', 0, 'SampleMonitoring',   'k-internal-running', 'c', 'running',       1790000000000, NULL,          NULL,        NULL),
  ('00000000000000000000000000000008', 0, 'FetchMarketHistory', 'k-settled',          'c', 'succeeded',     1790000000000, 1790000000000, NULL,        NULL),
  ('00000000000000000000000000000009', 0, 'SendNotification',   'k-dead',             'c', 'dead_lettered', 1790000000000, 1790000000000, NULL,        NULL),
  ('0000000000000000000000000000000a', 0, 'SyncStaticData',     'k-pending-but-done', 'c', 'succeeded',     1790000000000, 1790000000000, NULL,        NULL);
INSERT INTO job_completion_guards (idempotency_key) VALUES ('k-settled'), ('k-pending-but-done');

INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at) VALUES
  ('retention',         'maintenance', 'RunRetention',     1, '{}', 600000, 1789999995000, 1, 1),
  ('monitoring-sample', 'maintenance', 'SampleMonitoring', 1, '{}', 60000,  1790000005000, 1, 1),
  ('grants-sync:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1:assets', 'authrefresh', 'grants.sync', 1, '{}', 3600000, 1789999999999, 1, 1),
  ('one-shot',          'maintenance', 'RunRetention',     1, '{}', NULL,   1789999999991, 1, 1),
  ('disabled-old',      'maintenance', 'RunRetention',     1, '{}', 1000,   5,             0, 1);
