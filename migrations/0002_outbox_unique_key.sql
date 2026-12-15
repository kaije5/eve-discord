-- One outbox row per queue and idempotency key, enforced by the database rather than by a
-- read-then-write in `enqueue` alone.
CREATE UNIQUE INDEX ux_outbox_queue_key ON outbox (queue, idempotency_key);
