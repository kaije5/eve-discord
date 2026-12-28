-- L01 (ADR 0038): a plan-facing blueprint adopted from an ESI observation remembers which one,
-- so adopting twice finds the same row. Hand-typed blueprints leave both columns NULL.

ALTER TABLE industry_blueprints
    ADD COLUMN source_character_id BIGINT CHECK (source_character_id IS NULL OR source_character_id >= 0),
    ADD COLUMN source_item_id      BIGINT CHECK (source_item_id IS NULL OR source_item_id >= 0),
    ADD CONSTRAINT industry_blueprints_source_both
        CHECK ((source_character_id IS NULL) = (source_item_id IS NULL));

CREATE UNIQUE INDEX industry_blueprints_one_per_observed_item
    ON industry_blueprints (workspace_id, source_character_id, source_item_id)
    WHERE source_item_id IS NOT NULL;
