-- Events keep their original eligibility decision. This row tracks actual delivery.
CREATE TABLE market_alerts_notifications (
    event_id INTEGER PRIMARY KEY REFERENCES market_alerts_events(event_id) ON DELETE CASCADE,
    state TEXT NOT NULL CHECK (state IN ('pending','sending','sent','failed','suppressed_no_consent','suppressed_blocked','cancelled','blocking')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 4),
    pause_enabled INTEGER NOT NULL DEFAULT 1 CHECK (pause_enabled IN (0,1)),
    last_error TEXT,
    updated_at INTEGER NOT NULL,
    next_attempt_at INTEGER
);
CREATE INDEX ix_market_alerts_notifications_state ON market_alerts_notifications(state, updated_at);
