-- Phase 9 job 9.3: delivery monitoring reads the trailing 24 hours of events by creation time.
CREATE INDEX ix_market_alerts_events_created ON market_alerts_events (created_at);
