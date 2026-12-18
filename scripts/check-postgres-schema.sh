#!/usr/bin/env bash
# Run only against an empty disposable database. All changes roll back.
set -euo pipefail
cd "$(dirname "$0")/.."
{
  echo 'BEGIN;'
  cat migrations/postgres/0001_baseline.sql || exit 1
  cat <<'SQL'
INSERT INTO job_executions
    (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at)
VALUES ('a', 1, 'test', 'completed', 'c', 'succeeded', 0),
       ('b', 1, 'test', 'failed', 'c', 'failed', 0);
DELETE FROM job_executions;
DO $$
BEGIN
  IF (SELECT count(*) FROM job_completion_guards) <> 1
      OR NOT EXISTS (SELECT FROM job_completion_guards WHERE idempotency_key = 'completed') THEN
    RAISE EXCEPTION 'Retention lost the success guard or guarded a failed job';
  END IF;
  IF (SELECT count(*) FROM information_schema.tables
      WHERE table_schema = current_schema() AND table_type = 'BASE TABLE') <> 50
      OR (SELECT next FROM grants_purge_seq WHERE id = 1) IS DISTINCT FROM 0 THEN
    RAISE EXCEPTION 'Incomplete P05 schema';
  END IF;
END $$;
ROLLBACK;
SQL
} | "${@:-psql}" -X -v ON_ERROR_STOP=1
