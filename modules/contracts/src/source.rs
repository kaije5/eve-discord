//! The contracts sync source (feature `contracts`): reads a character's contract list through the
//! grant's access token, keeps only what concerns the character, reads the items of open item
//! exchanges once, and publishes the result as one commit (ADR 0031).

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, FeatureSpec, PortError, StagedSync, SyncError, SyncReport, SyncRun,
    SyncSource, SyncSourceSpec, UnixMillis, WorkspaceId,
};
use platform_eve::{ContractsFetch, EsiClient, EsiContract, EsiContractItem, EsiError};
use secrecy::SecretString;

use crate::{
    normalize_status, perspective, side_of, ContractKind, ContractsError, Imported, ItemKind,
    ItemsState, NewItem, Role, SqliteContractsStore, Status, SyncCommit,
};

pub const CONTRACTS_FEATURE: &str = "contracts";
pub const CONTRACTS_SCOPE: &str = "esi-contracts.read_character_contracts.v1";
const SOURCE: &str = "contracts";
/// ESI caches the contract list for five minutes; a quarter of an hour is plenty for deadlines.
const INTERVAL: Duration = Duration::from_secs(900);
/// Wait used when ESI limits us without saying for how long.
const DEFAULT_RETRY: Duration = Duration::from_secs(60);
/// Item lists read per run. Contracts beyond it stay `pending` and are read by the next runs, so
/// one big backlog cannot exhaust the shared ESI rate budget.
pub const MAX_ITEM_FETCHES: usize = 25;

/// Where contracts come from. The ESI adapter is [`EsiContractsApi`]; tests use fakes.
pub trait ContractsApi: Send + Sync {
    fn contracts<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<ContractsFetch, SyncError>>;
    /// `None`: ESI does not give this character the items.
    fn items<'a>(
        &'a self,
        character: EveCharacterId,
        contract_id: u64,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<Option<Vec<EsiContractItem>>, SyncError>>;
}

pub struct EsiContractsApi {
    esi: Arc<EsiClient>,
}

impl EsiContractsApi {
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

impl ContractsApi for EsiContractsApi {
    fn contracts<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<ContractsFetch, SyncError>> {
        Box::pin(async move {
            self.esi
                .character_contracts(character, token)
                .await
                .map_err(sync_error)
        })
    }

    fn items<'a>(
        &'a self,
        character: EveCharacterId,
        contract_id: u64,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<Option<Vec<EsiContractItem>>, SyncError>> {
        Box::pin(async move {
            self.esi
                .contract_items(character, contract_id, token)
                .await
                .map_err(sync_error)
        })
    }
}

/// What `run` hands to `commit`: converted, validated, not yet published.
struct StagedContracts {
    contracts: Vec<Imported>,
    observed_at: Option<UnixMillis>,
    expires: Option<UnixMillis>,
    skipped_invalid: u32,
    skipped_other: u32,
}

/// Why a contract is not kept.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Skip {
    /// ESI sent something this module cannot read.
    Invalid,
    /// A corporation, unrelated or unsupported contract.
    Other,
}

const MAX_TITLE_CHARS: usize = 80;

/// Converts one ESI contract to the character's point of view. Ownership is never inferred
/// from visibility: only issuer, acceptor and assignee relations count.
fn convert(c: &EsiContract, character: EveCharacterId) -> Result<Imported, Skip> {
    if c.for_corporation {
        return Err(Skip::Other);
    }
    let kind = match c.kind.as_str() {
        "item_exchange" => ContractKind::ItemExchange,
        "courier" => ContractKind::Courier,
        _ => return Err(Skip::Other),
    };
    let me = character.get();
    let role = if c.issuer_id == me {
        Role::Issuer
    } else if c.acceptor_id == me {
        Role::Acceptor
    } else if c.assignee_id == me {
        Role::Assignee
    } else {
        return Err(Skip::Other);
    };
    let status = normalize_status(&c.status).ok_or(Skip::Invalid)?;
    let terms = perspective(role, c.price.hundredths(), c.reward.hundredths());
    Ok(Imported {
        contract_id: c.contract_id,
        kind,
        role,
        status,
        title: c.title.chars().take(MAX_TITLE_CHARS).collect(),
        start_location_id: c.start_location_id.filter(|id| *id > 0),
        end_location_id: c.end_location_id.filter(|id| *id > 0),
        isk_in: terms.isk_in,
        isk_out: terms.isk_out,
        collateral: c.collateral.hundredths(),
        volume_micro_m3: c.volume_micro_m3,
        issued_at: c.date_issued,
        expires_at: c.date_expired,
        accepted_at: c.date_accepted,
        completed_at: c.date_completed,
        days_to_complete: c.days_to_complete,
        acceptor_id: c.acceptor_id,
        // A courier's contents are never read; an exchange is read below.
        items_state: match kind {
            ContractKind::Courier => ItemsState::Sealed,
            ContractKind::ItemExchange => ItemsState::Pending,
        },
        items: Vec::new(),
    })
}

fn convert_item(item: &EsiContractItem, role: Role) -> Option<NewItem> {
    if item.quantity == 0 {
        return None;
    }
    let kind = if item.raw_quantity == Some(-2) {
        ItemKind::BlueprintCopy
    } else if item.is_singleton {
        ItemKind::Singleton
    } else {
        ItemKind::Stack
    };
    Some(NewItem {
        type_id: item.type_id,
        quantity: item.quantity,
        side: side_of(role, item.is_included),
        kind,
    })
}

/// The grants runner's view of contracts: registered once, run per grant.
pub struct ContractsSource {
    api: Arc<dyn ContractsApi>,
    store: SqliteContractsStore,
    clock: Arc<dyn Clock>,
    demand: Option<Arc<crate::DemandPublisher>>,
}

impl ContractsSource {
    #[must_use]
    pub fn new(
        api: Arc<dyn ContractsApi>,
        store: SqliteContractsStore,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            api,
            store,
            clock,
            demand: None,
        }
    }

    /// Publishes the markets of the open exchanges after every committed sync.
    #[must_use]
    pub fn with_demand(mut self, demand: Arc<crate::DemandPublisher>) -> Self {
        self.demand = Some(demand);
        self
    }

    #[must_use]
    pub const fn spec_const() -> SyncSourceSpec {
        SyncSourceSpec {
            source: SOURCE,
            feature: FeatureSpec {
                id: CONTRACTS_FEATURE,
                scopes: &[CONTRACTS_SCOPE],
            },
            interval: INTERVAL,
        }
    }

    /// Reads the items of the exchanges whose items are not known yet, open ones first, at most
    /// [`MAX_ITEM_FETCHES`] per run.
    async fn read_items(&self, run: &SyncRun, contracts: &mut [Imported]) -> Result<(), SyncError> {
        let known = self
            .store
            .item_states(&run.workspace, run.character)
            .await
            .map_err(|e| SyncError::Transient(e.to_string()))?;
        let mut wanted: Vec<usize> = contracts
            .iter()
            .enumerate()
            .filter(|(_, c)| {
                c.kind == ContractKind::ItemExchange
                    && matches!(known.get(&c.contract_id), None | Some(ItemsState::Pending))
            })
            .map(|(i, _)| i)
            .collect();
        // Open contracts first: they are the ones that can still be acted on.
        wanted.sort_by_key(|&i| {
            let open = matches!(
                contracts[i].status,
                Status::Outstanding | Status::InProgress
            );
            (!open, i)
        });
        for &i in wanted.iter().take(MAX_ITEM_FETCHES) {
            let contract_id = contracts[i].contract_id;
            let role = contracts[i].role;
            let items = self
                .api
                .items(run.character, contract_id, &run.access.token)
                .await?;
            match items {
                Some(list) if !list.is_empty() => {
                    contracts[i].items = list
                        .iter()
                        .filter_map(|item| convert_item(item, role))
                        .collect();
                    contracts[i].items_state = if contracts[i].items.is_empty() {
                        ItemsState::Hidden
                    } else {
                        ItemsState::Known
                    };
                }
                // ESI would not say, or said nothing: unknown stays unknown.
                _ => contracts[i].items_state = ItemsState::Hidden,
            }
        }
        Ok(())
    }
}

impl SyncSource for ContractsSource {
    fn spec(&self) -> SyncSourceSpec {
        Self::spec_const()
    }

    fn run<'a>(&'a self, run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            let fetched = self.api.contracts(run.character, &run.access.token).await?;
            let mut skipped_invalid = fetched.skipped_invalid;
            let mut skipped_other = 0_u32;
            let mut contracts = Vec::new();
            for contract in &fetched.contracts {
                match convert(contract, run.character) {
                    Ok(imported) => contracts.push(imported),
                    Err(Skip::Invalid) => skipped_invalid = skipped_invalid.saturating_add(1),
                    Err(Skip::Other) => skipped_other = skipped_other.saturating_add(1),
                }
            }
            self.read_items(run, &mut contracts).await?;
            Ok(StagedSync(Box::new(StagedContracts {
                contracts,
                observed_at: fetched.observed_at,
                expires: fetched.expires,
                skipped_invalid,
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
                .downcast::<StagedContracts>()
                .map_err(|_| SyncError::Permanent("unexpected staged result".into()))?;
            let now = self.clock.now();
            self.store
                .commit_sync(&SyncCommit {
                    workspace: run.workspace.clone(),
                    character: run.character,
                    now,
                    observed_at: staged.observed_at,
                    skipped_invalid: staged.skipped_invalid,
                    skipped_other: staged.skipped_other,
                    contracts: staged.contracts,
                })
                .await
                .map_err(|e| SyncError::Transient(e.to_string()))?;
            if let Some(demand) = &self.demand {
                // Derived data: the next sync or edit repeats it, so a failure only logs.
                if let Err(error) = demand.refresh(&run.workspace).await {
                    tracing::warn!(%error, "contracts market demand refresh failed");
                }
            }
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
            let storage = |e: ContractsError| {
                PortError::new(kernel::ErrorCategory::TransientInfra, e.to_string())
            };
            self.store
                .purge_character(workspace, character)
                .await
                .map_err(storage)?;
            if let Some(demand) = &self.demand {
                demand.refresh(workspace).await.map_err(storage)?;
            }
            Ok(())
        })
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;
    use std::sync::{Arc, Mutex};

    use kernel::{
        AccessToken, GrantGeneration, GrantId, Isk, ManualClock, SyncRun, TypeId, UnixMillis,
    };
    use secrecy::SecretString;

    use super::*;
    use crate::testkit::*;
    use crate::{EvidenceKind, ItemKind, ItemsState, Origin, Role, Side, Status};

    const OTHER: u64 = 90_000_001;

    type ItemsResult = Result<Option<Vec<EsiContractItem>>, SyncError>;

    struct FakeApi {
        list: Mutex<Result<ContractsFetch, SyncError>>,
        items: Mutex<HashMap<u64, ItemsResult>>,
        item_calls: Mutex<Vec<u64>>,
    }

    impl FakeApi {
        fn new(contracts: Vec<EsiContract>) -> Arc<Self> {
            Arc::new(Self {
                list: Mutex::new(Ok(ContractsFetch {
                    contracts,
                    observed_at: Some(UnixMillis(NOW - 5_000)),
                    expires: Some(UnixMillis(NOW + 300_000)),
                    skipped_invalid: 1,
                })),
                items: Mutex::new(HashMap::new()),
                item_calls: Mutex::new(Vec::new()),
            })
        }

        fn items_for(
            &self,
            contract: u64,
            result: Result<Option<Vec<EsiContractItem>>, SyncError>,
        ) {
            self.items.lock().unwrap().insert(contract, result);
        }
    }

    impl ContractsApi for FakeApi {
        fn contracts<'a>(
            &'a self,
            _c: EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<ContractsFetch, SyncError>> {
            Box::pin(async move { self.list.lock().unwrap().clone() })
        }

        fn items<'a>(
            &'a self,
            _c: EveCharacterId,
            contract_id: u64,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<Option<Vec<EsiContractItem>>, SyncError>> {
            Box::pin(async move {
                self.item_calls.lock().unwrap().push(contract_id);
                self.items
                    .lock()
                    .unwrap()
                    .get(&contract_id)
                    .cloned()
                    .unwrap_or(Ok(None))
            })
        }
    }

    fn run_for(generation: u64) -> SyncRun {
        SyncRun {
            grant_id: "0123456789abcdef0123456789abcdef"
                .parse::<GrantId>()
                .unwrap(),
            workspace: ws(WS),
            character: character(),
            generation: GrantGeneration(generation),
            access: AccessToken {
                token: SecretString::from("tok".to_owned()),
                expires_at: UnixMillis(i64::MAX),
            },
        }
    }

    fn esi(id: u64, kind: &str, status: &str) -> EsiContract {
        EsiContract {
            contract_id: id,
            kind: kind.into(),
            status: status.into(),
            issuer_id: CHARACTER,
            assignee_id: 0,
            acceptor_id: 0,
            for_corporation: false,
            start_location_id: Some(JITA),
            end_location_id: Some(AMARR),
            price: Isk::from_hundredths(500_000),
            reward: Isk::from_hundredths(120_000),
            collateral: Isk::from_hundredths(0),
            volume_micro_m3: Some(1_000_000),
            days_to_complete: Some(3),
            title: "t".into(),
            date_issued: UnixMillis(NOW - DAY),
            date_expired: UnixMillis(NOW + 10 * DAY),
            date_accepted: None,
            date_completed: None,
        }
    }

    fn esi_item(record: u64, type_id: u32, qty: u64, included: bool) -> EsiContractItem {
        EsiContractItem {
            record_id: record,
            type_id: TypeId::new(type_id),
            quantity: qty,
            is_included: included,
            is_singleton: false,
            raw_quantity: None,
        }
    }

    struct Rig {
        _t: TestDb,
        store: SqliteContractsStore,
        api: Arc<FakeApi>,
        source: ContractsSource,
    }

    async fn rig(contracts: Vec<EsiContract>) -> Rig {
        let t = test_db().await;
        let store = SqliteContractsStore::new(t.db.clone());
        let api = FakeApi::new(contracts);
        let source = ContractsSource::new(
            api.clone(),
            store.clone(),
            Arc::new(ManualClock::new(UnixMillis(NOW))),
        );
        Rig {
            _t: t,
            store,
            api,
            source,
        }
    }

    async fn sync(rig: &Rig) -> kernel::SyncReport {
        let run = run_for(1);
        let staged = rig.source.run(&run).await.unwrap();
        rig.source.commit(&run, staged).await.unwrap()
    }

    async fn stored(rig: &Rig) -> Vec<crate::Obligation> {
        rig.store.list(&ws(WS)).await.unwrap()
    }

    #[test]
    fn spec_asks_only_for_the_contracts_scope() {
        let spec = ContractsSource::spec_const();
        assert_eq!(spec.feature.id, "contracts");
        assert_eq!(
            spec.feature.scopes,
            &["esi-contracts.read_character_contracts.v1"]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_issuer_receives_the_price_and_pays_the_reward() {
        let rig = rig(vec![esi(1, "item_exchange", "outstanding")]).await;
        rig.api.items_for(
            1,
            Ok(Some(vec![
                esi_item(1, 34, 100, true),
                esi_item(2, 35, 7, false),
            ])),
        );
        sync(&rig).await;
        let o = &stored(&rig).await[0];
        assert_eq!(o.role, Some(Role::Issuer));
        assert_eq!((o.isk_in, o.isk_out), (500_000, 120_000));
        let sides: Vec<_> = o.items.iter().map(|i| (i.type_id.get(), i.side)).collect();
        assert_eq!(sides, vec![(34, Side::Give), (35, Side::Receive)]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_acceptor_pays_the_price_and_gets_the_included_items() {
        let mut contract = esi(1, "item_exchange", "in_progress");
        contract.issuer_id = OTHER;
        contract.assignee_id = CHARACTER;
        contract.acceptor_id = CHARACTER;
        contract.date_accepted = Some(UnixMillis(NOW - 1_000));
        let rig = rig(vec![contract]).await;
        rig.api
            .items_for(1, Ok(Some(vec![esi_item(1, 34, 100, true)])));
        sync(&rig).await;
        let o = &stored(&rig).await[0];
        assert_eq!(o.role, Some(Role::Acceptor));
        // The same ESI terms, seen from the other side.
        assert_eq!((o.isk_in, o.isk_out), (120_000, 500_000));
        assert_eq!(o.items[0].side, Side::Receive);
        assert_eq!(o.evidence[0].kind, EvidenceKind::Accepted);
        assert_eq!(o.evidence[0].actor_id, CHARACTER);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_offer_not_yet_accepted_is_an_assignee_obligation() {
        let mut contract = esi(1, "item_exchange", "outstanding");
        contract.issuer_id = OTHER;
        contract.assignee_id = CHARACTER;
        let rig = rig(vec![contract]).await;
        rig.api
            .items_for(1, Ok(Some(vec![esi_item(1, 34, 100, true)])));
        sync(&rig).await;
        assert_eq!(stored(&rig).await[0].role, Some(Role::Assignee));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn contracts_that_do_not_concern_the_character_are_left_out_and_counted() {
        let mut corp = esi(1, "item_exchange", "outstanding");
        corp.for_corporation = true;
        let mut stranger = esi(2, "item_exchange", "outstanding");
        stranger.issuer_id = OTHER;
        stranger.assignee_id = OTHER + 1;
        let mut corp_assignee = esi(3, "courier", "outstanding");
        corp_assignee.issuer_id = OTHER;
        corp_assignee.assignee_id = 98_000_001;
        let auction = esi(4, "auction", "outstanding");
        let loan = esi(5, "loan", "outstanding");
        let odd_status = esi(6, "courier", "teleported");
        let rig = rig(vec![
            corp,
            stranger,
            corp_assignee,
            auction,
            loan,
            odd_status,
        ])
        .await;
        sync(&rig).await;
        assert!(stored(&rig).await.is_empty());
        let info = &rig.store.sources(&ws(WS)).await.unwrap()[0];
        // One malformed row from ESI, plus six rows that are not this character's obligations.
        assert_eq!((info.skipped_invalid, info.skipped_other), (1 + 1, 5));
        assert!(rig.api.item_calls.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_courier_is_sealed_with_its_volume_and_its_items_are_never_read() {
        let mut courier = esi(8, "courier", "outstanding");
        courier.assignee_id = CHARACTER;
        courier.issuer_id = OTHER;
        courier.collateral = Isk::from_hundredths(100_000_000);
        courier.volume_micro_m3 = Some(12_500_000_000);
        let rig = rig(vec![courier]).await;
        sync(&rig).await;
        let o = &stored(&rig).await[0];
        assert_eq!(o.items_state, ItemsState::Sealed);
        assert_eq!(o.volume_micro_m3, Some(12_500_000_000));
        assert_eq!(o.collateral, 100_000_000);
        assert!(o.items.is_empty());
        assert!(rig.api.item_calls.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn items_esi_will_not_give_are_hidden_not_guessed() {
        let rig = rig(vec![
            esi(1, "item_exchange", "outstanding"),
            esi(2, "item_exchange", "outstanding"),
        ])
        .await;
        rig.api.items_for(1, Ok(None));
        rig.api.items_for(2, Ok(Some(Vec::new())));
        sync(&rig).await;
        for o in stored(&rig).await {
            assert_eq!(o.items_state, ItemsState::Hidden, "{:?}", o.contract_id);
            assert!(o.items.is_empty());
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn blueprint_copies_and_singletons_keep_their_kind() {
        let rig = rig(vec![esi(1, "item_exchange", "outstanding")]).await;
        let mut bpc = esi_item(1, 999, 1, true);
        bpc.is_singleton = true;
        bpc.raw_quantity = Some(-2);
        let mut ship = esi_item(2, 587, 1, true);
        ship.is_singleton = true;
        ship.raw_quantity = Some(-1);
        rig.api
            .items_for(1, Ok(Some(vec![bpc, ship, esi_item(3, 34, 5, true)])));
        sync(&rig).await;
        let kinds: Vec<_> = stored(&rig).await[0].items.iter().map(|i| i.kind).collect();
        assert_eq!(
            kinds,
            vec![
                ItemKind::BlueprintCopy,
                ItemKind::Singleton,
                ItemKind::Stack
            ]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn items_are_read_once_and_a_backlog_is_spread_over_runs() {
        let contracts: Vec<_> = (1..=30)
            .map(|id| esi(id, "item_exchange", "outstanding"))
            .collect();
        let rig = rig(contracts).await;
        for id in 1..=30 {
            rig.api
                .items_for(id, Ok(Some(vec![esi_item(id, 34, 1, true)])));
        }
        sync(&rig).await;
        assert_eq!(rig.api.item_calls.lock().unwrap().len(), MAX_ITEM_FETCHES);
        let pending = stored(&rig)
            .await
            .iter()
            .filter(|o| o.items_state == ItemsState::Pending)
            .count();
        assert_eq!(pending, 5);
        // The next run reads only the five that are still pending.
        rig.api.item_calls.lock().unwrap().clear();
        sync(&rig).await;
        assert_eq!(rig.api.item_calls.lock().unwrap().len(), 5);
        assert!(stored(&rig)
            .await
            .iter()
            .all(|o| o.items_state == ItemsState::Known));
        // And a third reads nothing.
        rig.api.item_calls.lock().unwrap().clear();
        sync(&rig).await;
        assert!(rig.api.item_calls.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_committed_sync_publishes_the_markets_of_its_open_exchanges() {
        let rig = rig(vec![esi(2, "item_exchange", "outstanding")]).await;
        rig.api
            .items_for(2, Ok(Some(vec![esi_item(1, 34, 100, true)])));
        let demand = Arc::new(FakeDemand::default());
        let source = ContractsSource::new(
            rig.api.clone(),
            rig.store.clone(),
            Arc::new(ManualClock::new(UnixMillis(NOW))),
        )
        .with_demand(Arc::new(crate::DemandPublisher::new(
            rig.store.clone(),
            demand.clone(),
            Arc::new(FakeCatalog),
            Arc::new(ManualClock::new(UnixMillis(NOW))),
        )));
        let run = run_for(1);
        let staged = source.run(&run).await.unwrap();
        source.commit(&run, staged).await.unwrap();
        let holder = format!("contracts:{WS}:");
        assert_eq!(
            demand.holds.lock().unwrap()[&holder][0].1.type_id,
            TypeId::new(34)
        );
        demand
            .unavailable
            .store(true, std::sync::atomic::Ordering::SeqCst);
        assert!(source.purge(&ws(WS), character()).await.is_err());
        assert!(stored(&rig).await.is_empty());
        demand
            .unavailable
            .store(false, std::sync::atomic::Ordering::SeqCst);
        source.purge(&ws(WS), character()).await.unwrap();
        assert!(demand.holds.lock().unwrap()[&holder].is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn refreshing_twice_adds_no_rows_versions_evidence_or_items() {
        let mut accepted = esi(1, "courier", "in_progress");
        accepted.issuer_id = OTHER;
        accepted.assignee_id = CHARACTER;
        accepted.acceptor_id = CHARACTER;
        accepted.date_accepted = Some(UnixMillis(NOW - 1_000));
        let rig = rig(vec![esi(2, "item_exchange", "outstanding"), accepted]).await;
        rig.api
            .items_for(2, Ok(Some(vec![esi_item(1, 34, 100, true)])));
        sync(&rig).await;
        let first = stored(&rig).await;
        sync(&rig).await;
        let second = stored(&rig).await;
        assert_eq!(first.len(), 2);
        assert_eq!(
            first
                .iter()
                .map(|o| (&o.id, o.version, o.items.len(), o.evidence.len()))
                .collect::<Vec<_>>(),
            second
                .iter()
                .map(|o| (&o.id, o.version, o.items.len(), o.evidence.len()))
                .collect::<Vec<_>>()
        );
        assert!(second.iter().all(|o| o.origin == Origin::Esi));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_cache_expiry_becomes_the_next_eligible_time() {
        let rig = rig(vec![esi(1, "courier", "outstanding")]).await;
        let report = sync(&rig).await;
        assert_eq!(report.next_eligible_in, Some(Duration::from_secs(300)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_expired_outstanding_contract_is_still_outstanding_in_storage() {
        let mut stale = esi(1, "courier", "outstanding");
        stale.date_expired = UnixMillis(NOW - DAY);
        let rig = rig(vec![stale]).await;
        sync(&rig).await;
        let o = &stored(&rig).await[0];
        // ESI's word is stored; the clock is applied when it is shown.
        assert_eq!(o.status, Status::Outstanding);
        assert_eq!(o.deadline_at, Some(UnixMillis(NOW - DAY)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_list_keeps_the_previous_data() {
        let rig = rig(vec![esi(1, "courier", "outstanding")]).await;
        sync(&rig).await;
        *rig.api.list.lock().unwrap() = Err(SyncError::Transient("page 2 failed".into()));
        let err = rig.source.run(&run_for(1)).await.unwrap_err();
        assert!(matches!(err, SyncError::Transient(_)));
        assert_eq!(stored(&rig).await.len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_item_read_fails_the_run_and_commits_nothing() {
        let rig = rig(vec![esi(1, "item_exchange", "outstanding")]).await;
        rig.api.items_for(1, Err(SyncError::Unauthorized));
        let err = rig.source.run(&run_for(1)).await.unwrap_err();
        assert_eq!(err, SyncError::Unauthorized);
        assert!(stored(&rig).await.is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn purge_removes_the_characters_imports() {
        let rig = rig(vec![esi(1, "courier", "outstanding")]).await;
        sync(&rig).await;
        rig.source.purge(&ws(WS), character()).await.unwrap();
        assert!(stored(&rig).await.is_empty());
    }
}
