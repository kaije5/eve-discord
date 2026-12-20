#!/usr/bin/env bash
# Run only against an empty disposable database. All changes roll back.
#
# Checks the PostgreSQL baseline in one transaction: pinned structure totals (so a silent edit
# to the baseline fails), then behaviour that the SQLite schema guaranteed: ownership
# cascades, partial unique indexes, CHECK constraints, identity columns, binary values and
# the job completion trigger. Usage: scripts/check-postgres-schema.sh [psql command ...]
set -euo pipefail
cd "$(dirname "$0")/.."
{
  echo 'BEGIN;'
  cat migrations/postgres/0001_baseline.sql || exit 1
  cat <<'SQL'
CREATE FUNCTION pg_temp.rejects(stmt text) RETURNS boolean LANGUAGE plpgsql AS $$
BEGIN
  EXECUTE stmt;
  RETURN false;
EXCEPTION WHEN integrity_constraint_violation THEN
  RETURN true;
END $$;

CREATE FUNCTION pg_temp.expect(ok boolean, what text) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
  IF ok IS DISTINCT FROM true THEN
    RAISE EXCEPTION 'schema check failed: %', what;
  END IF;
END $$;

-- Structure pinned to the SQLite history (versions 1-23): any edit to the baseline must
-- update these numbers on purpose. Parity with SQLite is proved by the transfer tool.
DO $$
DECLARE s text := current_schema();
BEGIN
  PERFORM pg_temp.expect((SELECT count(*) FROM information_schema.tables
      WHERE table_schema = s AND table_type = 'BASE TABLE') = 50, '50 application tables');
  PERFORM pg_temp.expect((SELECT count(*) FROM information_schema.columns
      WHERE table_schema = s AND is_identity = 'YES') = 7, '7 identity columns');
  PERFORM pg_temp.expect((SELECT count(*) FROM pg_constraint c
      JOIN pg_namespace n ON n.oid = c.connamespace
      WHERE n.nspname = s AND c.contype = 'f') = 37, '37 foreign keys');
  PERFORM pg_temp.expect((SELECT count(*) FROM pg_constraint c
      JOIN pg_namespace n ON n.oid = c.connamespace
      WHERE n.nspname = s AND c.contype = 'f' AND c.confdeltype = 'c') = 27,
      '27 ON DELETE CASCADE keys');
  PERFORM pg_temp.expect((SELECT count(*) FROM pg_constraint c
      JOIN pg_namespace n ON n.oid = c.connamespace
      WHERE n.nspname = s AND c.contype = 'c') = 155, '155 CHECK constraints');
  PERFORM pg_temp.expect((SELECT count(*) FROM pg_constraint c
      JOIN pg_namespace n ON n.oid = c.connamespace
      WHERE n.nspname = s AND c.contype = 'u') = 11, '11 unique constraints');
  PERFORM pg_temp.expect((SELECT count(*) FROM pg_indexes WHERE schemaname = s) = 95,
      '95 indexes including key indexes');
  PERFORM pg_temp.expect((SELECT count(*) FROM pg_trigger t
      JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
      WHERE n.nspname = s AND NOT t.tgisinternal) = 1, 'one trigger');
  PERFORM pg_temp.expect((SELECT next FROM grants_purge_seq WHERE id = 1) IS NOT DISTINCT FROM 0,
      'purge counter seeded at 0');
END $$;

-- Ownership roots and cascades.
INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES
    ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 1), ('b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 1);
INSERT INTO accounts_users (discord_user_id, workspace_id, created_at)
    VALUES (1, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 1);
INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at)
    VALUES (10, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'One', 1, 1);
INSERT INTO inventory_floors (workspace_id, type_id, quantity, updated_at)
    VALUES ('b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 34, 1, 1);
INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label,
        version, created_at, updated_at)
    VALUES ('7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a', 'b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 'T', 'A', 'B', 1, 1, 1);
INSERT INTO logistics_holds (hold_id, trip_id, workspace_id, name, capacity_micro_m3, specialised)
    VALUES ('8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b8b', '7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a7a',
            'b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2', 'H', 100, 0);
DO $$
BEGIN
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$DELETE FROM accounts_workspaces WHERE workspace_id = 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1'$q$),
      'a workspace with users cannot be removed');
  DELETE FROM accounts_workspaces WHERE workspace_id = 'b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2';
  PERFORM pg_temp.expect((SELECT count(*) FROM inventory_floors) = 0
      AND (SELECT count(*) FROM logistics_trips) = 0
      AND (SELECT count(*) FROM logistics_holds) = 0, 'workspace removal cascades to its data');
END $$;

-- Partial unique indexes keep their predicates.
INSERT INTO accounts_characters (character_id, workspace_id, character_name, is_primary, linked_at)
    VALUES (11, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'Alt', 0, 1);
INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, updated_at, resolved_at)
    VALUES ('c', 'r', 'degraded', 0, 1, 1, 5);
INSERT INTO inventory_snapshots (workspace_id, character_id, committed_at, is_current)
    VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 10, 1, 0);
DO $$
BEGIN
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO accounts_characters VALUES (12, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'X', 1, 1, NULL)$q$),
      'one primary character per workspace');
  PERFORM pg_temp.expect(NOT pg_temp.rejects(
      $q$INSERT INTO accounts_characters VALUES (13, 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'Y', 0, 1, NULL)$q$),
      'several non-primary characters are allowed');
  INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, updated_at)
      VALUES ('c', 'r', 'failing', 1, 6, 6);
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, updated_at)
         VALUES ('c', 'r', 'failing', 1, 7, 7)$q$), 'one open incident per component and reason');
  INSERT INTO inventory_snapshots (workspace_id, character_id, committed_at, is_current)
      VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 10, 2, 1);
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO inventory_snapshots (workspace_id, character_id, committed_at, is_current)
         VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 10, 3, 1)$q$), 'one current snapshot per character');
END $$;

-- CHECK constraints that carry business rules.
DO $$
BEGIN
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO accounts_workspaces VALUES ('A1A1A1A1A1A1A1A1A1A1A1A1A1A1A1A1', 'personal', 1)$q$),
      'workspace ids are lower-case hex');
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO inventory_floors VALUES ('a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 1, 0, 1)$q$),
      'a floor needs a positive quantity');
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO monitoring_buckets VALUES (900001, 1, 0, 1, 1, 0)$q$),
      'buckets align to fifteen minutes');
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
         VALUES ('e', 't', 'q', '{}', 'k', 'bogus', 1, 1)$q$), 'outbox status is closed');
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO contracts_obligations (obligation_id, workspace_id, origin, kind, status, title,
              isk_in, isk_out, collateral, items_state, version, author, created_at, updated_at)
         VALUES ('2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'esi',
                 'courier', 'outstanding', 't', 0, 0, 0, 'none', 1, 'a', 1, 1)$q$),
      'an ESI obligation needs character and contract ids');
END $$;

INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label,
        version, created_at, updated_at)
    VALUES ('7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'T', 'A', 'B', 1, 1, 1);
INSERT INTO logistics_holds VALUES ('8d8d8d8d8d8d8d8d8d8d8d8d8d8d8d8d', '7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c',
        'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'H', 100, 0);
DO $$
BEGIN
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO logistics_lines (line_id, trip_id, workspace_id, leg, hold_id, type_id, quantity,
             unit_volume_micro_m3, requirement_ref, collected, created_at, updated_at)
         VALUES ('9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e9e', '7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c7c',
                 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 'return', '8d8d8d8d8d8d8d8d8d8d8d8d8d8d8d8d', 34, 5,
                 1, 'r', 6, 1, 1)$q$), 'cannot collect more than the quantity');
END $$;

-- Identity columns hand out ids and accept explicit ones (the importer sets them).
DO $$
DECLARE first_id bigint;
BEGIN
  INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
      VALUES ('e1', 't', 'q', '{}', 'k1', 'pending', 1, 1) RETURNING id INTO first_id;
  -- Rejected inserts above may have consumed values: sequences are not transactional.
  PERFORM pg_temp.expect(first_id >= 1, 'identity generates a positive id');
  INSERT INTO outbox (id, event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
      VALUES (500, 'e2', 't', 'q', '{}', 'k2', 'pending', 1, 1);
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
         VALUES ('e1', 't', 'q', '{}', 'k9', 'pending', 1, 1)$q$), 'event ids are unique');
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
         VALUES ('e3', 't', 'q', '{}', 'k1', 'pending', 1, 1)$q$), 'one outbox row per queue and key');
END $$;

-- Encrypted grants are arbitrary bytes, including NUL and an empty value.
INSERT INTO grants_grants (grant_id, workspace_id, character_id, owner_hash, scopes, generation, status,
        refresh_ciphertext, key_id, created_at, updated_at)
    VALUES ('d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4', 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1', 10, 'h', 's', 1, 'active',
            '\x00ff10800a0d2700'::bytea, 'k', 1, 1);
INSERT INTO grants_features VALUES ('d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4', 'contracts', 1);
DO $$
BEGIN
  PERFORM pg_temp.expect((SELECT refresh_ciphertext FROM grants_grants) = '\x00ff10800a0d2700'::bytea,
      'ciphertext round trips byte for byte');
  UPDATE grants_grants SET refresh_ciphertext = ''::bytea;
  PERFORM pg_temp.expect((SELECT length(refresh_ciphertext) FROM grants_grants) = 0, 'empty ciphertext allowed');
  PERFORM pg_temp.expect(pg_temp.rejects($q$UPDATE grants_grants SET refresh_ciphertext = NULL$q$),
      'ciphertext is required');
  DELETE FROM grants_grants;
  PERFORM pg_temp.expect((SELECT count(*) FROM grants_features) = 0, 'features follow their grant');
END $$;

-- Retention must never make a completed job eligible for redelivery.
INSERT INTO job_executions
    (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at)
VALUES ('a', 1, 'test', 'completed', 'c', 'succeeded', 0),
       ('b', 1, 'test', 'failed', 'c', 'failed', 0);
DO $$
BEGIN
  PERFORM pg_temp.expect(pg_temp.rejects(
      $q$INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at)
         VALUES ('c', 1, 'test', 'completed', 'c', 'succeeded', 0)$q$), 'one success per idempotency key');
END $$;
DELETE FROM job_executions;
DO $$
BEGIN
  IF (SELECT count(*) FROM job_completion_guards) <> 1
      OR NOT EXISTS (SELECT FROM job_completion_guards WHERE idempotency_key = 'completed') THEN
    RAISE EXCEPTION 'Retention lost the success guard or guarded a failed job';
  END IF;
END $$;
ROLLBACK;
SQL
} | "${@:-psql}" -X -v ON_ERROR_STOP=1
