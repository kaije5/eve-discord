//! The colonies sync source (feature `colonies`): reads a character's colonies and layouts through
//! the grant's access token and publishes them as one complete replacement. GET only: the scope's
//! name says "manage", but nothing here changes a colony.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, FeatureSpec, PortError, StagedSync, SyncError, SyncReport, SyncRun,
    SyncSource, SyncSourceSpec, UnixMillis, WorkspaceId,
};
use platform_eve::{EsiClient, EsiError, EsiLayout};
use secrecy::SecretString;

use crate::model::{Extractor, Layout, Pin, Role, Route};
use crate::ColoniesStore;

pub const COLONIES_FEATURE: &str = "colonies";
pub const COLONIES_SCOPE: &str = "esi-planets.manage_planets.v1";
const SOURCE: &str = "colonies";
/// ESI caches colony data for about ten minutes; extractor expiry is read often enough that a
/// reminder is based on a recent layout without hammering ESI.
const INTERVAL: Duration = Duration::from_secs(900);
/// Wait used when ESI limits us without saying for how long.
const DEFAULT_RETRY: Duration = Duration::from_secs(60);

/// One complete read of a character's colonies, without ESI types.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FetchedColonies {
    pub layouts: Vec<Layout>,
    pub expires: Option<UnixMillis>,
}

/// Where colonies come from. The ESI adapter is [`EsiColoniesApi`]; tests use fakes.
pub trait ColoniesApi: Send + Sync {
    fn character_colonies<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<FetchedColonies, SyncError>>;
}

/// Reads colonies through the shared ESI client, so the rate budget is shared with everything else.
pub struct EsiColoniesApi {
    esi: Arc<EsiClient>,
}

impl EsiColoniesApi {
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

fn layout(character: EveCharacterId, l: EsiLayout) -> Layout {
    let extractor_of = |p: &platform_eve::EsiPin| {
        p.extractor.as_ref().map(|e| {
            Role::Extractor(Extractor {
                product: e.product_type,
                cycle_secs: e.cycle_secs,
                qty_per_cycle: e.qty_per_cycle,
                heads: e.heads,
                install: p.install_time,
                expiry: p.expiry_time,
            })
        })
    };
    Layout {
        character,
        planet_id: l.summary.planet_id,
        planet_type: l.summary.planet_type,
        solar_system_id: l.summary.solar_system_id,
        upgrade_level: l.summary.upgrade_level,
        last_update: l.summary.last_update,
        pins: l
            .pins
            .iter()
            .map(|p| Pin {
                pin_id: p.pin_id,
                type_id: p.type_id,
                role: extractor_of(p)
                    .or_else(|| {
                        p.factory_schematic
                            .map(|schematic_id| Role::Factory { schematic_id })
                    })
                    .unwrap_or(Role::Other),
                contents: p.contents.clone(),
            })
            .collect(),
        routes: l
            .routes
            .into_iter()
            .map(|r| Route {
                route_id: r.route_id,
                source: r.source,
                destination: r.destination,
                content_type: r.content_type,
                quantity: r.quantity,
            })
            .collect(),
    }
}

impl ColoniesApi for EsiColoniesApi {
    fn character_colonies<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<FetchedColonies, SyncError>> {
        Box::pin(async move {
            let fetch = self
                .esi
                .character_planets(character, token)
                .await
                .map_err(sync_error)?;
            Ok(FetchedColonies {
                layouts: fetch
                    .layouts
                    .into_iter()
                    .map(|l| layout(character, l))
                    .collect(),
                expires: fetch.expires,
            })
        })
    }
}

/// What `run` hands to `commit`: validated, not yet published.
struct Staged {
    fetched: FetchedColonies,
    observed_at: UnixMillis,
}

/// The grants runner's view of colonies: registered once, run per grant.
pub struct ColoniesSource {
    api: Arc<dyn ColoniesApi>,
    store: ColoniesStore,
    clock: Arc<dyn Clock>,
}

impl ColoniesSource {
    #[must_use]
    pub fn new(api: Arc<dyn ColoniesApi>, store: ColoniesStore, clock: Arc<dyn Clock>) -> Self {
        Self { api, store, clock }
    }

    #[must_use]
    pub const fn spec_const() -> SyncSourceSpec {
        SyncSourceSpec {
            source: SOURCE,
            feature: FeatureSpec {
                id: COLONIES_FEATURE,
                scopes: &[COLONIES_SCOPE],
            },
            interval: INTERVAL,
        }
    }
}

impl SyncSource for ColoniesSource {
    fn spec(&self) -> SyncSourceSpec {
        Self::spec_const()
    }

    fn run<'a>(&'a self, run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            let fetched = self
                .api
                .character_colonies(run.character, &run.access.token)
                .await?;
            Ok(StagedSync(Box::new(Staged {
                fetched,
                observed_at: self.clock.now(),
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
                .downcast::<Staged>()
                .map_err(|_| SyncError::Permanent("unexpected staged result".into()))?;
            let now = self.clock.now();
            self.store
                .commit_layouts(
                    &run.workspace,
                    run.character,
                    &staged.fetched.layouts,
                    staged.observed_at,
                    now,
                )
                .await
                .map_err(|e| SyncError::Transient(e.to_string()))?;
            let next_eligible_in = staged
                .fetched
                .expires
                .and_then(|at| u64::try_from(at.as_i64() - now.as_i64()).ok())
                .filter(|ms| *ms > 0)
                .map(Duration::from_millis);
            Ok(SyncReport { next_eligible_in })
        })
    }

    /// Removes layouts and reminders. Confirmed pickups stay: they are the pilot's own record.
    fn purge<'a>(
        &'a self,
        workspace: &'a WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            self.store
                .purge_character(workspace, character)
                .await
                .map_err(|e| PortError::new(kernel::ErrorCategory::TransientInfra, e.to_string()))
        })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Mutex;

    use kernel::{AccessToken, GrantGeneration, GrantId, ManualClock};

    use super::*;
    use crate::testkit::{at, character, layout as sample, test_db, ws, HOUR, NOW, PLANET, WS};

    struct FakeApi(Mutex<Option<Result<FetchedColonies, SyncError>>>);

    impl ColoniesApi for FakeApi {
        fn character_colonies<'a>(
            &'a self,
            _c: EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<FetchedColonies, SyncError>> {
            Box::pin(async move {
                self.0
                    .lock()
                    .unwrap()
                    .take()
                    .unwrap_or(Err(SyncError::Permanent("no result set".into())))
            })
        }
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

    fn source(
        t: &crate::testkit::TestDb,
        result: Result<FetchedColonies, SyncError>,
    ) -> ColoniesSource {
        ColoniesSource::new(
            Arc::new(FakeApi(Mutex::new(Some(result)))),
            ColoniesStore::new(t.db.clone()),
            Arc::new(ManualClock::new(NOW)),
        )
    }

    fn fetched(expiry: Option<UnixMillis>) -> FetchedColonies {
        FetchedColonies {
            layouts: vec![sample(PLANET, expiry)],
            expires: Some(at(600_000)),
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn run_stages_and_only_commit_publishes() {
        let t = test_db().await;
        let src = source(&t, Ok(fetched(Some(at(3 * HOUR)))));
        let staged = src.run(&run_for()).await.unwrap();
        assert!(ColoniesStore::new(t.db.clone())
            .layouts(&ws(WS))
            .await
            .unwrap()
            .is_empty());
        let report = src.commit(&run_for(), staged).await.unwrap();
        assert_eq!(report.next_eligible_in, Some(Duration::from_secs(600)));
        let stored = ColoniesStore::new(t.db.clone())
            .layouts(&ws(WS))
            .await
            .unwrap();
        assert_eq!(stored.len(), 1);
        assert_eq!(stored[0].observed_at, NOW);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_read_keeps_the_previous_layout() {
        let t = test_db().await;
        let first = source(&t, Ok(fetched(Some(at(3 * HOUR)))));
        let staged = first.run(&run_for()).await.unwrap();
        first.commit(&run_for(), staged).await.unwrap();
        let failing = source(&t, Err(SyncError::Unauthorized));
        assert_eq!(
            failing.run(&run_for()).await.unwrap_err(),
            SyncError::Unauthorized
        );
        let stored = ColoniesStore::new(t.db.clone())
            .layouts(&ws(WS))
            .await
            .unwrap();
        assert_eq!(stored.len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn replaying_a_sync_changes_nothing_but_the_observation_time() {
        let t = test_db().await;
        for _ in 0..2 {
            let src = source(&t, Ok(fetched(Some(at(3 * HOUR)))));
            let staged = src.run(&run_for()).await.unwrap();
            src.commit(&run_for(), staged).await.unwrap();
        }
        let reminders: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM colonies_reminders")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
        assert_eq!(reminders, 2);
    }

    #[test]
    fn spec_asks_for_exactly_the_planets_scope() {
        let spec = ColoniesSource::spec_const();
        assert_eq!(spec.feature.scopes, &["esi-planets.manage_planets.v1"]);
        assert_eq!(spec.feature.id, "colonies");
    }

    #[test]
    fn esi_errors_map_to_sync_errors() {
        assert_eq!(
            sync_error(EsiError::Unauthorized(403)),
            SyncError::Unauthorized
        );
        assert!(matches!(
            sync_error(EsiError::Server(503)),
            SyncError::Transient(_)
        ));
        assert!(matches!(
            sync_error(EsiError::Protocol("x".into())),
            SyncError::Permanent(_)
        ));
    }
}
