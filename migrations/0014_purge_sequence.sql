-- A counter for `grants_pending_purges.seq` that never goes back. Taking MAX(seq) + 1 from the
-- table reused numbers once it emptied, so an old purge attempt could clear a newer row that
-- happened to carry the same number (P02 review).
CREATE TABLE grants_purge_seq (
    id   INTEGER PRIMARY KEY CHECK (id = 1),
    next INTEGER NOT NULL
);
INSERT INTO grants_purge_seq (id, next)
    VALUES (1, (SELECT COALESCE(MAX(seq), 0) FROM grants_pending_purges));
