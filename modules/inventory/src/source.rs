//! The asset sync source (feature `assets`): fetches a character's assets through the grant's
//! access token, resolves and groups them, and publishes the groups as one snapshot.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, FeatureSpec, PortError, StagedSync, SyncError, SyncReport, SyncRun,
    SyncSource, SyncSourceSpec, TypeCategories, TypeId, UnixMillis, WorkspaceId,
};
use platform_eve::{AssetLocationType, EsiClient, EsiError};
use secrecy::SecretString;

use crate::{
    group, resolve_counted_with, AssetRow, InventoryStore, LocationKind, SnapshotCommit, StockGroup,
};

pub const ASSETS_FEATURE: &str = "assets";
pub const ASSETS_SCOPE: &str = "esi-assets.read_assets.v1";
const SOURCE: &str = "assets";
/// ESI caches character assets for an hour.
const INTERVAL: Duration = Duration::from_secs(3_600);
/// Wait used when ESI limits us without saying for how long.
const DEFAULT_RETRY: Duration = Duration::from_secs(60);

/// One complete read of a character's assets, without ESI types.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FetchedAssets {
    pub rows: Vec<AssetRow>,
    pub observed_at: Option<UnixMillis>,
    /// When ESI's cache for this list ends.
    pub expires: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

/// Where assets come from. The ESI adapter is [`EsiAssetsApi`]; tests use fakes.
pub trait AssetsApi: Send + Sync {
    fn character_assets<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<FetchedAssets, SyncError>>;
}

/// Reads assets through the shared ESI client, so the rate budget is shared with market data.
pub struct EsiAssetsApi {
    esi: Arc<EsiClient>,
}

impl EsiAssetsApi {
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

fn location_kind(kind: AssetLocationType) -> LocationKind {
    match kind {
        AssetLocationType::Station => LocationKind::Station,
        AssetLocationType::SolarSystem => LocationKind::SolarSystem,
        AssetLocationType::Item => LocationKind::Item,
        AssetLocationType::Other => LocationKind::Other,
    }
}

impl AssetsApi for EsiAssetsApi {
    fn character_assets<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<FetchedAssets, SyncError>> {
        Box::pin(async move {
            let fetch = self
                .esi
                .character_assets(character, token)
                .await
                .map_err(sync_error)?;
            Ok(FetchedAssets {
                rows: fetch
                    .assets
                    .into_iter()
                    .map(|a| AssetRow {
                        item_id: a.item_id,
                        type_id: a.type_id,
                        quantity: a.quantity,
                        location_id: a.location_id,
                        location_kind: location_kind(a.location_type),
                        flag: a.location_flag,
                        singleton: a.is_singleton,
                    })
                    .collect(),
                observed_at: fetch.observed_at,
                expires: fetch.expires,
                skipped_invalid: fetch.skipped_invalid,
            })
        })
    }
}

/// What `run` hands to `commit`: grouped, validated, not yet published.
struct StagedAssets {
    groups: Vec<StockGroup>,
    observed_at: Option<UnixMillis>,
    expires: Option<UnixMillis>,
    skipped_invalid: u32,
}

/// The grants runner's view of inventory: registered once, run per grant.
pub struct AssetsSource {
    api: Arc<dyn AssetsApi>,
    store: InventoryStore,
    clock: Arc<dyn Clock>,
    categories: Arc<dyn TypeCategories>,
}

impl AssetsSource {
    #[must_use]
    pub fn new(
        api: Arc<dyn AssetsApi>,
        store: InventoryStore,
        clock: Arc<dyn Clock>,
        categories: Arc<dyn TypeCategories>,
    ) -> Self {
        Self {
            api,
            store,
            clock,
            categories,
        }
    }

    #[must_use]
    pub const fn spec_const() -> SyncSourceSpec {
        SyncSourceSpec {
            source: SOURCE,
            feature: FeatureSpec {
                id: ASSETS_FEATURE,
                scopes: &[ASSETS_SCOPE],
            },
            interval: INTERVAL,
        }
    }
}

impl SyncSource for AssetsSource {
    fn spec(&self) -> SyncSourceSpec {
        Self::spec_const()
    }

    fn run<'a>(&'a self, run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            let fetched = self
                .api
                .character_assets(run.character, &run.access.token)
                .await?;
            // One lookup for every distinct type, so a sync costs a single query. A failure ends
            // the run as transient: publishing without categories would silently turn every
            // loose module and blueprint into "not counted" until the next sync.
            let mut type_ids: Vec<TypeId> = fetched.rows.iter().map(|r| r.type_id).collect();
            type_ids.sort_unstable();
            type_ids.dedup();
            let categories = self
                .categories
                .categories(&type_ids)
                .await
                .map_err(|e| SyncError::Transient(e.to_string()))?;
            let (resolved, stats) = resolve_counted_with(&fetched.rows, &categories);
            tracing::info!(
                assets = fetched.rows.len(),
                structure_roots = stats.structure_roots,
                missing_parent = stats.missing_parent,
                unknown_flag = stats.unknown_flag,
                missing_parent_flags = ?stats.missing_parent_flags,
                unknown_flags = ?stats.unknown_flags,
                "asset chains resolved"
            );
            let groups = group(&resolved);
            Ok(StagedSync(Box::new(StagedAssets {
                groups,
                observed_at: fetched.observed_at,
                expires: fetched.expires,
                skipped_invalid: fetched.skipped_invalid,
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
                .downcast::<StagedAssets>()
                .map_err(|_| SyncError::Permanent("unexpected staged result".into()))?;
            let now = self.clock.now();
            self.store
                .commit_snapshot(&SnapshotCommit {
                    workspace: run.workspace.clone(),
                    character: run.character,
                    observed_at: staged.observed_at,
                    now,
                    skipped_invalid: staged.skipped_invalid,
                    groups: staged.groups,
                })
                .await
                .map_err(|e| SyncError::Transient(e.to_string()))?;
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
        AccessToken, EveCharacterId, GrantGeneration, GrantId, ManualClock, SyncError, SyncRun,
        SyncSource, TypeId, UnixMillis,
    };
    use platform_eve::{EsiClient, EsiConfig};
    use secrecy::SecretString;
    use url::Url;
    use wiremock::matchers::{method, path, query_param};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    use super::*;
    use crate::testkit::{character, test_db, ws, FakeCategories, CHARACTER, JITA, WS};
    use crate::{AssetRow, InventoryStore, LocationKind};

    const LM: &str = "Tue, 15 Dec 2026 14:34:22 GMT";

    struct FakeApi {
        result: Mutex<Option<Result<FetchedAssets, SyncError>>>,
    }

    impl AssetsApi for FakeApi {
        fn character_assets<'a>(
            &'a self,
            _c: EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<FetchedAssets, SyncError>> {
            Box::pin(async move {
                self.result
                    .lock()
                    .unwrap()
                    .take()
                    .unwrap_or(Err(SyncError::Permanent("no result set".into())))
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

    fn asset(item: u64, location: u64, kind: LocationKind, flag: &str, qty: u64) -> AssetRow {
        AssetRow {
            item_id: item,
            type_id: TypeId::new(34),
            quantity: qty,
            location_id: location,
            location_kind: kind,
            flag: flag.to_owned(),
            singleton: false,
        }
    }

    fn fetched(rows: Vec<AssetRow>) -> FetchedAssets {
        FetchedAssets {
            rows,
            observed_at: Some(UnixMillis(900_000)),
            expires: Some(UnixMillis(1_000_000 + 1_800_000)),
            skipped_invalid: 2,
        }
    }

    async fn source_with(
        result: Result<FetchedAssets, SyncError>,
    ) -> (crate::testkit::TestDb, InventoryStore, AssetsSource) {
        source_with_categories(result, FakeCategories::default()).await
    }

    async fn source_with_categories(
        result: Result<FetchedAssets, SyncError>,
        categories: FakeCategories,
    ) -> (crate::testkit::TestDb, InventoryStore, AssetsSource) {
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        let api = Arc::new(FakeApi {
            result: Mutex::new(Some(result)),
        });
        let clock = Arc::new(ManualClock::new(UnixMillis(1_000_000)));
        let source = AssetsSource::new(api, store.clone(), clock, Arc::new(categories));
        (t, store, source)
    }

    #[test]
    fn spec_asks_only_for_the_assets_scope() {
        let spec = AssetsSource::spec_const();
        assert_eq!(spec.source, "assets");
        assert_eq!(spec.feature.id, "assets");
        assert_eq!(spec.feature.scopes, &["esi-assets.read_assets.v1"]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn run_stages_and_commit_publishes_groups() {
        let rows = vec![
            asset(1, JITA, LocationKind::Station, "Hangar", 10),
            asset(2, JITA, LocationKind::Station, "Cargo", 4),
        ];
        let (_t, store, source) = source_with(Ok(fetched(rows))).await;
        let run = run_for(1);
        let staged = source.run(&run).await.unwrap();
        // Staging writes nothing.
        assert!(store
            .current_groups(&ws(WS), character())
            .await
            .unwrap()
            .is_empty());
        let report = source.commit(&run, staged).await.unwrap();
        let groups = store.current_groups(&ws(WS), character()).await.unwrap();
        assert_eq!((groups[0].eligible, groups[0].hold), (10, 4));
        let meta = store
            .current_meta(&ws(WS), character())
            .await
            .unwrap()
            .unwrap();
        assert_eq!(meta.skipped_invalid, 2);
        assert_eq!(meta.observed_at, Some(UnixMillis(900_000)));
        // ESI's cache expiry becomes the next eligible time.
        assert_eq!(report.next_eligible_in, Some(Duration::from_secs(1_800)));
    }

    fn singleton(mut row: AssetRow, type_id: u32) -> AssetRow {
        row.type_id = TypeId::new(type_id);
        row.singleton = true;
        row
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn loose_modules_and_blueprints_count_while_ships_stay_assembled() {
        let rows = vec![
            singleton(asset(1, JITA, LocationKind::Station, "Hangar", 1), 100),
            singleton(asset(2, JITA, LocationKind::Station, "Hangar", 1), 200),
            singleton(asset(3, JITA, LocationKind::Station, "Hangar", 1), 300),
        ];
        // 100 is a module, 200 a blueprint, 300 a ship.
        let categories = FakeCategories::of(&[(100, 7), (200, 9), (300, 6)]);
        let (_t, store, source) = source_with_categories(Ok(fetched(rows)), categories).await;
        let run = run_for(1);
        let staged = source.run(&run).await.unwrap();
        source.commit(&run, staged).await.unwrap();
        let groups = store.current_groups(&ws(WS), character()).await.unwrap();
        let by_type = |t: u32| {
            groups
                .iter()
                .find(|g| g.type_id == TypeId::new(t))
                .map(|g| (g.eligible, g.assembled))
        };
        assert_eq!(by_type(100), Some((1, 0)));
        assert_eq!(by_type(200), Some((1, 0)));
        assert_eq!(by_type(300), Some((0, 1)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failing_category_lookup_is_transient_and_publishes_nothing() {
        let rows = vec![singleton(
            asset(1, JITA, LocationKind::Station, "Hangar", 1),
            100,
        )];
        let categories = FakeCategories {
            failing: true,
            ..FakeCategories::default()
        };
        let (_t, store, source) = source_with_categories(Ok(fetched(rows)), categories).await;
        let err = source.run(&run_for(1)).await.unwrap_err();
        assert!(matches!(err, SyncError::Transient(_)), "{err:?}");
        assert!(store
            .current_groups(&ws(WS), character())
            .await
            .unwrap()
            .is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn expired_cache_header_means_no_hint() {
        let mut f = fetched(vec![asset(1, JITA, LocationKind::Station, "Hangar", 1)]);
        f.expires = Some(UnixMillis(5));
        let (_t, _store, source) = source_with(Ok(f)).await;
        let run = run_for(1);
        let staged = source.run(&run).await.unwrap();
        assert_eq!(
            source.commit(&run, staged).await.unwrap().next_eligible_in,
            None
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn purge_removes_the_snapshots() {
        let (_t, store, source) = source_with(Ok(fetched(vec![asset(
            1,
            JITA,
            LocationKind::Station,
            "Hangar",
            1,
        )])))
        .await;
        let run = run_for(1);
        let staged = source.run(&run).await.unwrap();
        source.commit(&run, staged).await.unwrap();
        source.purge(&ws(WS), character()).await.unwrap();
        assert!(store
            .current_groups(&ws(WS), character())
            .await
            .unwrap()
            .is_empty());
    }

    fn esi(server: &MockServer) -> Arc<EsiAssetsApi> {
        let client = EsiClient::new(
            EsiConfig {
                base_url: Url::parse(&server.uri()).unwrap(),
                user_agent: "test".into(),
                compatibility_date: "2026-12-01".into(),
                timeout: Duration::from_secs(5),
                token_reserve: 0,
                max_body_bytes: 1 << 20,
            },
            Arc::new(ManualClock::new(UnixMillis(1_000_000))),
        )
        .unwrap();
        Arc::new(EsiAssetsApi::new(Arc::new(client)))
    }

    fn page(n: u32, pages: u32, body: &str) -> Mock {
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/assets")))
            .and(query_param("page", n.to_string()))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", pages.to_string().as_str())
                    .insert_header("last-modified", LM)
                    .set_body_string(body),
            )
    }

    const ROW: &str = r#"{"item_id":1,"type_id":34,"quantity":5,"location_id":60003760,"location_type":"station","location_flag":"Hangar","is_singleton":false}"#;

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn partial_sync_keeps_previous_complete_snapshot() {
        let server = MockServer::start().await;
        page(1, 2, &format!("[{ROW}]")).mount(&server).await;
        Mock::given(method("GET"))
            .and(query_param("page", "2"))
            .respond_with(ResponseTemplate::new(503))
            .mount(&server)
            .await;
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        // A previous complete snapshot exists.
        store
            .commit_snapshot(&crate::SnapshotCommit {
                workspace: ws(WS),
                character: character(),
                observed_at: None,
                now: UnixMillis(1),
                skipped_invalid: 0,
                groups: vec![crate::testkit::group(JITA, 34, 77)],
            })
            .await
            .unwrap();
        let source = AssetsSource::new(
            esi(&server),
            store.clone(),
            Arc::new(ManualClock::new(UnixMillis(1_000_000))),
            Arc::new(FakeCategories::default()),
        );
        let err = source.run(&run_for(1)).await.unwrap_err();
        assert!(matches!(err, SyncError::Transient(_)), "{err:?}");
        let kept = store.current_groups(&ws(WS), character()).await.unwrap();
        assert_eq!(kept[0].eligible, 77);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn esi_errors_map_to_sync_errors() {
        for (status, retry, want) in [
            (403u16, None, SyncError::Unauthorized),
            (
                429,
                Some("90"),
                SyncError::RateLimited {
                    retry_after: Duration::from_secs(90),
                },
            ),
        ] {
            let server = MockServer::start().await;
            let mut response = ResponseTemplate::new(status);
            if let Some(secs) = retry {
                response = response.insert_header("retry-after", secs);
            }
            Mock::given(method("GET"))
                .respond_with(response)
                .mount(&server)
                .await;
            let t = test_db().await;
            let source = AssetsSource::new(
                esi(&server),
                InventoryStore::new(t.db.clone()),
                Arc::new(ManualClock::new(UnixMillis(1_000_000))),
                Arc::new(FakeCategories::default()),
            );
            assert_eq!(source.run(&run_for(1)).await.unwrap_err(), want);
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn esi_rows_are_mapped_with_their_location_kind() {
        let server = MockServer::start().await;
        page(1, 1, &format!("[{ROW}]")).mount(&server).await;
        let t = test_db().await;
        let store = InventoryStore::new(t.db.clone());
        let source = AssetsSource::new(
            esi(&server),
            store.clone(),
            Arc::new(ManualClock::new(UnixMillis(1_000_000))),
            Arc::new(FakeCategories::default()),
        );
        let run = run_for(1);
        let staged = source.run(&run).await.unwrap();
        source.commit(&run, staged).await.unwrap();
        let groups = store.current_groups(&ws(WS), character()).await.unwrap();
        assert_eq!(groups[0].root_kind, crate::RootKind::Station);
        assert_eq!(groups[0].eligible, 5);
    }
}
