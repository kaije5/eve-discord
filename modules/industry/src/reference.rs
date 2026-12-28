//! Keeps the shared reference data current (ADR 0038): the SDE recipe snapshot (daily check, a
//! download only when the table's version changed) and CCP's public cost indices and adjusted
//! prices (hourly, one pair of requests for everyone). A run that cannot read everything it needs
//! replaces nothing, and an empty answer never wipes what is stored.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{Clock, ErrorCategory, IndustryError, PortError};
use platform_eve::{
    EsiClient, EsiError, PricesFetch, SdeBlueprints, SdeClient, SdeError, SystemsFetch,
};

use crate::IndustryStore;

fn store_error(error: IndustryError) -> PortError {
    PortError::new(ErrorCategory::TransientInfra, error.to_string())
}

fn sde_error(error: &SdeError) -> PortError {
    let category = match error {
        SdeError::Http(_) | SdeError::Gzip => ErrorCategory::TransientInfra,
        SdeError::Status(code) if *code >= 500 || *code == 429 => ErrorCategory::TransientInfra,
        SdeError::Status(_) | SdeError::TooLarge => ErrorCategory::PermanentInfra,
        SdeError::Parse { .. } | SdeError::Missing(_) => ErrorCategory::UpstreamProtocol,
    };
    PortError::new(category, error.to_string())
}

fn esi_error(error: &EsiError) -> PortError {
    let category = match error {
        EsiError::RateLimited { .. }
        | EsiError::Throttled { .. }
        | EsiError::Server(_)
        | EsiError::Timeout
        | EsiError::Transport
        | EsiError::Inconsistent(_) => ErrorCategory::TransientInfra,
        EsiError::Client(_) | EsiError::TooLarge | EsiError::Unauthorized(_) => {
            ErrorCategory::PermanentInfra
        }
        EsiError::Protocol(_) => ErrorCategory::UpstreamProtocol,
    };
    PortError::new(category, error.to_string())
}

/// Where SDE recipes come from. The adapter is [`SdeRecipeFeed`]; tests use fakes.
pub trait RecipeFeed: Send + Sync {
    /// Release id and `blueprints` table version; `None` when the release has no such table.
    fn version(&self) -> BoxFuture<'_, Result<Option<(String, String)>, PortError>>;
    fn fetch(&self) -> BoxFuture<'_, Result<SdeBlueprints, PortError>>;
}

pub struct SdeRecipeFeed {
    client: SdeClient,
}

impl SdeRecipeFeed {
    #[must_use]
    pub fn new(client: SdeClient) -> Self {
        Self { client }
    }
}

impl RecipeFeed for SdeRecipeFeed {
    fn version(&self) -> BoxFuture<'_, Result<Option<(String, String)>, PortError>> {
        Box::pin(async move {
            self.client
                .blueprints_version()
                .await
                .map_err(|e| sde_error(&e))
        })
    }

    fn fetch(&self) -> BoxFuture<'_, Result<SdeBlueprints, PortError>> {
        Box::pin(async move {
            self.client
                .fetch_blueprints()
                .await
                .map_err(|e| sde_error(&e))
        })
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RecipeOutcome {
    /// The stored table version is already the current one: nothing was downloaded.
    Unchanged,
    /// The release has no `blueprints` table: the stored snapshot stays.
    NotInRelease,
    Loaded {
        recipes: usize,
    },
}

/// The daily check that keeps the recipe snapshot current.
pub struct RecipeSync {
    feed: Arc<dyn RecipeFeed>,
    store: IndustryStore,
    clock: Arc<dyn Clock>,
}

impl RecipeSync {
    #[must_use]
    pub fn new(feed: Arc<dyn RecipeFeed>, store: IndustryStore, clock: Arc<dyn Clock>) -> Self {
        Self { feed, store, clock }
    }

    pub async fn run_once(&self) -> Result<RecipeOutcome, PortError> {
        let Some((_, version)) = self.feed.version().await? else {
            return Ok(RecipeOutcome::NotInRelease);
        };
        let stored = self.store.sde_state().await.map_err(store_error)?;
        if stored.is_some_and(|s| s.table_version == version) {
            self.store
                .confirm_sde_version(&version, self.clock.now())
                .await
                .map_err(store_error)?;
            return Ok(RecipeOutcome::Unchanged);
        }
        let fetched = self.feed.fetch().await?;
        if fetched.recipes.is_empty() {
            // A release that lost every recipe is a broken download, not a real change.
            return Err(PortError::new(
                ErrorCategory::UpstreamProtocol,
                "the SDE blueprints table has no usable recipe",
            ));
        }
        self.store
            .replace_sde_recipes(
                &fetched.release_id,
                &fetched.table_version,
                &fetched.recipes,
                self.clock.now(),
            )
            .await
            .map_err(store_error)?;
        Ok(RecipeOutcome::Loaded {
            recipes: fetched.recipes.len(),
        })
    }
}

/// Where the public cost data comes from. The adapter is [`EsiCostFeed`].
pub trait CostFeed: Send + Sync {
    fn systems(&self) -> BoxFuture<'_, Result<SystemsFetch, PortError>>;
    fn prices(&self) -> BoxFuture<'_, Result<PricesFetch, PortError>>;
}

pub struct EsiCostFeed {
    esi: Arc<EsiClient>,
}

impl EsiCostFeed {
    #[must_use]
    pub fn new(esi: Arc<EsiClient>) -> Self {
        Self { esi }
    }
}

impl CostFeed for EsiCostFeed {
    fn systems(&self) -> BoxFuture<'_, Result<SystemsFetch, PortError>> {
        Box::pin(async move { self.esi.industry_systems().await.map_err(|e| esi_error(&e)) })
    }

    fn prices(&self) -> BoxFuture<'_, Result<PricesFetch, PortError>> {
        Box::pin(async move { self.esi.market_prices().await.map_err(|e| esi_error(&e)) })
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CostOutcome {
    pub systems: usize,
    pub prices: usize,
    /// Rows ESI sent that were not usable.
    pub skipped: u32,
}

/// The hourly refresh of cost indices and adjusted prices.
pub struct CostRefresh {
    feed: Arc<dyn CostFeed>,
    store: IndustryStore,
    clock: Arc<dyn Clock>,
}

impl CostRefresh {
    #[must_use]
    pub fn new(feed: Arc<dyn CostFeed>, store: IndustryStore, clock: Arc<dyn Clock>) -> Self {
        Self { feed, store, clock }
    }

    pub async fn run_once(&self) -> Result<CostOutcome, PortError> {
        let systems = self.feed.systems().await?;
        let prices = self.feed.prices().await?;
        if systems.systems.is_empty() || prices.prices.is_empty() {
            return Err(PortError::new(
                ErrorCategory::UpstreamProtocol,
                "ESI sent an empty cost index or price list",
            ));
        }
        self.store
            .replace_cost_data(
                &systems.systems,
                &prices.prices,
                systems.observed_at,
                prices.observed_at,
                self.clock.now(),
            )
            .await
            .map_err(store_error)?;
        Ok(CostOutcome {
            systems: systems.systems.len(),
            prices: prices.prices.len(),
            skipped: systems
                .skipped_invalid
                .saturating_add(prices.skipped_invalid),
        })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::{AtomicU32, Ordering};
    use std::sync::{Arc, Mutex};
    use std::time::Duration;

    use futures_util::future::BoxFuture;
    use kernel::{ErrorCategory, ManualClock, PortError, TypeId, UnixMillis};
    use platform_eve::{
        EsiCostIndex, EsiPrice, PricesFetch, SdeBlueprints, SdeRecipe, SystemsFetch,
    };

    use super::*;
    use crate::testkit::*;
    use crate::IndustryStore;

    fn recipe(blueprint: u32) -> SdeRecipe {
        SdeRecipe {
            blueprint_type_id: TypeId::new(blueprint),
            product_type_id: TypeId::new(blueprint - 1),
            product_per_run: 1,
            time_seconds: 60,
            materials: vec![(TypeId::new(34), 5)],
        }
    }

    struct FakeRecipes {
        version: Mutex<Result<Option<(String, String)>, PortError>>,
        fetched: Mutex<Result<SdeBlueprints, PortError>>,
        fetches: AtomicU32,
    }

    impl FakeRecipes {
        fn new(release: &str, version: &str, recipes: Vec<SdeRecipe>) -> Arc<Self> {
            Arc::new(Self {
                version: Mutex::new(Ok(Some((release.into(), version.into())))),
                fetched: Mutex::new(Ok(SdeBlueprints {
                    release_id: release.into(),
                    table_version: version.into(),
                    recipes,
                    skipped: 0,
                })),
                fetches: AtomicU32::new(0),
            })
        }
    }

    impl RecipeFeed for FakeRecipes {
        fn version(&self) -> BoxFuture<'_, Result<Option<(String, String)>, PortError>> {
            Box::pin(async move { self.version.lock().unwrap().clone() })
        }
        fn fetch(&self) -> BoxFuture<'_, Result<SdeBlueprints, PortError>> {
            self.fetches.fetch_add(1, Ordering::SeqCst);
            Box::pin(async move { self.fetched.lock().unwrap().clone() })
        }
    }

    struct FakeCost {
        systems: Mutex<Result<SystemsFetch, PortError>>,
        prices: Mutex<Result<PricesFetch, PortError>>,
    }

    impl FakeCost {
        fn ok() -> Arc<Self> {
            Arc::new(Self {
                systems: Mutex::new(Ok(SystemsFetch {
                    systems: vec![EsiCostIndex {
                        system_id: 30_000_142,
                        manufacturing_ppb: 35_700_000,
                    }],
                    observed_at: Some(UnixMillis(5)),
                    expires: None,
                    skipped_invalid: 0,
                })),
                prices: Mutex::new(Ok(PricesFetch {
                    prices: vec![EsiPrice {
                        type_id: TypeId::new(34),
                        adjusted_hundredths: Some(525),
                    }],
                    observed_at: Some(UnixMillis(6)),
                    expires: None,
                    skipped_invalid: 0,
                })),
            })
        }
    }

    impl CostFeed for FakeCost {
        fn systems(&self) -> BoxFuture<'_, Result<SystemsFetch, PortError>> {
            Box::pin(async move { self.systems.lock().unwrap().clone() })
        }
        fn prices(&self) -> BoxFuture<'_, Result<PricesFetch, PortError>> {
            Box::pin(async move { self.prices.lock().unwrap().clone() })
        }
    }

    fn transient() -> PortError {
        PortError::new(ErrorCategory::TransientInfra, "down")
    }

    async fn store() -> (TestDb, IndustryStore, Arc<ManualClock>) {
        let t = test_db().await;
        let s = IndustryStore::new(t.db.clone());
        (t, s, Arc::new(ManualClock::new(UnixMillis(1_000))))
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_new_table_version_is_downloaded_and_stored() {
        let (_t, store, clock) = store().await;
        let feed = FakeRecipes::new("R1", "v1", vec![recipe(682)]);
        let sync = RecipeSync::new(feed.clone(), store.clone(), clock);
        assert_eq!(
            sync.run_once().await.unwrap(),
            RecipeOutcome::Loaded { recipes: 1 }
        );
        assert!(store.sde_recipe(TypeId::new(682)).await.unwrap().is_some());
        assert_eq!(feed.fetches.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_unchanged_version_downloads_nothing() {
        let (_t, store, clock) = store().await;
        let feed = FakeRecipes::new("R1", "v1", vec![recipe(682)]);
        let sync = RecipeSync::new(feed.clone(), store, clock);
        sync.run_once().await.unwrap();
        assert_eq!(sync.run_once().await.unwrap(), RecipeOutcome::Unchanged);
        assert_eq!(feed.fetches.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_daily_check_of_an_unchanged_version_keeps_the_recipes_fresh() {
        let (_t, store, clock) = store().await;
        let feed = FakeRecipes::new("R1", "v1", vec![recipe(682)]);
        let sync = RecipeSync::new(feed, store.clone(), clock.clone());
        sync.run_once().await.unwrap();
        clock.advance(Duration::from_secs(5 * 24 * 3600));
        assert_eq!(sync.run_once().await.unwrap(), RecipeOutcome::Unchanged);
        let state = store.sde_state().await.unwrap().unwrap();
        assert_eq!(state.loaded_at, UnixMillis(1_000));
        assert_eq!(state.checked_at, clock.now());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_release_without_blueprints_does_not_count_as_a_check() {
        let (_t, store, clock) = store().await;
        let feed = FakeRecipes::new("R1", "v1", vec![recipe(682)]);
        let sync = RecipeSync::new(feed.clone(), store.clone(), clock.clone());
        sync.run_once().await.unwrap();
        clock.advance(Duration::from_secs(24 * 3600));
        *feed.version.lock().unwrap() = Ok(None);
        sync.run_once().await.unwrap();
        assert_eq!(
            store.sde_state().await.unwrap().unwrap().checked_at,
            UnixMillis(1_000)
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_release_without_blueprints_keeps_the_old_snapshot() {
        let (_t, store, clock) = store().await;
        let feed = FakeRecipes::new("R1", "v1", vec![recipe(682)]);
        let sync = RecipeSync::new(feed.clone(), store.clone(), clock);
        sync.run_once().await.unwrap();
        *feed.version.lock().unwrap() = Ok(None);
        assert_eq!(sync.run_once().await.unwrap(), RecipeOutcome::NotInRelease);
        assert!(store.sde_recipe(TypeId::new(682)).await.unwrap().is_some());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_empty_table_never_wipes_the_snapshot() {
        let (_t, store, clock) = store().await;
        let feed = FakeRecipes::new("R1", "v1", vec![recipe(682)]);
        let sync = RecipeSync::new(feed.clone(), store.clone(), clock);
        sync.run_once().await.unwrap();
        *feed.version.lock().unwrap() = Ok(Some(("R2".into(), "v2".into())));
        *feed.fetched.lock().unwrap() = Ok(SdeBlueprints {
            release_id: "R2".into(),
            table_version: "v2".into(),
            recipes: vec![],
            skipped: 0,
        });
        assert!(sync.run_once().await.is_err());
        assert!(store.sde_recipe(TypeId::new(682)).await.unwrap().is_some());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_download_keeps_the_snapshot_and_reports_the_error() {
        let (_t, store, clock) = store().await;
        let feed = FakeRecipes::new("R1", "v1", vec![recipe(682)]);
        let sync = RecipeSync::new(feed.clone(), store.clone(), clock);
        sync.run_once().await.unwrap();
        *feed.version.lock().unwrap() = Ok(Some(("R2".into(), "v2".into())));
        *feed.fetched.lock().unwrap() = Err(transient());
        let err = sync.run_once().await.unwrap_err();
        assert_eq!(err.category, ErrorCategory::TransientInfra);
        assert!(store.sde_recipe(TypeId::new(682)).await.unwrap().is_some());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn cost_data_is_stored_from_both_lists() {
        let (_t, store, clock) = store().await;
        let refresh = CostRefresh::new(FakeCost::ok(), store.clone(), clock);
        let outcome = refresh.run_once().await.unwrap();
        assert_eq!((outcome.systems, outcome.prices), (1, 1));
        assert_eq!(
            store.cost_index(30_000_142).await.unwrap(),
            Some(35_700_000)
        );
        let state = store.cost_state().await.unwrap().unwrap();
        assert_eq!(state.indices_observed_at, Some(UnixMillis(5)));
        assert_eq!(state.prices_observed_at, Some(UnixMillis(6)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn one_failed_list_replaces_nothing() {
        let (_t, store, clock) = store().await;
        let feed = FakeCost::ok();
        CostRefresh::new(feed.clone(), store.clone(), clock.clone())
            .run_once()
            .await
            .unwrap();
        *feed.prices.lock().unwrap() = Err(transient());
        *feed.systems.lock().unwrap() = Ok(SystemsFetch {
            systems: vec![EsiCostIndex {
                system_id: 1,
                manufacturing_ppb: 1,
            }],
            observed_at: None,
            expires: None,
            skipped_invalid: 0,
        });
        assert!(CostRefresh::new(feed, store.clone(), clock)
            .run_once()
            .await
            .is_err());
        assert_eq!(
            store.cost_index(30_000_142).await.unwrap(),
            Some(35_700_000)
        );
        assert_eq!(store.cost_index(1).await.unwrap(), None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn an_empty_list_never_wipes_stored_cost_data() {
        let (_t, store, clock) = store().await;
        let feed = FakeCost::ok();
        CostRefresh::new(feed.clone(), store.clone(), clock.clone())
            .run_once()
            .await
            .unwrap();
        *feed.systems.lock().unwrap() = Ok(SystemsFetch {
            systems: vec![],
            observed_at: None,
            expires: None,
            skipped_invalid: 0,
        });
        assert!(CostRefresh::new(feed, store.clone(), clock)
            .run_once()
            .await
            .is_err());
        assert_eq!(
            store.cost_index(30_000_142).await.unwrap(),
            Some(35_700_000)
        );
    }
}
