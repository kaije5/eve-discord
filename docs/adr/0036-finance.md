# ADR 0036: Financial review from manual records and an optional wallet import

## Status
Accepted, 2026-12-22, for P09. Builds on [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md) (workspace ownership), [ADR 0029](0029-credential-retention-and-grants-module.md) (grants and sync sources), [ADR 0031](0031-contracts-and-obligations.md) (the module pattern) and [ADR 0033](0033-postgresql-and-checked-sql.md) (PostgreSQL and checked SQL). No new infrastructure: PostgreSQL holds everything, Redis holds nothing for finance.

## Context
A player wants to know whether hauling, gas, planetary industry, manufacturing or ratting made ISK. The wallet journal and the market transactions describe the same sale twice, the journal carries the fees as separate rows, the journal covers about thirty days, a sale can be partial, and ISK moves between a pilot's own characters without being income. Profit computed from a missing cost basis or from unconfirmed fees is invented profit, and the product rule says unknown, stale, unavailable and zero are different states.

## Decision
- A new module `modules/finance` depends on `kernel` and platform crates only. `kernel` gains `FinanceConsole`, the web layer's surface. The wallet scope `esi-wallet.read_character_wallet.v1` is the feature `finance`, registered with the grants registry as the source `wallet`, the way inventory registers `assets`.
- **Records.** Purchases (`finance_lots`), sales (`finance_sales`) and transfers (`finance_transfers`) are entered by the player or imported. A purchase may have an unknown unit cost. A sale may have unconfirmed fees. ISK is integer hundredths. Every manual write carries an author and a time.
- **Deduplication.** A wallet transaction is unique per workspace, character and transaction id; a journal row per workspace, character and journal id. A second delivery of the same rows is counted as a duplicate and stored once. A manual record that exactly one wallet row matches (same type, quantity, unit price, within a day, same or unspecified character) is adopted: it keeps its classification and fee figure and is not counted twice. The match must be unambiguous in both directions: one manual candidate for the wallet row, and no second wallet row (in the same read or already stored) that the manual record could equally be. Otherwise nothing is guessed and the wallet row is stored as its own record. The ambiguous case is visible to the player, who can delete the manual duplicate.
- **Journal and transactions are one view.** Proceeds always come from the transaction. The journal `market_transaction` row is only a witness: if its amount differs from the transaction the sale is `journal_mismatch` and unresolved. Fees come from journal rows `transaction_tax` and `brokers_fee` whose context is the transaction (`market_transaction_id`). Journal rows of other kinds are skipped and counted.
- **Fees are reconciled, not assumed.** A wallet sale's fees are confirmed when its `transaction_tax` row is present. Until then the player may enter a figure; it is stored beside journal data with author and time and never replaces a journal figure. A manual sale is reconciled when the player entered fees (zero included). An unreconciled sale shows its proceeds but no result.
- **Cost basis.** First in, first out per item type over the whole workspace, recomputed from the stored rows on every read; no allocation is stored, so a replay or a deleted record cannot leave a stale one. A lot dated after a sale cannot supply it. Units no known acquisition covers, and units of a lot with unknown cost, make the sale `basis_unknown`. Partial sales consume part of a lot and leave the rest unsold at its remaining cost; lot fees are spread by cumulative floor so the parts add up exactly.
- **Realized result.** A sale is realized only when neither the journal mismatches nor the basis is unknown nor the fees are unreconciled. The overview reports the realized total, the proceeds of unresolved sales and their count, the cost of unsold units whose cost is known, and the unsold quantity whose cost is not. It never shows an unresolved sale as profit. Estimated margins of unsold stock need market quotes and are not shown.
- **Transfers.** A transfer between two of the player's characters (ISK or goods) is recorded and shown and affects neither proceeds, cost nor result.
- **Classification.** The player classifies a purchase or sale as gas, pi, manufacturing, ratting, hauling, trading, other, or leaves it `unclassified`. Version-guarded.
- **Switches.** `FINANCE__ENABLED` (default false, needs web) and `FINANCE__IMPORTS_ENABLED` (default true). Importing off registers the source for cleanup only: no new consent, no sync, manual records fully usable, and disconnecting a grant saved earlier still purges what it imported. The deletion hooks are registered even when the module is off.
- **Consent revoked.** Disconnect or character removal deletes the character's imported purchases, sales, journal rows and import record. A manual record the wallet had adopted becomes manual again with its classification. Manual records stay. A sync that finishes after workspace deletion finds no workspace and writes nothing.
- **Ownership root, limits.** Every `finance_` table references `accounts_workspaces` with `ON DELETE CASCADE`, as ADR 0030 and 0031. At most 5,000 records of each kind per workspace, manual and imported together. A wallet read that would pass the limit is refused whole (nothing from it is stored) and the sync fails permanently with a visible message instead of dropping rows. Imported records cannot be deleted by hand. A purchase's fees come from the journal broker-fee row when one exists, otherwise from the figure stored on the record (the player's entry for an adopted purchase); the purchase list shows the same figure settlement uses.
- **Retention.** Imported rows stay while the grant is active; the journal and transaction windows are ESI's (about thirty days), so older rows are never re-read but are kept. No age pruning in P09, a known limitation.

## Alternatives
- **Sum the journal and the transactions.** Counts every sale twice. Rejected; proceeds come from transactions and the journal only witnesses and supplies fees.
- **Treat missing fees as zero.** Looks complete and overstates profit. Rejected; unconfirmed fees are unresolved.
- **Store the allocation of sales to purchases.** Faster reads, but an import replay, a late purchase or a deletion needs repair logic. Rejected; recomputing from stored rows is deterministic and the data is small (5,000 per kind).
- **Average cost instead of FIFO.** Hides which purchase a sale used. Rejected; FIFO is explainable line by line.
- **Delete adopted rows on revocation.** Loses the player's classification and fee figure. Rejected; they revert to manual.
- **Guess between two matching manual records.** Rejected; a wrong adoption silently changes a record the player entered.

## Trade-offs
- FIFO is per type over the workspace, not per character or location. A transfer therefore needs no basis movement, and a sale by one character may use another character's purchase.
- Reading recomputes every sale. With the 5,000-record cap this is cheap, and no cache can go stale.
- The match window is one day: a manual sale entered with a very different time stays a separate record and the player removes the duplicate.
- An unrecognised `transaction_tax` context leaves the sale `fees_unreconciled`, which is safe but needs a manual fee figure.
- Broker fees on purchases are counted when present as `brokers_fee` rows; a purchase whose fee row is missing is treated as fee-free, which understates cost slightly. The player can edit manual lots; wallet lots have no manual fee field.
- Estimated margins and unsold market value are not computed. Corporation wallets and loyalty point stores are not covered.

## Consequences
- Migration `0020_finance.sql` (renumber on rebase when another change takes the number); configuration keys `FINANCE__ENABLED` and `FINANCE__IMPORTS_ENABLED`.
- The production feature registry gains `finance` when the module and its imports are on; the grants panel offers it then.
- The web API gains `/api/v1/finance` routes ([web API](../integrations/web-api.md#finance-p09)). `AccountsService` gains `with_finance`; the `modules` object of `/api/v1/me` gains `finance`. `FeatureRegistry` gains `with_source`.
- The shared ESI client gains `wallet_journal` and `wallet_transactions` under the same rate budget.

## Reconsider when
Corporation wallets are wanted; estimated margins need market quotes; the journal context for fee rows turns out different from `market_transaction_id` in live data; players need basis per character or location; or record counts outgrow recomputation on read.

## Amendment: last resolved sale per item (L04 T5, 2027-01-01)
The profit finder ([ADR 0047](0047-profit-finder.md)) shows, beside an estimate, the last sale of the item with a known result. Finance gains one read, `Service.LastResolved(ctx, workspace, types)`: it settles the workspace with the same first-in first-out rule as the console and returns, per requested type, the latest sale (time, then record id) whose result is realized, with units, gross and profit in integer hundredths, whatever the sale's origin. A sale with an unknown cost basis, unconfirmed fees or a journal mismatch is skipped and never returned as zero; a confirmed break-even is a real 0; a type with no such sale is absent. At most 150 types per call (an `*InvalidError` above that, before storage is read); a failed read is an error, never an empty answer. Nothing is stored or added to the schema. Planning declares the port (`planning/application.Realized`); `internal/app/realized.go` adapts it with a compile-time assertion, so no module imports another. The read costs one workspace snapshot, like the overview.
