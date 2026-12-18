-- Phase 9 job 9.4: work-verification history. Aggregates only: statuses, fixed reason codes and
-- counts. No user, workspace, character, alert or message detail is ever stored here, so account
-- deletion has nothing to erase. Timestamps are UTC milliseconds.

-- The newest recorded sample (one row). `last_slot` makes recording idempotent: a slot at or
-- before it was already applied (replay, duplicate job, restart) and has no effect.
CREATE TABLE monitoring_state (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    last_slot  INTEGER NOT NULL,
    sampled_at INTEGER NOT NULL,
    status     TEXT    NOT NULL,
    assessment TEXT    NOT NULL
);

-- 15-minute UTC buckets (bucket_start is a multiple of 900000). `samples` counts distinct slots
-- applied; `max_gap_ms` is the longest time between consecutive samples ending in the bucket,
-- so downtime shows as a long gap on the first bucket after it and as missing buckets before.
CREATE TABLE monitoring_buckets (
    bucket_start     INTEGER PRIMARY KEY CHECK (bucket_start % 900000 = 0),
    samples          INTEGER NOT NULL,
    unknown_samples  INTEGER NOT NULL,
    first_sampled_at INTEGER NOT NULL,
    last_sampled_at  INTEGER NOT NULL,
    max_gap_ms       INTEGER NOT NULL
);

-- Per series (overall, collection, evaluation, delivery, platform): the last gauge values and
-- the worst status seen in the bucket. `outcomes` is the trailing-window outcome count as last
-- observed (a gauge, never summed across buckets).
CREATE TABLE monitoring_bucket_series (
    bucket_start        INTEGER NOT NULL REFERENCES monitoring_buckets (bucket_start) ON DELETE CASCADE,
    series              TEXT    NOT NULL,
    last_status         TEXT    NOT NULL,
    worst_status        TEXT    NOT NULL,
    expected            INTEGER,
    current             INTEGER,
    outstanding         INTEGER,
    oldest_due_age_secs INTEGER,
    outcomes            TEXT    NOT NULL,
    PRIMARY KEY (bucket_start, series)
);

-- One open incident per component and reason; severity and affected count update in place.
CREATE TABLE monitoring_incidents (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    component   TEXT    NOT NULL,
    reason      TEXT    NOT NULL,
    severity    TEXT    NOT NULL CHECK (severity IN ('degraded', 'failing')),
    affected    INTEGER NOT NULL CHECK (affected >= 0),
    opened_at   INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    resolved_at INTEGER
);
CREATE UNIQUE INDEX ux_monitoring_incidents_open
    ON monitoring_incidents (component, reason) WHERE resolved_at IS NULL;
CREATE INDEX ix_monitoring_incidents_resolved ON monitoring_incidents (resolved_at)
    WHERE resolved_at IS NOT NULL;
