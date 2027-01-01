-- ESI answers 304 when a market's book is unchanged. The answer confirms the stored observation
-- as of the moment it arrives; the observation time itself (Last-Modified, the time of the data)
-- must not move, because alerts and the profit finder's "what changed" rest on it. confirmed_at is
-- the later time a price's age is counted from. NULL: no 304 has confirmed this observation; a new
-- observation resets it. The column is nullable, so existing rows need no rewrite.
ALTER TABLE market_data_snapshots ADD COLUMN confirmed_at BIGINT;
