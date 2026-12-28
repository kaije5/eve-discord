-- L01 review fix: recipe freshness is the last time a daily check confirmed the stored table
-- version, not the last time the table was downloaded. A release that does not change for a week
-- must not make its recipes look stale.
ALTER TABLE industry_sde_state ADD COLUMN checked_at BIGINT;
UPDATE industry_sde_state SET checked_at = loaded_at;
ALTER TABLE industry_sde_state ALTER COLUMN checked_at SET NOT NULL;
