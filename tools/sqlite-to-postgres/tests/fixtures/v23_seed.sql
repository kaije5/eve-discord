-- Synthetic data for every application table at SQLite version 23. No real identifiers.
-- Removed highest rows keep AUTOINCREMENT high-water marks above MAX(id).

INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, attempts,
        available_at, created_at, published_at, last_error) VALUES
    ('e1', 't', 'q', '{"a":1}', 'k1', 'published', 1, 10, 5, 11, NULL),
    ('e2', 't', 'q', '{}', 'k2', 'pending', 0, 9223372036854775807, 6, NULL, NULL),
    ('e3', 't', 'q', '{}', 'k3', 'failed', 3, 10, 7, NULL, 'boom');
DELETE FROM outbox WHERE event_id = 'e3';

INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status,
        started_at, finished_at, error_category, error_message, retry_at) VALUES
    ('j1', 0, 'T', 'ik1', 'c1', 'succeeded', 1, 2, NULL, NULL, NULL),
    ('j2', 0, 'T', 'ik9', 'c2', 'failed', 1, 2, 'permanent', 'x', NULL),
    ('j2', 1, 'T', 'ik9', 'c2', 'retry', 3, 4, 'transient', 'y', 99),
    ('j3', 0, 'T', 'ik2', 'c3', 'succeeded', 1, 2, NULL, NULL, NULL);
-- Retention: the trigger records the key in job_completion_guards.
DELETE FROM job_executions WHERE job_id = 'j3';

INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms,
        next_run_at, enabled, updated_at) VALUES
    ('s1', 'q', 't', 1, '{}', 60000, 100, 1, 50),
    ('s2', 'q', 't', 1, '{}', NULL, 100, 0, 50);

INSERT INTO market_data_sde_release (id, release_id, fingerprint, imported_at)
    VALUES (1, 'rel', 'fp', 5);
INSERT INTO market_data_types (type_id, name, name_lower, market_group_id, marketable, volume_micro_m3)
    VALUES (34, 'Tritanium', 'tritanium', 1857, 1, 1000), (35, 'Pyérite', 'pyérite', NULL, 0, NULL);
INSERT INTO market_data_regions (region_id, name, name_lower) VALUES (10000002, 'The Forge', 'the forge');
INSERT INTO market_data_stations (station_id, name, name_lower, region_id)
    VALUES (60003760, 'Jita IV', 'jita iv', 10000002);

INSERT INTO market_data_subscriptions (region_id, type_id, demand, created_at) VALUES
    (10000002, 34, 2, 100), (10000002, 35, 0, 100), (10000043, 34, 0, 100);
DELETE FROM market_data_subscriptions WHERE id = 3;
INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, etag, expires_at,
        order_count, levels_stored) VALUES
    (1, 1000, 1001, 'etag', 2000, 10, 1), (2, 1000, 1001, NULL, NULL, 0, 0);
INSERT INTO market_data_snapshot_locations (subscription_id, location_id, best_sell, sell_volume,
        best_buy, buy_volume, asks_truncated, bids_truncated) VALUES
    (1, 60003760, 100, 5, 90, 6, 0, 1), (1, 60003761, NULL, 0, NULL, 0, 0, 0);
INSERT INTO market_data_snapshot_levels (subscription_id, location_id, side, rank, price, volume)
    VALUES (1, 60003760, 'ask', 0, 100, 5), (1, 60003760, 'bid', 0, 90, 3);
INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) VALUES
    (1, 19000, 100, 5, 2), (1, 19001, 9223372036854775807, 6, 3);
INSERT INTO market_data_history_state (subscription_id, etag, expires_at, fetched_at)
    VALUES (1, 'e', NULL, 100), (2, NULL, 50, 100);
INSERT INTO market_data_baselines (subscription_id, window_days, average, days_used, total_volume,
        computed_at) VALUES (1, 7, 100, 7, 70, 100);
INSERT INTO market_data_demand_holders (holder, subscription_id, created_at)
    VALUES ('alerts:1', 1, 100);

INSERT INTO market_alerts_alerts (demand_key, owner_id, region_id, type_id, scope, location_id,
        side, kind, direction, price_threshold, percent_threshold, window_days, repeat,
        cooldown_ms, hysteresis, status, phase, version, last_observed_at, last_evaluated_at,
        last_trigger_at, created_at, updated_at, covered_observed_at, covered_baseline_revision,
        covered_inputs_valid) VALUES
    ('dk1', 111, 10000002, 34, 'region', NULL, 'sell', 'price', 'below', 1000, NULL, NULL, 1,
        3600000, '0', 'active', 'armed', 0, 500, 500, NULL, 100, 100, 500, NULL, 1),
    ('dk2', 111, 10000002, 34, 'location', 60003760, 'buy', 'average', 'above', NULL, '5', 7, 0,
        0, '0.5', 'paused', 'unknown', 2, NULL, NULL, NULL, 100, 100, NULL, NULL, NULL),
    ('dk3', 222, 10000002, 35, 'npc-stations', NULL, 'sell', 'price', 'above', 5, NULL, NULL, 0,
        0, '0', 'deleted', 'unknown', 0, NULL, NULL, NULL, 100, 100, NULL, NULL, NULL);
DELETE FROM market_alerts_alerts WHERE alert_id = 3;
INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, baseline,
        deviation, observed_at, delivery, created_at) VALUES
    ('ev1', 1, 111, 'triggered', 1200, NULL, NULL, 500, 'pending', 500),
    ('ev2', 2, 111, 'cooldown', 1300, 1000, '12.5', 501, 'suppressed_cooldown', 501),
    ('ev3', 1, 111, 'triggered', 1, NULL, NULL, 502, 'pending', 502);
DELETE FROM market_alerts_events WHERE event_id = 3;
INSERT INTO market_alerts_notifications (event_id, state, attempts, pause_enabled, last_error,
        updated_at, next_attempt_at) VALUES
    (1, 'sent', 1, 1, NULL, 600, NULL), (2, 'failed', 4, 0, 'err', 700, 800);

INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'personal', 10),
    ('b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 'personal', 11),
    ('c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3', 'personal', 12);
INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at, delivery_state,
        delivery_code, delivery_checked_at, last_test_at) VALUES
    (111, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 10, 20, 'ok', NULL, 30, NULL),
    (222, 'b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 11, NULL, 'needs_attention', '50007', 31, 32);
INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary,
        linked_at, owner_hash) VALUES
    (90000001, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'Pilot One', 1, 100, 'hash1'),
    (90000002, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'Alt Ünicode', 0, 101, NULL),
    (90000003, 'b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 'Pilot Two', 1, 102, 'hash3');

-- Ciphertext is arbitrary bytes: NUL, 0xFF and an empty value must survive unchanged.
INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, scopes, generation,
        status, refresh_ciphertext, key_id, created_at, updated_at) VALUES
    ('d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 90000001, 'hash1',
        'esi-assets.read_assets.v1', 1, 'active', x'00ff10800a0d2700', 'k1', 100, 101),
    ('e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5', 'b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 90000003, 'hash3',
        'esi-contracts.read_character_contracts.v1', 3, 'needs_reauth', x'', 'k2', 100, 102);
INSERT INTO grants_features (grant_id, feature, enabled_at) VALUES
    ('d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4', 'contracts', 100),
    ('d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4', 'inventory', 100);
INSERT INTO grants_sync_state (grant_id, source, last_complete_at, last_attempt_at,
        next_eligible_at, error_state, failures, etag) VALUES
    ('d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4', 'assets', 100, 100, 200, 'ok', 0, 'etag'),
    ('d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4', 'contracts', NULL, NULL, NULL, 'rate_limited', 2, NULL);
INSERT INTO grants_pending_purges (workspace_id, character_id, features, seq)
    VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 90000009, 'inventory', 7);
UPDATE grants_purge_seq SET next = 9;
INSERT INTO accounts_pending_removals (workspace_id, character_id)
    VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 90000010);

INSERT INTO monitoring_state (id, last_slot, sampled_at, status, assessment)
    VALUES (1, 5, 100, 'ok', 'fine');
INSERT INTO monitoring_buckets (bucket_start, samples, unknown_samples, first_sampled_at,
        last_sampled_at, max_gap_ms) VALUES (900000, 3, 0, 900001, 1700000, 5),
        (1800000, 1, 1, 1800001, 1800001, 0);
INSERT INTO monitoring_bucket_series (bucket_start, series, last_status, worst_status, expected,
        current, outstanding, oldest_due_age_secs, outcomes) VALUES
    (900000, 's', 'ok', 'ok', 1, 1, 0, NULL, '{}'), (900000, 't', 'ok', 'ok', NULL, NULL, NULL, 4, '{}');
INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, updated_at,
        resolved_at) VALUES
    ('c', 'r', 'degraded', 1, 10, 11, 12), ('c', 'r', 'failing', 2, 20, 21, NULL),
    ('c', 'gone', 'failing', 0, 30, 31, 32);
DELETE FROM monitoring_incidents WHERE id = 3;

INSERT INTO inventory_snapshots (workspace_id, character_id, observed_at, committed_at,
        skipped_invalid, is_current) VALUES
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 90000001, 100, 101, 0, 0),
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 90000001, NULL, 102, 2, 1),
    ('b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 90000003, 100, 103, 0, 1);
DELETE FROM inventory_snapshots WHERE snapshot_id = 3;
INSERT INTO inventory_groups (snapshot_id, root_location_id, root_kind, type_id, eligible,
        assembled, fitted, hold, non_transferable, unresolved) VALUES
    (2, 60003760, 'station', 34, 5, 3, 1, 0, 0, 1), (2, 60003760, 'other', 35, 0, 0, 0, 0, 0, 0);
INSERT INTO inventory_manual_stock (stock_id, workspace_id, location_id, type_id, quantity, author,
        created_at, updated_at, version) VALUES
    ('f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6f6', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 60003760, 34, 10,
        'me', 100, 101, 1);
INSERT INTO inventory_aliases (workspace_id, location_id, alias, updated_at)
    VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 60003760, 'Home', 100);
INSERT INTO inventory_floors (workspace_id, type_id, quantity, updated_at)
    VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 34, 5, 100);
INSERT INTO inventory_reservations (reservation_id, workspace_id, idempotency_key, request_digest,
        owner_ref, source_character_id, location_id, type_id, quantity, state, created_at,
        updated_at) VALUES
    ('0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'idem1', 'dig',
        'owner', 90000001, 60003760, 34, 3, 'active', 100, 100),
    ('1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'idem2', 'dig2',
        'owner', NULL, 60003760, 35, 1, 'released', 100, 101);

INSERT INTO contracts_obligations (obligation_id, workspace_id, origin, character_id, contract_id,
        kind, role, status, title, start_location_id, end_location_id, isk_in, isk_out, collateral,
        volume_micro_m3, issued_at, expires_at, accepted_at, completed_at, days_to_complete,
        deadline_at, items_state, evidence_conflict, vanished, version, author, created_at,
        updated_at, last_seen_at) VALUES
    ('2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'esi', 90000001, 555,
        'courier', 'issuer', 'in_progress', 'Haul', 60003760, 60003761, 0, 100, 5, 100, 1, 2, 3,
        NULL, 7, 1000, 'known', 0, 0, 2, 'esi', 100, 101, 102),
    ('3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d3d', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'manual', NULL, NULL,
        'item_exchange', NULL, 'outstanding', 'Manual', NULL, NULL, 0, 0, 0, NULL, NULL, NULL,
        NULL, NULL, NULL, NULL, 'none', 1, 1, 1, 'me', 100, 100, NULL);
INSERT INTO contracts_items (obligation_id, line, type_id, quantity, side, kind) VALUES
    ('2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 0, 34, 5, 'give', 'stack'),
    ('2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 1, 35, 1, 'receive', 'singleton');
INSERT INTO contracts_evidence (obligation_id, kind, actor_id, at, first_seen_at)
    VALUES ('2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 'accepted', 90000001, 3, 4);
INSERT INTO contracts_reviews (obligation_id, acknowledged_version, acknowledged_at, author)
    VALUES ('2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 1, 100, 'me');
INSERT INTO contracts_reminders (reminder_id, workspace_id, obligation_id, deadline_at,
        threshold_secs, state, created_at, resolved_at) VALUES
    ('4e4e4e4e4e4e4e4e4e4e4e4e4e4e4e4e', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1',
        '2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 1000, 3600, 'pending', 100, NULL),
    ('5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f5f', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1',
        '2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 1000, 600, 'sent', 100, 200);
INSERT INTO contracts_sources (workspace_id, character_id, committed_at, observed_at,
        skipped_invalid, skipped_other) VALUES
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 90000001, 100, NULL, 0, 2);

INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label,
        out_gate_jumps, out_wormholes, in_gate_jumps, in_wormholes, exit_label, exit_kind,
        exit_reported_at, cancelled_at, version, created_at, updated_at) VALUES
    ('6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'Run', 'Jita',
        'Home', 5, 1, NULL, NULL, 'C247', 'wormhole', 150, NULL, 3, 100, 160),
    ('7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b7b', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'Cancelled', 'A',
        'B', NULL, NULL, NULL, NULL, NULL, NULL, NULL, 170, 1, 100, 170);
INSERT INTO logistics_holds (hold_id, trip_id, workspace_id, name, capacity_micro_m3, specialised)
    VALUES ('8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c', '6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a',
        'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'Hold', 1000000, 1);
INSERT INTO logistics_hold_types (hold_id, type_id)
    VALUES ('8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c', 34);
INSERT INTO logistics_lines (line_id, trip_id, workspace_id, leg, hold_id, type_id, quantity,
        unit_volume_micro_m3, source_kind, source_character_id, source_location_id,
        requirement_ref, value_limit_hundredths, reservation_id, revision, collected, delivered,
        returned, lost, created_at, updated_at) VALUES
    ('9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d', '6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a',
        'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'outbound', '8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c', 34, 10,
        100, 'character', 90000001, 60003760, 'req-1', 9223372036854775807,
        '0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a', 4, 6, 3, 1, 1, 100, 160),
    ('aeaeaeaeaeaeaeaeaeaeaeaeaeaeaeae', '6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a',
        'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'return', '8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c8c', 35, 1,
        10, NULL, NULL, NULL, 'req-2', NULL, NULL, 1, 0, 0, 0, 0, 100, 100);
INSERT INTO logistics_events (workspace_id, trip_id, line_id, kind, type_id, quantity, total_after,
        channel, at) VALUES
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', '6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a',
        '9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d', 'collected', 34, 6, 6, 'web', 120),
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', '6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a',
        '9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d', 'delivered', 34, 3, 3, 'discord', 130),
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', '6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a6a',
        '9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d9d', 'lost', 34, 1, 1, 'web', 140);
DELETE FROM logistics_events WHERE kind = 'lost';
INSERT INTO logistics_pending_releases (workspace_id, reservation_id)
    VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', '0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a');
