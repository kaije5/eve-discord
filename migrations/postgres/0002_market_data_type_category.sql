-- Market data: the SDE category of each item type (ship 6, module 7, charge 8, blueprint 9, ...).
-- Inventory uses it to tell an assembled ship from a loose module or blueprint that can be used
-- as it is (ADR 0030, amendment "Assembled modules and blueprints"). NULL means the SDE gave no
-- category, which stays "unknown", never a guess.
-- Clearing the stored release makes the next static-data sync import again, so existing rows get
-- their categories without waiting for a new SDE release.

ALTER TABLE market_data_types ADD COLUMN category_id BIGINT
    CHECK (category_id IS NULL OR category_id >= 0);

DELETE FROM market_data_sde_release;
