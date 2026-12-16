-- Phase 9 job 9.2: durable proof that the evaluator handled an alert's current inputs. Written in
-- the same transaction as a successful evaluation (or, when the snapshot has no usable price, by
-- a plain update that never touches `version`). Monitoring compares it with the newest snapshot
-- and baseline revision of the alert's market. Aggregates only; no user detail leaves the module.

-- Snapshot `observed_at` the evaluator last handled for this alert.
ALTER TABLE market_alerts_alerts ADD COLUMN covered_observed_at INTEGER;
-- Revision (`computed_at`) of the baseline used by an average alert; NULL for price alerts and
-- for rows evaluated before this migration (no proof is invented).
ALTER TABLE market_alerts_alerts ADD COLUMN covered_baseline_revision INTEGER;
-- 1 when the handled inputs were usable, 0 when the snapshot had no price in the alert's scope.
ALTER TABLE market_alerts_alerts ADD COLUMN covered_inputs_valid INTEGER
    CHECK (covered_inputs_valid IN (0, 1));

-- Existing rows keep the snapshot time they really evaluated. Their baseline revision stays NULL.
UPDATE market_alerts_alerts
SET covered_observed_at = last_observed_at, covered_inputs_valid = 1
WHERE last_observed_at IS NOT NULL;
