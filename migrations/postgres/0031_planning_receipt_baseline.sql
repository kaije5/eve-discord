-- Receipts already on the line when a suggestion is committed belong to earlier suggestions.
-- A suggestion is fulfilled by what arrives after that baseline.
ALTER TABLE planning_suggestions
    ADD COLUMN received_baseline BIGINT NOT NULL DEFAULT 0 CHECK (received_baseline >= 0);
