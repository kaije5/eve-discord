//! Fakes for the kernel ports and a migrated temporary database.
#![allow(dead_code)]

use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    BaselineView, CatalogLookup, CommandAdmission, DiscordUserId, ErrorCategory, Freshness, Isk,
    ItemHit, JobContext, ManualClock, MarketDemand, MarketId, MarketView, NotificationPermission,
    NotificationPolicy, PortError, PriceObservation, PriceSide, RegionHit, RegionId, Scope,
    StationHit, TypeId, UnixMillis,
};
pub use platform_storage::testing::TestDb;
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use crate::{AlertService, AlertSettings, DemandSync, Evaluator};

pub const FORGE: u32 = 10_000_002;
pub const TRITANIUM: u32 = 34;
pub const JITA: u64 = 60_003_760;
pub const START: i64 = 1_000_000;

pub fn market() -> MarketId {
    MarketId {
        region: RegionId::new(FORGE),
        type_id: TypeId::new(TRITANIUM),
    }
}

pub async fn test_db() -> TestDb {
    TestDb::migrated().await
}

/// Installs a trigger on `table` that makes `event` (for example `INSERT`) fail with `refused`,
/// or, with `skip`, silently skip the row. `when` is an optional condition on `NEW`.
pub async fn trigger(
    db: &platform_storage::Database,
    name: &str,
    table: &str,
    event: &str,
    when: Option<&str>,
    skip: bool,
) {
    let body = if skip {
        "RETURN NULL;"
    } else {
        "RAISE EXCEPTION 'refused';"
    };
    let when = when.map(|w| format!("WHEN ({w})")).unwrap_or_default();
    sqlx::raw_sql(sqlx::AssertSqlSafe(format!(
        "CREATE FUNCTION {name}() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN {body} END $$;
         CREATE TRIGGER {name} BEFORE {event} ON {table} FOR EACH ROW {when}
         EXECUTE FUNCTION {name}();"
    )))
    .execute(db.pool())
    .await
    .unwrap();
}

/// The plan of `sql` as text lines, with sequential scans disabled so that a small test table
/// still shows the index the query can use.
pub async fn plan(db: &platform_storage::Database, sql: &'static str) -> Vec<String> {
    let mut tx = db.begin().await.unwrap();
    sqlx::query("SET LOCAL enable_seqscan = off")
        .execute(&mut *tx)
        .await
        .unwrap();
    let rows: Vec<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!("EXPLAIN {sql}")))
        .fetch_all(&mut *tx)
        .await
        .unwrap();
    rows
}

/// Market data that tests set directly.
#[derive(Default)]
pub struct FakeView {
    pub pause_read: Mutex<
        Option<(
            tokio::sync::oneshot::Sender<()>,
            tokio::sync::oneshot::Receiver<()>,
        )>,
    >,
    pub prices: Mutex<HashMap<(Scope, PriceSide), PriceObservation>>,
    pub baselines: Mutex<HashMap<u32, BaselineView>>,
}

impl FakeView {
    pub fn set_price(&self, side: PriceSide, price: Option<i64>, observed_at: i64, fresh: bool) {
        let freshness = if fresh {
            Freshness::Fresh
        } else {
            Freshness::Stale {
                age: Duration::from_secs(3600),
            }
        };
        let obs = PriceObservation {
            price: price.map(Isk::from_hundredths),
            observed_at: Some(UnixMillis(observed_at)),
            freshness,
        };
        let mut prices = self.prices.lock().unwrap();
        for scope in [Scope::Region, Scope::NpcStations, Scope::Location(JITA)] {
            prices.insert((scope, side), obs);
        }
    }

    pub fn set_baseline(&self, days: u32, average: i64) {
        self.set_baseline_revision(days, average, START);
    }

    pub fn set_baseline_revision(&self, days: u32, average: i64, computed_at: i64) {
        self.baselines.lock().unwrap().insert(
            days,
            BaselineView {
                average: Isk::from_hundredths(average),
                days_used: days,
                total_volume: 1_000,
                window_days: days,
                computed_at: UnixMillis(computed_at),
            },
        );
    }
}

impl MarketView for FakeView {
    fn price(
        &self,
        _market: MarketId,
        scope: Scope,
        side: PriceSide,
    ) -> BoxFuture<'_, Result<PriceObservation, PortError>> {
        let obs = self
            .prices
            .lock()
            .unwrap()
            .get(&(scope, side))
            .copied()
            .unwrap_or(PriceObservation {
                price: None,
                observed_at: None,
                freshness: Freshness::Unavailable,
            });
        Box::pin(async move { Ok(obs) })
    }

    fn baseline(
        &self,
        _market: MarketId,
        window_days: u32,
    ) -> BoxFuture<'_, Result<Option<BaselineView>, PortError>> {
        let b = self.baselines.lock().unwrap().get(&window_days).copied();
        let pause = self.pause_read.lock().unwrap().take();
        Box::pin(async move {
            if let Some((ready, resume)) = pause {
                ready.send(()).unwrap();
                resume.await.unwrap();
            }
            Ok(b)
        })
    }
}

/// In-memory holders, with failure injection.
#[derive(Default)]
pub struct FakeDemand {
    pub holders: Mutex<BTreeMap<String, MarketId>>,
    pub fail_next_hold: Mutex<bool>,
    pub fail_next_release: Mutex<bool>,
}

impl FakeDemand {
    pub fn holders(&self) -> BTreeMap<String, MarketId> {
        self.holders.lock().unwrap().clone()
    }
}

fn valid(market: MarketId) -> bool {
    market.region.get() == FORGE && market.type_id.get() != 25
}

impl MarketDemand for FakeDemand {
    fn hold(&self, holder: String, market: MarketId) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async move {
            if std::mem::take(&mut *self.fail_next_hold.lock().unwrap()) {
                return Err(PortError::new(ErrorCategory::TransientInfra, "down"));
            }
            if !valid(market) {
                return Err(PortError::new(ErrorCategory::Validation, "not marketable"));
            }
            self.holders.lock().unwrap().insert(holder, market);
            Ok(())
        })
    }

    fn release(&self, holder: String) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async move {
            if std::mem::take(&mut *self.fail_next_release.lock().unwrap()) {
                return Err(PortError::new(ErrorCategory::TransientInfra, "down"));
            }
            self.holders.lock().unwrap().remove(&holder);
            Ok(())
        })
    }

    fn replace_holds(
        &self,
        prefix: String,
        holds: Vec<(String, MarketId)>,
    ) -> BoxFuture<'_, Result<Vec<String>, PortError>> {
        Box::pin(async move {
            let mut map = self.holders.lock().unwrap();
            map.retain(|k, _| !k.starts_with(&prefix));
            let mut skipped = Vec::new();
            for (k, m) in holds {
                if valid(m) {
                    map.insert(k, m);
                } else {
                    skipped.push(k);
                }
            }
            Ok(skipped)
        })
    }
}

/// Market-data state for monitoring tests; holder counts come from the fake demand.
pub struct FakeInputs {
    pub demand: Arc<FakeDemand>,
    pub markets: Mutex<Vec<kernel::DemandedMarket>>,
}

impl kernel::MarketInputs for FakeInputs {
    fn demanded(&self) -> BoxFuture<'_, Result<Vec<kernel::DemandedMarket>, PortError>> {
        let m = self.markets.lock().unwrap().clone();
        Box::pin(async move { Ok(m) })
    }
}

impl kernel::DemandAudit for FakeInputs {
    fn holder_counts(
        &self,
        prefix: String,
    ) -> BoxFuture<'_, Result<Vec<(MarketId, u64)>, PortError>> {
        let mut counts: BTreeMap<MarketId, u64> = BTreeMap::new();
        for (k, m) in self.demand.holders() {
            if k.starts_with(&prefix) {
                *counts.entry(m).or_default() += 1;
            }
        }
        Box::pin(async move { Ok(counts.into_iter().collect()) })
    }
}

pub struct FakeCatalog;

impl CatalogLookup for FakeCatalog {
    fn items(&self, _p: &str, _l: u8) -> BoxFuture<'_, Result<Vec<ItemHit>, PortError>> {
        Box::pin(async {
            Ok(vec![ItemHit {
                type_id: TypeId::new(TRITANIUM),
                name: "Tritanium".into(),
            }])
        })
    }
    fn regions(&self, _p: &str, _l: u8) -> BoxFuture<'_, Result<Vec<RegionHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn stations(
        &self,
        _p: &str,
        _r: Option<RegionId>,
        _l: u8,
    ) -> BoxFuture<'_, Result<Vec<StationHit>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
    fn item_name(&self, type_id: TypeId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        let name = match type_id.get() {
            TRITANIUM => Some("Tritanium".to_owned()),
            25 => Some("Corpse Male".to_owned()),
            _ => None,
        };
        Box::pin(async move { Ok(name) })
    }
    fn region_name(&self, region: RegionId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        let name =
            (region.get() == FORGE || region.get() == 10_000_043).then(|| "The Forge".to_owned());
        Box::pin(async move { Ok(name) })
    }
    fn station(&self, station_id: u64) -> BoxFuture<'_, Result<Option<StationHit>, PortError>> {
        let hit = (station_id == JITA).then(|| StationHit {
            station_id,
            name: "Jita IV - Moon 4".into(),
            region_id: RegionId::new(FORGE),
        });
        Box::pin(async move { Ok(hit) })
    }
}

/// Permission per user; unknown users are allowed.
#[derive(Default)]
pub struct FakePolicy(pub Mutex<HashMap<u64, NotificationPermission>>);

impl NotificationPolicy for FakePolicy {
    fn block(
        &self,
        user: DiscordUserId,
        _: kernel::DeliveryBlock,
        _: UnixMillis,
    ) -> BoxFuture<'_, Result<(), PortError>> {
        self.0
            .lock()
            .unwrap()
            .insert(user.get(), NotificationPermission::Blocked);
        Box::pin(async { Ok(()) })
    }
    fn permission(
        &self,
        user: DiscordUserId,
    ) -> BoxFuture<'_, Result<NotificationPermission, PortError>> {
        let p = self
            .0
            .lock()
            .unwrap()
            .get(&user.get())
            .copied()
            .unwrap_or(NotificationPermission::Allowed);
        Box::pin(async move { Ok(p) })
    }
}

pub struct AllowAll;

impl CommandAdmission for AllowAll {
    fn admit(&self, _user: DiscordUserId) -> bool {
        true
    }
}

pub struct Rig {
    pub t: TestDb,
    pub clock: Arc<ManualClock>,
    pub view: Arc<FakeView>,
    pub demand: Arc<FakeDemand>,
    pub policy: Arc<FakePolicy>,
    pub service: AlertService,
    pub evaluator: Evaluator,
    pub sync: Arc<DemandSync>,
}

pub fn settings() -> AlertSettings {
    AlertSettings {
        cooldown: Duration::from_secs(1800),
        max_alerts_per_user: 3,
        periods_days: vec![7, 14, 30, 90],
        default_region: RegionId::new(FORGE),
    }
}

pub async fn rig() -> Rig {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(START)));
    let view = Arc::new(FakeView::default());
    let demand = Arc::new(FakeDemand::default());
    let policy = Arc::new(FakePolicy::default());
    let sync = Arc::new(DemandSync::new(t.db.clone(), demand.clone()));
    let service = AlertService::new(
        t.db.clone(),
        crate::AlertPorts {
            demand: sync.clone(),
            catalog: Arc::new(FakeCatalog),
            view: view.clone(),
            admission: Arc::new(AllowAll),
            policy: policy.clone(),
        },
        clock.clone(),
        settings(),
    );
    let evaluator = Evaluator::new(
        t.db.clone(),
        view.clone(),
        policy.clone(),
        sync.clone(),
        clock.clone(),
    );
    Rig {
        t,
        clock,
        view,
        demand,
        policy,
        service,
        evaluator,
        sync,
    }
}

pub fn ctx(clock: Arc<ManualClock>) -> JobContext {
    JobContext {
        job_id: Uuid::new_v4(),
        correlation_id: Uuid::new_v4(),
        attempt: 1,
        idempotency_key: "k".into(),
        clock,
        cancel: CancellationToken::new(),
    }
}

pub fn user(n: u64) -> DiscordUserId {
    DiscordUserId::new(n)
}
