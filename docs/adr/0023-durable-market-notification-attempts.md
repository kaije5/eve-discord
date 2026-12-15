# ADR 0023 — Durable market notification attempts

## Status
Accepted and implemented in Phase 6.

## Context
An alert can fire with or without permission to send. Evaluation must preserve the original decision and observation. Discord cannot commit a send in the SQLite transaction. A lost response, an interrupted worker and a failed account update have different recovery requirements.

## Decision
Keep the event immutable. Attach a delivery row to each eligible event and enqueue its first attempt in the evaluation transaction. Publish subsequent attempts through the same outbox with a future availability time. Each job carries the event id and attempt number. The Discord nonce stays stable across attempts. A conditional claim permits one sender. A durable recipient rejection transitions through `blocking` so account repair can be repeated without contacting Discord. An abandoned claim with no recorded result is unconfirmed and is never automatically resent.

## Alternatives
- Retrying every interrupted send can repeat a permanent rejection or duplicate a DM after Discord's nonce window.
- Recording success before sending loses messages silently.
- Keeping retry deadlines only in Redis loses delivery history and deadlines after a cache rebuild.

## Trade-offs
A crash immediately after the claim can lose a DM. An explicit timeout can also hide a successful send. Bounded retries reuse the nonce to reduce this risk. The application cannot guarantee exactly-once delivery.

## Consequences
The alert list reads current delivery state separately from the event decision. Delivery uses the existing supervisor for infrastructure errors and limits Discord attempts independently of stream redeliveries. The accounts port accepts timestamped failures so a delayed replay cannot overwrite a later successful test.

## Reconsider when
Discord offers durable idempotency or a reliable message lookup by client event id, or operations show that unconfirmed sends need a manual reconciliation flow.
