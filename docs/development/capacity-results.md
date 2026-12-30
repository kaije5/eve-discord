# Capacity and recovery results (G06.4)

Measured for the [Go migration](../superpowers/plans/2026-12-28-go-migration.md) step G06.4 with `scripts/capacity.sh` ([how it works and the budgets](testing.md#go-backend-on-postgresql-g064)). Synthetic data only: no production data, secrets, host names or external service were involved. The decision to release is the owner's; this document gives the evidence and the open findings.

## What was measured

| Item | Value |
|---|---|
| Population | 1,000 users, 10,000 alerts (10 per user), 1,000 markets of one region, 10 alerts per market |
| Backend | Go, shipped configuration defaults (database pool 10, worker concurrency 16, outbox batch 100, backpressure limit 5,000, shutdown timeout 2 s in the harness), release-style `go test` build without `-race`, code of branch `feat/g06-capacity` |
| Servers | PostgreSQL 17 in a container limited to 2 CPUs and 2 GiB; Redis 7 limited to 1 CPU and 512 MiB; the application, the controlled ESI and the controlled Discord run in one test process |
| Host | Intel Core i7-8665U, 8 threads, 15 GiB, Linux 6.12, ext4 on NVMe; load average 0.6 to 1.0 at the start of each run (other work on the machine was not stopped) |
| Date | 2026-12-30 |
| Repetitions | Two complete target-size runs (A and B), run one after the other on the same code except that run B also counts Discord requests |

What the numbers include: the memory and CPU figures are those of the **whole test process**, which also holds the two controlled servers and the harness. They overstate the service. Discord and ESI answer instantly, so a delivery rate is the rate of the application's own pipeline, not of Discord.

## Results against the budgets

| Budget (fixed before the target runs) | Run A | Run B | Verdict |
|---|---|---|---|
| One collection per region and type and refresh, whatever the users or alerts | 1,000 subscriptions for 10,000 alerts; the burst caused exactly 1 order collection per market and 0 history collections; a refresh caused 1 | same | **Met** |
| Every notification delivered exactly once | 10,000 of 10,000 delivered, 10,000 distinct nonces, 0 duplicates | same | **Met** |
| Burst drained at 14.5 per second or better and within 925 s | 31.4 per second, 318 s | 32.8 per second, 305 s | **Met** |
| Peak resident memory at most 574 MiB | 33 MiB sampled during the burst, 42 MiB peak of the run | same | **Met** |
| Pool: 99th percentile wait at most 0.5 s, no acquire timeout, no deadlock | p99 at most 0.025 s in the seed and 0.005 s in the burst; 0 timeouts; 0 deadlocks; pool in use reached 10 of 10 | same | **Met**, but see pool pressure below |
| `/readyz` at most 500 ms and list at most 1 s (95th percentile, no failure) during the burst | 2.1 ms and 1.9 ms | 1.5 ms and 1.6 ms | **Met** |
| Notifications stream at most backpressure limit plus one batch | peak 5,000 of 5,000; 9,052 outbox rows held back | peak 5,000; 9,302 held back | **Met** (overload check) |
| Stop within the shutdown timeout plus 2 s; restart ready within 30 s | stop 0.00 to 2.01 s; restart ready in 8.7 to 9.0 s | same | **Met** |
| No lost work after a stop, a Redis wipe, an outage, a rate limit or a cancellation | sent plus failed equals expected in every scenario; 0 rows left `sending`; 0 dead letters | same | **Met** (but see the findings: some notifications end `failed` by design) |

Other measurements:

| Measure | Run A | Run B |
|---|---|---|
| Alerts created through the service (8 callers) | 10,000 in 33.5 s (299 per second); latency p50 14.6 ms, p95 86.5 ms | 24.2 s (413 per second); p50 15.4 ms, p95 35.5 ms |
| First collection of 1,000 markets | 872.8 s of simulated time (history is limited to 100 requests a minute, so ten minutes at least); 0 dead-lettered job attempts | 971.9 s; 0 dead-lettered, 256 retries by the limit |
| CPU of the test process during the burst | 171.6 s over 318 s, 0.54 cores | similar (0.5 cores) |
| PostgreSQL container, peak | 83 % of one CPU, 74 MiB | 106 % of one CPU, 74 MiB |
| Redis container, peak | 8 % of one CPU, 10 MiB | 8 %, 6 MiB |
| Database after all scenarios | about 70 MiB | about 70 MiB |
| Pool use in the burst | mean 2.0 and 1.6, maximum 10 of 10; 221,125 and 216,488 acquires, total wait 17.9 s and 20.3 s (0.08 to 0.09 ms each) | |
| Transactions in the burst | 227,857 committed, 0 rolled back, 0 retried | |
| Discord requests in the burst (run B) | | 10,000 direct-message channel creations and 10,000 messages |
| Refresh with unchanged prices | 1 collection per market, no message, pool at most 5 of 10 | same |
| Graceful stop in a burst (1,000 notifications, a third delivered) | stop 0.00 s; restart ready 9.0 s; **122.5 s** until the rest was delivered; 0 duplicates | 121.1 s |
| Stop with Redis wiped | restart 8.9 s; 31.2 s until the rest was delivered; 0 duplicates | 26.2 s |
| 90 s Discord outage (503) during a burst of 1,000 | **476 ended `failed`** (last error "temporary"); 12.4 s to settle after recovery; 0 duplicates | **371 failed**; 13.4 s |
| Discord limit of 25 messages a second during a burst of 1,000 | 65.4 s (15.3 per second); **34 ended `failed`** (rate limited); 0 duplicates | 71.4 s; **27 failed** |
| Cancellation with 4 sends whose answer never came | stop 2.01 s (the shutdown timeout); the 4 were sent again with the same nonce; none lost | same |

## Defects the measurement found and that are fixed

Each was written as a failing test first and is covered in `backend/internal/platform/jobs`.

1. **A backlog drained in slow waves.** The supervisor read a full batch from a queue even when its job type was at its limit; what did not fit in the waiting room (64) was let go and stayed pending in Redis until the reclaim interval (120 s) had passed. A burst of notifications (concurrency 2) therefore moved in waves. At 50 users and 500 notifications the burst delivered 295 in six minutes; with the fix it delivered all 500 in 25.7 s. The queue is now not read while its waiting room is full. Test: `TestABacklogBeyondTheWaitingRoomDrainsWithoutWaitingForTheReclaimInterval`.
2. **Recovery of abandoned messages took one page per interval.** After a stop, the abandoned entries were reclaimed 16 at a time, one page every 60 s. A sweep that has not reached the end of the pending list now goes on at the next pass. Test: `TestAbandonedMessagesAreReclaimedPageAfterPageWithoutWaitingForTheNextInterval`.
3. **Waiting for a rate limit used up the attempts.** ESI's history group allows 100 requests a minute. With 1,000 markets starting together the later jobs wait through up to ten windows, each wait took one of five attempts, and the last markets' history jobs were dead-lettered (one was seen within minutes; in real time most of the later ones would be). A rate limit now has its own budget of 50 attempts (`RateLimitMaxAttempts`); an ordinary failure still stops at its limit. Test: `TestWaitingForARateLimitDoesNotUseUpTheOrdinaryAttemptBudget`.

Nothing was tuned: no budget, concurrency, pool size or limit was changed to pass.

## Findings that remain open (recommendation to the owner)

1. **A Discord outage of about a minute loses sends.** A notification is sent at most four times (`MaxSends`, [ADR 0023](../adr/0023-durable-market-notification-attempts.md)), with a back-off of 5, 10 and 20 s. In a 90 s outage 37 to 48 % of the burst ended `failed` (last error "temporary") and is not retried. No work is lost silently (every notification has a final state and the message of a `failed` row says why), but the retry window is shorter than a typical outage. Recommendation: lengthen the schedule for transient outages (for example up to ten minutes) or add a way to send the `failed` ones again; this needs a decision on the attempts column (it is limited to 4 by a check constraint, so a change needs a new migration). Same in the Rust reference.
2. **A short Discord rate limit fails a few sends.** At a limit of 25 a second against a burst of about 31 a second, 2.7 to 3.4 % of the notifications ended `failed` (rate limited), although Discord turned away only 23 to 24 requests: the client's own rate-limit handling answers several queued sends at once, and each uses one of its four sends. Recommendation: a rate-limited answer should not use a send, as in finding 3 above for ESI.
3. **After a graceful stop the unstarted work waits two minutes.** Deliveries read but not started at the stop (up to 64 per queue) are reclaimed only after `RECLAIM_IDLE_SECS` (120 s). A restart in a burst finished 122 s after the restart for the last of them. Recommendation: release them at shutdown so they are reclaimable at once, or lower the setting (it must stay above the execution timeout of 60 s).
4. **One direct-message channel is created per message** (10,000 channel creations for 10,000 messages). With Discord's limit of 50 requests a second that caps real delivery near 25 messages a second, below the 31 measured here. Recommendation: remember the channel of a user.
5. **Pool pressure.** The pool of 10 was fully in use at its peak in the seed and the burst (16 workers and 8 callers share it); no acquire timed out and waits stayed in the milliseconds, so no change is proposed, but a larger deployment should watch `db_acquire_duration_seconds`.
6. **A cancelled send is sent again with the same nonce.** The 4 sends whose answer never came were repeated; Discord collapses them only when it enforces the nonce, which was not checked against the real service (the controlled Discord counts repeats, it does not collapse them). Needs the live check of G06.

## Not measured, and limits

- Real ESI and Discord latency, rate limits and error behaviour; a real Discord gateway (the Go build has none; "gateway loss" was exercised as a REST outage); a multi-day soak; production-class hardware; command latency through Discord (an alert list read stands in for it).
- Memory and CPU are of the whole test process; the controlled servers share it.
- The Rust reference was not run on this machine for the same scenarios. Comparisons use the figures recorded in [testing](testing.md#capacity-and-recovery-measurements) (SQLite: 10.8 per second at the same population; PostgreSQL smoke size: 14.5 per second). The Go figure of about 32 per second is measured at ten times the population of the Rust PostgreSQL smoke run, on a machine with other load, so it is a lower bound of the same order, not a ratio.
- One host, two runs. The two target runs agree within about 5 % on the burst; the outage figures differ more (371 and 476 failed), because they depend on where in a back-off a request falls.

## Build and CI times (G00 and G05 baselines)

Measured with `scripts/bench-build.sh go 5` (five repetitions, ext4 target directory, commit `69d4416`, containers limited to 2 CPUs and 2 GiB). The host was **not** quiet: three other development threads of the same machine were running builds and tests (load average 5 to 14 against 8 threads), so figures from this run are upper bounds.

| Step | G05 baseline | G06.4 median (slowest of 5) | Note |
|---|---|---|---|
| Cold build `./...` / cold vet | 20.5 s / n/a | 22.17 s (22.70) / 26.06 s (27.05) | within noise of 21.14 s |
| Fresh worktree build / vet | 3.71 s / 2.31 s | 3.91 s (4.48) / 2.54 s (2.70) | budget 15 s, met |
| Leaf edit, then build / check | 1.43 s | 1.57 s (1.62) / 1.48 s (1.58) | budget 10 s, met |
| Kernel API edit, then build / check | 1.65 s | 1.59 s (1.66) / 1.67 s (1.75) | met |
| Focused test, total | 0.38 s | 0.42 s (0.44) | budget 5 s, met |
| Focused database test, compile / run | 0.92 s / 1.07 s | 0.95 s / 2.29 s (3.37) | run time includes load noise |
| gofmt / vet / importcheck | 0.14 s / 2.09 s / 0.61 s | 0.14 s / 2.00 s / 0.54 s | |
| Full race run, compile only | 23.79 s | 24.35 s (25.15) | |
| **Full race run, all tests** | **155.82 s** | **392 s (409), four repetitions** | load, not code, see below |

The full race run is 2.5 times the baseline. A control run of the G05 head (`aeaba28`) under the same load, one after the other with this branch, took 468 s against 471 s for this branch, and the package that dominates it (`internal/app`, 444 s against 440 s) is the same. So the capacity change adds no measurable test time (the capacity test skips without `CAPACITY=1`), and the growth comes from the machine: every package that opens a database shares one PostgreSQL container of two CPUs, and the machine's load made them wait for each other. With the machine quiet the `internal/app` package alone ran in 142 s. One full run during the heaviest load (14) exceeded the default ten-minute package timeout of `go test` in `internal/app`; the same package passed on every other run and alone. The 5-minute watch condition from G04.4 is therefore **not demonstrated either way** on a quiet machine in this run: it needs a rerun on a quiet host (the CI figure below is the only quiet-machine reading).

CI times on the G05 head `aeaba28` (GitHub-hosted runners): the Go workflow took 4 min 06 s and the Rust workflow 7 min 22 s (the previous G05 head: Go 3 min 44 s). The Go workflow stays below the 5-minute condition; the Rust workflow is the longer one.


## Raw tables of run B

#### Run

| Measure | Value |
|---|---|
| Population | 1000 users, 10000 alerts (10 per user), 1000 markets, 10 alerts per market |
| Recovery scenarios move | 100 markets (1000 alerts per burst) |
| Go / OS / CPUs | go1.24.4 / linux / 8 |
| Database pool size / worker concurrency / outbox batch / backpressure limit | 10 / 16 / 100 / 5000 |
| Scheduler interval / outbox poll / shutdown timeout | 5s / 500ms / 2s |
| Config overrides | none (shipped defaults) |

#### 1. Seed and first collection

| Measure | Value |
|---|---|
| Start-up to readiness on an empty database | 0.31 s |
| Resident memory before seeding (harness, fakes and application idle) | 24 MiB |
| Create alerts through the service (8 callers) | 24.22 s for 10000 alerts = 413 per second |
| Create latency p50 / p95 / max | 15.4 ms / 35.5 ms / 1886.3 ms |
| Wall time | 121.55 s |
| ESI requests (orders / history) | 1253 / 1000 |
| Process CPU (harness, ESI and Discord fakes included) | 92.55 s = 0.76 cores |
| Resident memory peak sampled / Go heap in use peak | 32 MiB / 6 MiB |
| Goroutines peak | 63 |
| Pool in use: mean / max of limit | 4.2 / 10 of 10 |
| Pool acquires, total wait, p95 / p99 bucket | 156437, 36.7 s, <= 0.005 s / <= 0.005 s |
| Workers active peak | 10 |
| Outbox pending peak / deepest Redis stream / Notifications stream peak | 4646 / 5000 / 0 |
| Outbox rows held back by backpressure | 4517 |
| Transactions committed / rolled back / deadlocks / retried (app) | 157552 / 0 / 0 / 0 |
| Redis memory peak | 3.5 MiB |
| Database size at the end | 42 MiB |
| GET /readyz during the phase: p50 / p95 / max (failures) | 1.0 ms / 3.0 ms / 42.0 ms (0) |
| List a user's alerts during the phase: p50 / p95 / max (failures) | 1.0 ms / 2.5 ms / 12.0 ms (0) |
| Simulated time the warm-up took (history is limited to 100 requests per minute) | 971.90 s |
| Order collections per market: min / max; history: min / max | 1 / 2; 1 / 1 |
| Subscriptions (distinct region and type) / total demand holds | 1000 / 10000 |
| Job attempts dead-lettered / retried by a rate limit during the warm-up | 0 / 256 |

#### 2. Burst: every alert crosses at once

| Measure | Value |
|---|---|
| Alerts crossing / notifications expected | 10000 / 10000 |
| Time until every notification is final | 304.65 s |
| Wall time | 304.67 s |
| Messages delivered (distinct Discord requests) | 10000 |
| Delivery rate | 32.8 per second |
| ESI requests (orders / history) | 1000 / 0 |
| Process CPU (harness, ESI and Discord fakes included) | 162.21 s = 0.53 cores |
| Resident memory peak sampled / Go heap in use peak | 33 MiB / 7 MiB |
| Goroutines peak | 79 |
| Pool in use: mean / max of limit | 1.6 / 10 of 10 |
| Pool acquires, total wait, p95 / p99 bucket | 216488, 20.3 s, <= 0.005 s / <= 0.005 s |
| Workers active peak | 14 |
| Outbox pending peak / deepest Redis stream / Notifications stream peak | 3041 / 5000 / 5000 |
| Outbox rows held back by backpressure | 9302 |
| Transactions committed / rolled back / deadlocks / retried (app) | 222973 / 0 / 0 / 0 |
| Redis memory peak | 3.6 MiB |
| Database size at the end | 67 MiB |
| GET /readyz during the phase: p50 / p95 / max (failures) | 1.0 ms / 1.5 ms / 6.6 ms (0) |
| List a user's alerts during the phase: p50 / p95 / max (failures) | 0.9 ms / 1.6 ms / 3.7 ms (0) |
| Order collections per market during the burst: min / max (at most one per refresh interval after the first) | 1 / 1 |
| History collections per market during the burst: min / max (0 expected) | 0 / 0 |
| Distinct nonces at Discord / duplicate nonces | 10000 / 0 |
| Discord requests so far: direct-message channel creations / messages | 10000 / 10000 |
| Log records: errors / warnings / pool acquire timeouts | 0 / 0 / 0 |
| Outbox rows by status | published=27300 |
| Job attempts by type and status | EvaluateMarketAlerts/succeeded=10000, FetchMarketHistory/retry=256, FetchMarketHistory/succeeded=1000, FetchMarketOrders/succeeded=3300, MarketBaselineUpdated/succeeded=1000, MarketSnapshotUpdated/succeeded=2000, SendNotification/succeeded=10000 |
| Notifications by state | sent=10000 |
| Alert events by delivery | pending=10000 |
| Completion guards / dead letters | 0 / 0 |

#### 3. Refresh with unchanged prices

| Measure | Value |
|---|---|
| Wall time | 53.87 s |
| ESI requests (orders / history) | 1000 / 0 |
| Process CPU (harness, ESI and Discord fakes included) | 10.09 s = 0.19 cores |
| Resident memory peak sampled / Go heap in use peak | 33 MiB / 7 MiB |
| Goroutines peak | 46 |
| Pool in use: mean / max of limit | 0.2 / 5 of 10 |
| Pool acquires, total wait, p95 / p99 bucket | 9455, 0.1 s, <= 0.005 s / <= 0.005 s |
| Workers active peak | 4 |
| Outbox pending peak / deepest Redis stream / Notifications stream peak | 100 / 80 / 0 |
| Outbox rows held back by backpressure | 0 |
| Transactions committed / rolled back / deadlocks / retried (app) | 10127 / 0 / 0 / 0 |
| Redis memory peak | 1.7 MiB |
| Database size at the end | 68 MiB |
| GET /readyz during the phase: p50 / p95 / max (failures) | 1.1 ms / 2.2 ms / 2.5 ms (0) |
| List a user's alerts during the phase: p50 / p95 / max (failures) | 0.8 ms / 1.2 ms / 1.7 ms (0) |
| Order collections per market during the refresh: min / max | 1 / 1 |

#### 4. Graceful stop in the middle of a burst, then restart

| Measure | Value |
|---|---|
| Burst size | 1000 |
| Delivered when the stop began | 334 |
| Time to stop (shutdown timeout 2s) | 0.00 s |
| Rows left 'sending' / outbox rows not yet published at the stop | 0 / 0 |
| Goroutines before the burst / after the stop | 20 / 17 |
| Restart to readiness | 9.20 s |
| Time from restart until every notification is final | 121.10 s |
| Distinct nonces at Discord (all bursts so far, expected) / duplicates | 11000 (11000) / 0 |
| Notifications by state | sent=11000 |

#### 5. Stop in the middle of a burst, Redis wiped, restart

| Measure | Value |
|---|---|
| Burst size | 1000 |
| Delivered when the stop began | 334 |
| Time to stop (shutdown timeout 2s) | 0.03 s |
| Rows left 'sending' / outbox rows not yet published at the stop | 0 / 0 |
| Redis keys wiped | 8 |
| Goroutines before the burst / after the stop | 23 / 17 |
| Restart to readiness | 8.69 s |
| Time from restart until every notification is final | 26.23 s |
| Distinct nonces at Discord (all bursts so far, expected) / duplicates | 12000 (12000) / 0 |
| Notifications by state | sent=12000 |

#### 6. Discord unavailable (HTTP 503) during a burst

| Measure | Value |
|---|---|
| Burst size / delivered before the outage | 1000 / 200 |
| Outage length (wall) / requests Discord turned away | 90.00 s / 2652 (29 per second) |
| Notification states at the end of the outage | failed=371 pending=429 sent=12200 |
| Time to settle after recovery | 13.36 s |
| Sent (cumulative) / failed in this burst | 12629 / 371 |
| Distinct nonces at Discord / repeated nonces | 12629 / 0 |
| Failed notifications by last error | temporary=371 |

#### 7. Discord rate limit (HTTP 429, Retry-After 1 s) during a burst

| Measure | Value |
|---|---|
| Burst size / Discord's limit | 1000 / 25 messages per second |
| Time until every notification is final / requests turned away with 429 | 71.43 s / 23 |
| Effective rate while limited | 14.0 per second |
| Sent (cumulative) / failed in this burst | 13602 / 27 |
| Distinct nonces at Discord / repeated nonces | 13602 / 0 |
| Failed notifications by last error | rate_limited=27, temporary=371 |

#### 8. Cancellation while sends wait for an answer

| Measure | Value |
|---|---|
| Burst size / sends recorded by Discord whose answer never came | 200 / 4 |
| Time to stop (shutdown timeout 2s) | 2.01 s |
| Rows left 'sending' at the stop | 0 |
| Restart to readiness | 8.67 s |
| Settled as 'failed/unconfirmed' | 0 |
| Distinct nonces at Discord (expected) / repeated nonces (the sends whose answer was lost, sent again with the same nonce) | 13802 (13802) / 4 |
| Notifications by state | failed=398 sent=13802 |

#### Final state

| Measure | Value |
|---|---|
| Outbox rows by status | published=48020 |
| Job attempts by type and status | EvaluateMarketAlerts/succeeded=10000, FetchMarketHistory/retry=256, FetchMarketHistory/succeeded=1000, FetchMarketOrders/succeeded=15899, MarketBaselineUpdated/succeeded=1000, MarketSnapshotUpdated/succeeded=2920, SendNotification/succeeded=17201 |
| Notifications by state | failed=398 sent=13802 |
| Alert events by delivery | pending=14200 |
| Completion guards / dead letters | 0 / 0 |
| Peak resident memory of the whole run (VmHWM) | 42 MiB |
| Log records: errors / warnings / pool acquire timeouts | 0 / 8 / 0 |

