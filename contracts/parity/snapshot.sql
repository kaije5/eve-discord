-- Synthetic snapshot for the parity harness (G06.1). Applied to a freshly migrated database of
-- each backend before it starts. Fictional workspaces, characters and Discord users; every
-- timestamp is relative to the scenario clock 1765000000000. No production data.

-- Workspaces: ids are the harness's fixed ids for the aliases pilot-a, pilot-b, anon-less pilot-c.
INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES
 ('00000000000000000000000000000001', 'personal', 1764000000000),
 ('00000000000000000000000000000002', 'personal', 1764000000000);
INSERT INTO accounts_users (discord_user_id, workspace_id, created_at, consent_at, delivery_state, last_test_at) VALUES
 (700000000000000001, '00000000000000000000000000000001', 1764000000000, 1764000100000, 'ok', 1764000100000),
 (700000000000000002, '00000000000000000000000000000002', 1764000000000, 1764000100000, 'ok', 1764000100000);
INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at, owner_hash) VALUES
 (2112000001, '00000000000000000000000000000001', 'pilot-a', 1, 1764000000000, 'owner-pilot-a'),
 (2112000002, '00000000000000000000000000000002', 'pilot-b', 1, 1764000000000, 'owner-pilot-b');

-- Static data both backends read: item types and one station (fictional volumes).
INSERT INTO market_data_regions (region_id, name, name_lower) VALUES (10000002, 'The Forge', 'the forge');
INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES
 (60003760, 'Jita IV - Moon 4 - Caldari Navy Assembly Plant', 'jita iv - moon 4 - caldari navy assembly plant', 10000002);
INSERT INTO market_data_types (type_id, name, name_lower, market_group_id, marketable, volume_micro_m3) VALUES
 (34, 'Tritanium', 'tritanium', 1857, 1, 10000),
 (35, 'Pyerite', 'pyerite', 1857, 1, 10000),
 (36, 'Mexallon', 'mexallon', 1857, 1, 10000),
 (2268, 'Water', 'water', 1333, 1, 400000),
 (9999001, 'Parity Product', 'parity product', 500, 1, 1000000);

-- A consented character with one current stock snapshot, and a second workspace with another.
INSERT INTO inventory_snapshots (snapshot_id, workspace_id, character_id, observed_at, committed_at, skipped_invalid, is_current) VALUES
 (1, '00000000000000000000000000000001', 2112000001, 1764999000000, 1764999000000, 0, 1),
 (2, '00000000000000000000000000000002', 2112000002, 1764999000000, 1764999000000, 0, 1);
INSERT INTO inventory_groups (snapshot_id, root_location_id, root_kind, type_id, eligible, assembled, fitted, hold, non_transferable, unresolved) VALUES
 (1, 60003760, 'station', 34, 1000, 0, 0, 0, 0, 0),
 (1, 60003760, 'station', 35, 500, 0, 0, 0, 0, 0),
 (1, 60003760, 'station', 2268, 120, 0, 0, 0, 0, 0),
 (2, 60003760, 'station', 34, 77, 0, 0, 0, 0, 0);

-- Colonies: one planet with an extractor that expires three hours after the scenario clock start,
-- a storage pin holding 300 units, a route, and a reminder owed two hours before the expiry.
INSERT INTO colonies_observations (workspace_id, character_id, observed_at) VALUES
 ('00000000000000000000000000000001', 2112000001, 1764999000000);
INSERT INTO colonies_layouts (workspace_id, character_id, planet_id, planet_type, solar_system_id, upgrade_level, last_update, observed_at) VALUES
 ('00000000000000000000000000000001', 2112000001, 40000001, 'barren', 30000001, 4, 1764999000000, 1764999000000);
INSERT INTO colonies_pins (workspace_id, character_id, planet_id, pin_id, type_id, role, product_type_id, cycle_secs, qty_per_cycle, heads, install_at, expiry_at, contents_observed) VALUES
 ('00000000000000000000000000000001', 2112000001, 40000001, 1, 2848, 'extractor', 2268, 1800, 100, 4, 1764996400000, 1765010800000, 1);
INSERT INTO colonies_pins (workspace_id, character_id, planet_id, pin_id, type_id, role, contents_observed) VALUES
 ('00000000000000000000000000000001', 2112000001, 40000001, 2, 2473, 'other', 1);
INSERT INTO colonies_pin_contents (workspace_id, character_id, planet_id, pin_id, type_id, amount) VALUES
 ('00000000000000000000000000000001', 2112000001, 40000001, 2, 2268, 300);
INSERT INTO colonies_routes (workspace_id, character_id, planet_id, route_id, source_pin, destination_pin, content_type, quantity) VALUES
 ('00000000000000000000000000000001', 2112000001, 40000001, 10, 1, 2, 2268, 100);
INSERT INTO colonies_reminders (reminder_id, workspace_id, character_id, planet_id, pin_id, expiry_at, lead_secs, state, created_at) VALUES
 ('a0000000000000000000000000000001', '00000000000000000000000000000001', 2112000001, 40000001, 1, 1765010800000, 7200, 'pending', 1764999000000);

-- Contracts: one outstanding item-exchange contract the character issued (imported), with its
-- items and the evidence of acceptance, and a source row; one expiry in the future.
INSERT INTO contracts_obligations (obligation_id, workspace_id, origin, character_id, contract_id, kind, role, status, title,
  start_location_id, end_location_id, isk_in, isk_out, collateral, volume_micro_m3, issued_at, expires_at, accepted_at, completed_at,
  days_to_complete, deadline_at, items_state, evidence_conflict, vanished, version, author, created_at, updated_at, last_seen_at) VALUES
 ('b0000000000000000000000000000001', '00000000000000000000000000000001', 'esi', 2112000001, 900000001, 'item_exchange', 'issuer', 'finished', 'Parity trade',
  60003760, NULL, 125000000, 0, 0, NULL, 1764990000000, 1765200000000, 1764995000000, 1764998000000, NULL, 1765100000000, 'known', 0, 0, 2, 'esi', 1764990000000, 1764995000000, 1764999000000);
INSERT INTO contracts_items (obligation_id, line, type_id, quantity, side, kind) VALUES
 ('b0000000000000000000000000000001', 0, 34, 400, 'give', 'stack'),
 ('b0000000000000000000000000000001', 1, 35, 50, 'receive', 'stack');
INSERT INTO contracts_evidence (obligation_id, kind, actor_id, at, first_seen_at) VALUES
 ('b0000000000000000000000000000001', 'accepted', 2112000009, 1764995000000, 1764996000000),
 ('b0000000000000000000000000000001', 'completed', 2112000009, 1764998000000, 1764998500000);
INSERT INTO contracts_sources (workspace_id, character_id, committed_at) VALUES
 ('00000000000000000000000000000001', 2112000001, 1764999000000);
