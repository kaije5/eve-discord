-- L04 profit finder (ADR 0047, amendment T11): the character whose skills price a watchlist row the
-- pilot does not own. Null means none was chosen and the finder uses its default (the build
-- character, then the lowest blueprint owner with fresh skills). No foreign key: characters live in
-- another module, and a character that is gone simply has no skills, so the row stays unknown.
-- This is the last migration in planning's range (0030 to 0039).
ALTER TABLE planning_profit_settings
    ADD COLUMN fee_character_id BIGINT CHECK (fee_character_id IS NULL OR fee_character_id > 0);
