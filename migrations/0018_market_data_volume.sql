-- Market data: item volumes from the SDE (P03). `volume_micro_m3` is the unpackaged volume in
-- micro cubic metres; NULL means the SDE gave none, which stays "unknown", never zero.
-- Clearing the stored release makes the next static-data sync import again, so existing rows get
-- their volumes without waiting for a new SDE release.

ALTER TABLE market_data_types ADD COLUMN volume_micro_m3 INTEGER
    CHECK (volume_micro_m3 IS NULL OR volume_micro_m3 >= 0);

DELETE FROM market_data_sde_release;
