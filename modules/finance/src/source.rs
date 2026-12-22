//! The wallet sync source (feature `finance`): reads a character's wallet journal and market
//! transactions through the grant's access token, keeps the rows finance needs and publishes them
//! as one idempotent commit (ADR 0036). Disabling imports leaves manual records untouched.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, FeatureSpec, PortError, StagedSync, SyncError, SyncReport, SyncRun,
    SyncSource, SyncSourceSpec, UnixMillis, WorkspaceId,
};
use platform_eve::{EsiClient, EsiError, JournalFetch, TransactionsFetch};
use secrecy::SecretString;

use crate::{
    FinanceError, JournalKind, PgFinanceStore, WalletCommit, WalletJournal, WalletTransaction,
};

pub const FINANCE_FEATURE: &str = "finance";
pub const WALLET_SCOPE: &str = "esi-wallet.read_character_wallet.v1";
const SOURCE: &str = "wallet";
/// ESI caches the wallet for an hour; half an hour keeps new fee rows from waiting long.
const INTERVAL: Duration = Duration::from_secs(1_800);
/// Wait used when ESI limits us without saying for how long.
const DEFAULT_RETRY: Duration = Duration::from_secs(60);

/// Where the wallet comes from. The ESI adapter is [`EsiWalletApi`]; tests use fakes.
pub trait WalletApi: Send + Sync {
    fn journal<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<JournalFetch, SyncError>>;
    fn transactions<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<TransactionsFetch, SyncError>>;
}

pub struct EsiWalletApi {
    esi: Arc<EsiClient>,
}

impl EsiWalletApi {
    #[must_use]
    pub fn new(esi: Arc<EsiClient>) -> Self {
        Self { esi }
    }
}

fn sync_error(error: EsiError) -> SyncError {
    match error {
        EsiError::Unauthorized(_) => SyncError::Unauthorized,
        EsiError::RateLimited { retry_after } => SyncError::RateLimited {
            retry_after: retry_after.unwrap_or(DEFAULT_RETRY),
        },
        EsiError::Throttled { retry_after } => SyncError::RateLimited { retry_after },
        e @ (EsiError::Server(_)
        | EsiError::Timeout
        | EsiError::Transport
        | EsiError::Inconsistent(_)) => SyncError::Transient(e.to_string()),
        e @ (EsiError::Client(_) | EsiError::TooLarge | EsiError::Protocol(_)) => {
            SyncError::Permanent(e.to_string())
        }
    }
}

impl WalletApi for EsiWalletApi {
    fn journal<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<JournalFetch, SyncError>> {
        Box::pin(async move {
            self.esi
                .wallet_journal(character, token)
                .await
                .map_err(sync_error)
        })
    }

    fn transactions<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<TransactionsFetch, SyncError>> {
        Box::pin(async move {
            self.esi
                .wallet_transactions(character, token)
                .await
                .map_err(sync_error)
        })
    }
}

/// What `run` hands to `commit`: converted, not yet published.
struct StagedWallet {
    transactions: Vec<WalletTransaction>,
    journal: Vec<WalletJournal>,
    observed_at: Option<UnixMillis>,
    expires: Option<UnixMillis>,
    skipped_invalid: u32,
    skipped_other: u32,
}

/// The grants runner's view of finance: registered once, run per grant.
pub struct WalletSource {
    api: Arc<dyn WalletApi>,
    store: PgFinanceStore,
    clock: Arc<dyn Clock>,
}

impl WalletSource {
    #[must_use]
    pub fn new(api: Arc<dyn WalletApi>, store: PgFinanceStore, clock: Arc<dyn Clock>) -> Self {
        Self { api, store, clock }
    }

    #[must_use]
    pub const fn spec_const() -> SyncSourceSpec {
        SyncSourceSpec {
            source: SOURCE,
            feature: FeatureSpec {
                id: FINANCE_FEATURE,
                scopes: &[WALLET_SCOPE],
            },
            interval: INTERVAL,
        }
    }
}

fn kind_of(ref_type: &str) -> Option<JournalKind> {
    JournalKind::parse(ref_type)
}

impl SyncSource for WalletSource {
    fn spec(&self) -> SyncSourceSpec {
        Self::spec_const()
    }

    fn run<'a>(&'a self, run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            let journal = self.api.journal(run.character, &run.access.token).await?;
            let fetched = self
                .api
                .transactions(run.character, &run.access.token)
                .await?;
            let mut skipped_other = 0_u32;
            let mut rows = Vec::new();
            for entry in &journal.entries {
                match kind_of(&entry.ref_type) {
                    Some(kind) => rows.push(WalletJournal {
                        journal_id: entry.id,
                        kind,
                        amount: entry.amount,
                        context_id: entry.context_id,
                        context_id_type: entry.context_id_type.clone(),
                        date: entry.date,
                    }),
                    None => skipped_other = skipped_other.saturating_add(1),
                }
            }
            let transactions = fetched
                .transactions
                .iter()
                .map(|t| WalletTransaction {
                    transaction_id: t.transaction_id,
                    journal_ref_id: t.journal_ref_id,
                    type_id: t.type_id,
                    quantity: t.quantity,
                    unit_price: t.unit_price,
                    is_buy: t.is_buy,
                    location_id: t.location_id,
                    date: t.date,
                })
                .collect();
            Ok(StagedSync(Box::new(StagedWallet {
                transactions,
                journal: rows,
                observed_at: journal.observed_at.or(fetched.observed_at),
                // Both lists must have aged out of ESI's cache before a run can see anything new.
                expires: journal.expires.max(fetched.expires),
                skipped_invalid: journal
                    .skipped_invalid
                    .saturating_add(fetched.skipped_invalid),
                skipped_other,
            })))
        })
    }

    fn commit<'a>(
        &'a self,
        run: &'a SyncRun,
        staged: StagedSync,
    ) -> BoxFuture<'a, Result<SyncReport, SyncError>> {
        Box::pin(async move {
            let staged = staged
                .0
                .downcast::<StagedWallet>()
                .map_err(|_| SyncError::Permanent("unexpected staged result".into()))?;
            let now = self.clock.now();
            self.store
                .commit_wallet(&WalletCommit {
                    workspace: run.workspace.clone(),
                    character: run.character,
                    now,
                    observed_at: staged.observed_at,
                    skipped_invalid: staged.skipped_invalid,
                    skipped_other: staged.skipped_other,
                    transactions: staged.transactions,
                    journal: staged.journal,
                })
                .await
                .map_err(|e| match e {
                    // The workspace is gone: retrying cannot help and must not recreate anything.
                    FinanceError::NotFound => SyncError::Permanent("workspace is gone".into()),
                    // Retrying cannot make room; surface it instead of looping.
                    FinanceError::Invalid(text) => SyncError::Permanent(text.to_owned()),
                    other => SyncError::Transient(other.to_string()),
                })?;
            let next_eligible_in = staged
                .expires
                .and_then(|at| u64::try_from(at.as_i64() - now.as_i64()).ok())
                .filter(|ms| *ms > 0)
                .map(Duration::from_millis);
            Ok(SyncReport { next_eligible_in })
        })
    }

    fn purge<'a>(
        &'a self,
        workspace: &'a WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.store
                .purge_character(workspace, character)
                .await
                .map(|_| ())
                .map_err(|e| PortError::new(kernel::ErrorCategory::TransientInfra, e.to_string()))
        })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::{Arc, Mutex};
    use std::time::Duration;

    use futures_util::future::BoxFuture;
    use kernel::{
        AccessToken, GrantGeneration, GrantId, ManualClock, SyncError, SyncRun, SyncSource,
        UnixMillis,
    };
    use platform_eve::{EsiJournalEntry, EsiWalletTransaction, JournalFetch, TransactionsFetch};
    use secrecy::SecretString;

    use super::*;
    use crate::testkit::*;
    use crate::PgFinanceStore;

    struct FakeApi {
        journal: Mutex<Result<JournalFetch, SyncError>>,
        transactions: Mutex<Result<TransactionsFetch, SyncError>>,
    }

    impl WalletApi for FakeApi {
        fn journal<'a>(
            &'a self,
            _c: kernel::EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<JournalFetch, SyncError>> {
            Box::pin(async move { self.journal.lock().unwrap().clone() })
        }

        fn transactions<'a>(
            &'a self,
            _c: kernel::EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<TransactionsFetch, SyncError>> {
            Box::pin(async move { self.transactions.lock().unwrap().clone() })
        }
    }

    fn entry(id: u64, ref_type: &str, amount: i64, ctx: Option<u64>) -> EsiJournalEntry {
        EsiJournalEntry {
            id,
            ref_type: ref_type.into(),
            amount,
            context_id: ctx,
            context_id_type: ctx.map(|_| "market_transaction_id".to_owned()),
            date: UnixMillis(NOW - DAY),
        }
    }

    fn tx(id: u64, journal: u64, is_buy: bool) -> EsiWalletTransaction {
        EsiWalletTransaction {
            transaction_id: id,
            journal_ref_id: journal,
            type_id: TRIT,
            quantity: 40,
            unit_price: 800,
            is_buy,
            location_id: JITA,
            date: UnixMillis(NOW - DAY),
        }
    }

    fn api() -> Arc<FakeApi> {
        Arc::new(FakeApi {
            journal: Mutex::new(Ok(JournalFetch {
                entries: vec![
                    entry(5, "market_transaction", 32_000, Some(777)),
                    entry(7, "transaction_tax", -800, Some(777)),
                    entry(9, "player_donation", 5_000_000, None),
                ],
                observed_at: Some(UnixMillis(NOW - 5_000)),
                expires: Some(UnixMillis(NOW + 3_600_000)),
                skipped_invalid: 1,
            })),
            transactions: Mutex::new(Ok(TransactionsFetch {
                transactions: vec![tx(777, 5, false), tx(778, 6, true)],
                observed_at: Some(UnixMillis(NOW - 5_000)),
                expires: Some(UnixMillis(NOW + 1_800_000)),
                skipped_invalid: 0,
            })),
        })
    }

    fn run_for() -> SyncRun {
        SyncRun {
            grant_id: "0123456789abcdef0123456789abcdef"
                .parse::<GrantId>()
                .unwrap(),
            workspace: ws(WS),
            character: character(),
            generation: GrantGeneration(1),
            access: AccessToken {
                token: SecretString::from("tok".to_owned()),
                expires_at: UnixMillis(i64::MAX),
            },
        }
    }

    async fn setup(api: Arc<FakeApi>) -> (TestDb, PgFinanceStore, WalletSource) {
        let t = test_db().await;
        let store = PgFinanceStore::new(t.db.clone());
        let clock = Arc::new(ManualClock::new(UnixMillis(NOW)));
        let source = WalletSource::new(api, store.clone(), clock);
        (t, store, source)
    }

    async fn sync(source: &WalletSource) -> kernel::SyncReport {
        let run = run_for();
        let staged = source.run(&run).await.unwrap();
        source.commit(&run, staged).await.unwrap()
    }

    #[test]
    fn the_wallet_scope_is_registered_as_the_finance_feature() {
        let spec = WalletSource::spec_const();
        assert_eq!(spec.feature.id, "finance");
        assert_eq!(
            spec.feature.scopes,
            &["esi-wallet.read_character_wallet.v1"]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_sync_keeps_transactions_and_their_fee_rows_and_counts_the_rest() {
        let (_t, store, source) = setup(api()).await;
        let report = sync(&source).await;
        assert_eq!(
            report.next_eligible_in,
            Some(Duration::from_millis(3_600_000))
        );
        let snap = store.snapshot(&ws(WS)).await.unwrap();
        assert_eq!(
            (snap.sales.len(), snap.lots.len(), snap.journal.len()),
            (1, 1, 2)
        );
        // One unreadable row from ESI and one journal row of no interest.
        assert_eq!(
            (
                snap.sources[0].skipped_invalid,
                snap.sources[0].skipped_other
            ),
            (1, 1)
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn syncing_twice_stores_nothing_twice() {
        let (t, _store, source) = setup(api()).await;
        sync(&source).await;
        sync(&source).await;
        let count: i64 = sqlx::query_scalar(
            "SELECT (SELECT count(*) FROM finance_sales) + (SELECT count(*) FROM finance_lots)
                    + (SELECT count(*) FROM finance_journal)",
        )
        .fetch_one(t.db.pool())
        .await
        .unwrap();
        assert_eq!(count, 4);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_refused_token_stages_nothing() {
        let api = api();
        *api.journal.lock().unwrap() = Err(SyncError::Unauthorized);
        let (_t, store, source) = setup(api).await;
        assert!(matches!(
            source.run(&run_for()).await,
            Err(SyncError::Unauthorized)
        ));
        assert!(store.snapshot(&ws(WS)).await.unwrap().sales.is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn purge_removes_what_the_character_imported() {
        let (_t, store, source) = setup(api()).await;
        sync(&source).await;
        source.purge(&ws(WS), character()).await.unwrap();
        let snap = store.snapshot(&ws(WS)).await.unwrap();
        assert!(snap.sales.is_empty() && snap.journal.is_empty() && snap.sources.is_empty());
    }
}
