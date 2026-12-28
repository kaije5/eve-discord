//! The industry sync sources (ADR 0038): `industry` reads a character's blueprints and live jobs,
//! `industry_skills` reads skills and standings. Each is its own feature with its own scopes, so
//! consent asks only for what the pilot enabled. A run stages everything or fails; a failed run
//! leaves the previous observations.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, FeatureSpec, IndustryError, PortError, StagedSync, SyncError,
    SyncReport, SyncRun, SyncSource, SyncSourceSpec, UnixMillis, WorkspaceId,
};
use platform_eve::{BlueprintsFetch, EsiClient, EsiError, JobsFetch, SkillsFetch, StandingsFetch};
use secrecy::SecretString;

use crate::fill_store::ObsSource;
use crate::IndustryStore;

pub const INDUSTRY_FEATURE: &str = "industry";
pub const SKILLS_FEATURE: &str = "industry_skills";
pub const BLUEPRINTS_SCOPE: &str = "esi-characters.read_blueprints.v1";
pub const JOBS_SCOPE: &str = "esi-industry.read_character_jobs.v1";
pub const SKILLS_SCOPE: &str = "esi-skills.read_skills.v1";
pub const STANDINGS_SCOPE: &str = "esi-characters.read_standings.v1";
/// ESI caches blueprints for an hour; half an hour keeps a finished job from waiting long.
const INDUSTRY_INTERVAL: Duration = Duration::from_secs(1_800);
const SKILLS_INTERVAL: Duration = Duration::from_secs(21_600);
/// Wait used when ESI limits us without saying for how long.
const DEFAULT_RETRY: Duration = Duration::from_secs(60);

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

fn store_error(error: IndustryError) -> SyncError {
    match error {
        // The workspace is gone: retrying cannot help and must not recreate anything.
        IndustryError::NotFound => SyncError::Permanent("workspace is gone".into()),
        // Retrying cannot make room or fix a value; surface it instead of looping.
        IndustryError::Invalid(text) => SyncError::Permanent(text.to_owned()),
        other => SyncError::Transient(other.to_string()),
    }
}

/// A list with unreadable rows would pass for complete, and a missing skill reads as level zero:
/// refuse it so the previous data stays and the next run tries again.
fn complete(what: &str, skipped_invalid: u32) -> Result<(), SyncError> {
    if skipped_invalid == 0 {
        Ok(())
    } else {
        Err(SyncError::Transient(format!(
            "ESI sent {skipped_invalid} unreadable {what} rows; keeping the previous list"
        )))
    }
}

fn wait_until(expires: Option<UnixMillis>, now: UnixMillis) -> Option<Duration> {
    expires
        .and_then(|at| u64::try_from(at.as_i64() - now.as_i64()).ok())
        .filter(|ms| *ms > 0)
        .map(Duration::from_millis)
}

async fn purge(
    store: &IndustryStore,
    w: &WorkspaceId,
    character: EveCharacterId,
    sources: &[ObsSource],
) -> Result<(), PortError> {
    store
        .purge_character_sources(w, character, sources)
        .await
        .map(|_| ())
        .map_err(|e| PortError::new(kernel::ErrorCategory::TransientInfra, e.to_string()))
}

/// Where blueprints and jobs come from. The ESI adapter is [`EsiIndustryApi`]; tests use fakes.
pub trait IndustryApi: Send + Sync {
    fn blueprints<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<BlueprintsFetch, SyncError>>;
    fn jobs<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<JobsFetch, SyncError>>;
}

pub struct EsiIndustryApi {
    esi: Arc<EsiClient>,
}

impl EsiIndustryApi {
    #[must_use]
    pub fn new(esi: Arc<EsiClient>) -> Self {
        Self { esi }
    }
}

impl IndustryApi for EsiIndustryApi {
    fn blueprints<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<BlueprintsFetch, SyncError>> {
        Box::pin(async move {
            self.esi
                .character_blueprints(character, token)
                .await
                .map_err(sync_error)
        })
    }

    fn jobs<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<JobsFetch, SyncError>> {
        Box::pin(async move {
            self.esi
                .character_industry_jobs(character, token)
                .await
                .map_err(sync_error)
        })
    }
}

/// Where skills and standings come from.
pub trait SkillsApi: Send + Sync {
    fn skills<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<SkillsFetch, SyncError>>;
    fn standings<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<StandingsFetch, SyncError>>;
}

pub struct EsiSkillsApi {
    esi: Arc<EsiClient>,
}

impl EsiSkillsApi {
    #[must_use]
    pub fn new(esi: Arc<EsiClient>) -> Self {
        Self { esi }
    }
}

impl SkillsApi for EsiSkillsApi {
    fn skills<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<SkillsFetch, SyncError>> {
        Box::pin(async move {
            self.esi
                .character_skills(character, token)
                .await
                .map_err(sync_error)
        })
    }

    fn standings<'a>(
        &'a self,
        character: EveCharacterId,
        token: &'a SecretString,
    ) -> BoxFuture<'a, Result<StandingsFetch, SyncError>> {
        Box::pin(async move {
            self.esi
                .character_standings(character, token)
                .await
                .map_err(sync_error)
        })
    }
}

struct StagedIndustry {
    blueprints: BlueprintsFetch,
    jobs: JobsFetch,
}

/// Blueprints and live jobs (feature `industry`).
pub struct IndustrySource {
    api: Arc<dyn IndustryApi>,
    store: IndustryStore,
    clock: Arc<dyn Clock>,
}

impl IndustrySource {
    #[must_use]
    pub fn new(api: Arc<dyn IndustryApi>, store: IndustryStore, clock: Arc<dyn Clock>) -> Self {
        Self { api, store, clock }
    }

    #[must_use]
    pub const fn spec_const() -> SyncSourceSpec {
        SyncSourceSpec {
            source: "industry",
            feature: FeatureSpec {
                id: INDUSTRY_FEATURE,
                scopes: &[BLUEPRINTS_SCOPE, JOBS_SCOPE],
            },
            interval: INDUSTRY_INTERVAL,
        }
    }
}

impl SyncSource for IndustrySource {
    fn spec(&self) -> SyncSourceSpec {
        Self::spec_const()
    }

    fn run<'a>(&'a self, run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            let blueprints = self
                .api
                .blueprints(run.character, &run.access.token)
                .await?;
            complete("blueprint", blueprints.skipped_invalid)?;
            let jobs = self.api.jobs(run.character, &run.access.token).await?;
            complete("job", jobs.skipped_invalid)?;
            Ok(StagedSync(Box::new(StagedIndustry { blueprints, jobs })))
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
                .downcast::<StagedIndustry>()
                .map_err(|_| SyncError::Permanent("unexpected staged result".into()))?;
            let now = self.clock.now();
            self.store
                .replace_industry(
                    &run.workspace,
                    run.character,
                    now,
                    (staged.blueprints.observed_at, &staged.blueprints.blueprints),
                    (staged.jobs.observed_at, &staged.jobs.jobs),
                )
                .await
                .map_err(store_error)?;
            // Both lists must have aged out of ESI's cache before a run can see anything new.
            Ok(SyncReport {
                next_eligible_in: wait_until(
                    staged.blueprints.expires.max(staged.jobs.expires),
                    now,
                ),
            })
        })
    }

    fn purge<'a>(
        &'a self,
        workspace: &'a WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            purge(
                &self.store,
                workspace,
                character,
                &[ObsSource::Blueprints, ObsSource::Jobs],
            )
            .await
        })
    }
}

struct StagedSkills {
    skills: SkillsFetch,
    standings: StandingsFetch,
}

/// Skills and standings (feature `industry_skills`).
pub struct SkillsSource {
    api: Arc<dyn SkillsApi>,
    store: IndustryStore,
    clock: Arc<dyn Clock>,
}

impl SkillsSource {
    #[must_use]
    pub fn new(api: Arc<dyn SkillsApi>, store: IndustryStore, clock: Arc<dyn Clock>) -> Self {
        Self { api, store, clock }
    }

    #[must_use]
    pub const fn spec_const() -> SyncSourceSpec {
        SyncSourceSpec {
            source: "industry_skills",
            feature: FeatureSpec {
                id: SKILLS_FEATURE,
                scopes: &[SKILLS_SCOPE, STANDINGS_SCOPE],
            },
            interval: SKILLS_INTERVAL,
        }
    }
}

impl SyncSource for SkillsSource {
    fn spec(&self) -> SyncSourceSpec {
        Self::spec_const()
    }

    fn run<'a>(&'a self, run: &'a SyncRun) -> BoxFuture<'a, Result<StagedSync, SyncError>> {
        Box::pin(async move {
            let skills = self.api.skills(run.character, &run.access.token).await?;
            complete("skill", skills.skipped_invalid)?;
            let standings = self.api.standings(run.character, &run.access.token).await?;
            complete("standing", standings.skipped_invalid)?;
            Ok(StagedSync(Box::new(StagedSkills { skills, standings })))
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
                .downcast::<StagedSkills>()
                .map_err(|_| SyncError::Permanent("unexpected staged result".into()))?;
            let now = self.clock.now();
            self.store
                .replace_skills_and_standings(
                    &run.workspace,
                    run.character,
                    now,
                    (staged.skills.observed_at, &staged.skills.skills),
                    (staged.standings.observed_at, &staged.standings.standings),
                )
                .await
                .map_err(store_error)?;
            Ok(SyncReport {
                next_eligible_in: wait_until(
                    staged.skills.expires.max(staged.standings.expires),
                    now,
                ),
            })
        })
    }

    fn purge<'a>(
        &'a self,
        workspace: &'a WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'a, Result<(), PortError>> {
        Box::pin(async move {
            purge(
                &self.store,
                workspace,
                character,
                &[ObsSource::Skills, ObsSource::Standings],
            )
            .await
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
    use platform_eve::{
        BlueprintsFetch, EsiBlueprint, EsiJob, EsiStanding, JobsFetch, SkillsFetch, StandingsFetch,
    };
    use secrecy::SecretString;

    use super::*;
    use crate::fill_store::ObsSource;
    use crate::testkit::*;
    use crate::IndustryStore;

    const NOW: i64 = 1_800_000_000_000;

    struct FakeIndustry {
        blueprints: Mutex<Result<BlueprintsFetch, SyncError>>,
        jobs: Mutex<Result<JobsFetch, SyncError>>,
    }

    impl IndustryApi for FakeIndustry {
        fn blueprints<'a>(
            &'a self,
            _c: EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<BlueprintsFetch, SyncError>> {
            Box::pin(async move { self.blueprints.lock().unwrap().clone() })
        }
        fn jobs<'a>(
            &'a self,
            _c: EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<JobsFetch, SyncError>> {
            Box::pin(async move { self.jobs.lock().unwrap().clone() })
        }
    }

    struct FakeSkills {
        skills: Mutex<Result<SkillsFetch, SyncError>>,
        standings: Mutex<Result<StandingsFetch, SyncError>>,
    }

    impl SkillsApi for FakeSkills {
        fn skills<'a>(
            &'a self,
            _c: EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<SkillsFetch, SyncError>> {
            Box::pin(async move { self.skills.lock().unwrap().clone() })
        }
        fn standings<'a>(
            &'a self,
            _c: EveCharacterId,
            _t: &'a SecretString,
        ) -> BoxFuture<'a, Result<StandingsFetch, SyncError>> {
            Box::pin(async move { self.standings.lock().unwrap().clone() })
        }
    }

    fn character() -> EveCharacterId {
        EveCharacterId::new(CHARACTER)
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

    fn blueprint(item: u64) -> EsiBlueprint {
        EsiBlueprint {
            item_id: item,
            type_id: TypeId::new(682),
            location_id: HOME,
            location_flag: "Hangar".into(),
            quantity: -1,
            runs: -1,
            me: 5,
            te: 10,
        }
    }

    fn job(id: u64) -> EsiJob {
        EsiJob {
            job_id: id,
            activity_id: 1,
            blueprint_id: 1,
            blueprint_type_id: TypeId::new(682),
            product_type_id: None,
            runs: 2,
            facility_id: HOME,
            status: "active".into(),
            start_date: UnixMillis(NOW - 1000),
            end_date: UnixMillis(NOW + 1000),
        }
    }

    fn industry_api() -> Arc<FakeIndustry> {
        Arc::new(FakeIndustry {
            blueprints: Mutex::new(Ok(BlueprintsFetch {
                blueprints: vec![blueprint(1), blueprint(2)],
                observed_at: Some(UnixMillis(NOW - 5_000)),
                expires: Some(UnixMillis(NOW + 3_600_000)),
                skipped_invalid: 0,
            })),
            jobs: Mutex::new(Ok(JobsFetch {
                jobs: vec![job(9)],
                observed_at: Some(UnixMillis(NOW - 5_000)),
                expires: Some(UnixMillis(NOW + 300_000)),
                skipped_invalid: 0,
            })),
        })
    }

    fn skills_api() -> Arc<FakeSkills> {
        Arc::new(FakeSkills {
            skills: Mutex::new(Ok(SkillsFetch {
                skills: vec![(3380, 5)],
                observed_at: None,
                expires: Some(UnixMillis(NOW + 120_000)),
                skipped_invalid: 0,
            })),
            standings: Mutex::new(Ok(StandingsFetch {
                standings: vec![EsiStanding {
                    from_id: 500_001,
                    from_type: "faction".into(),
                    standing_milli: 5000,
                }],
                observed_at: None,
                expires: Some(UnixMillis(NOW + 60_000)),
                skipped_invalid: 0,
            })),
        })
    }

    async fn setup() -> (TestDb, IndustryStore, Arc<ManualClock>) {
        let t = test_db().await;
        let store = IndustryStore::new(t.db.clone());
        (t, store, Arc::new(ManualClock::new(UnixMillis(NOW))))
    }

    async fn sync(source: &dyn SyncSource) -> kernel::SyncReport {
        let run = run_for();
        let staged = source.run(&run).await.unwrap();
        source.commit(&run, staged).await.unwrap()
    }

    #[test]
    fn each_feature_asks_for_exactly_its_scopes() {
        let industry = IndustrySource::spec_const();
        assert_eq!(industry.source, "industry");
        assert_eq!(industry.feature.id, "industry");
        assert_eq!(
            industry.feature.scopes,
            &[
                "esi-characters.read_blueprints.v1",
                "esi-industry.read_character_jobs.v1"
            ]
        );
        let skills = SkillsSource::spec_const();
        assert_eq!(skills.source, "industry_skills");
        assert_eq!(skills.feature.id, "industry_skills");
        assert_eq!(
            skills.feature.scopes,
            &[
                "esi-skills.read_skills.v1",
                "esi-characters.read_standings.v1"
            ]
        );
        assert_eq!(industry.interval, Duration::from_secs(1_800));
        assert_eq!(skills.interval, Duration::from_secs(21_600));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_sync_stores_blueprints_and_jobs_and_waits_for_the_slower_cache() {
        let (_t, store, clock) = setup().await;
        let source = IndustrySource::new(industry_api(), store.clone(), clock);
        let report = sync(&source).await;
        assert_eq!(
            report.next_eligible_in,
            Some(Duration::from_millis(3_600_000))
        );
        let w = ws(WS);
        assert_eq!(store.blueprints_of(&w, character()).await.unwrap().len(), 2);
        assert_eq!(store.jobs_of(&w, character()).await.unwrap().len(), 1);
        let state = store
            .observation_state(&w, character(), ObsSource::Jobs)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(state.observed_at, Some(UnixMillis(NOW - 5_000)));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_second_call_stages_nothing_and_keeps_the_old_rows() {
        let (_t, store, clock) = setup().await;
        let api = industry_api();
        let source = IndustrySource::new(api.clone(), store.clone(), clock);
        sync(&source).await;
        *api.blueprints.lock().unwrap() = Ok(BlueprintsFetch {
            blueprints: vec![blueprint(3)],
            observed_at: None,
            expires: None,
            skipped_invalid: 0,
        });
        *api.jobs.lock().unwrap() = Err(SyncError::Transient("boom".into()));
        assert!(matches!(
            source.run(&run_for()).await,
            Err(SyncError::Transient(_))
        ));
        let kept = store.blueprints_of(&ws(WS), character()).await.unwrap();
        assert_eq!(
            kept.iter().map(|b| b.item_id).collect::<Vec<_>>(),
            vec![1, 2]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_refused_token_is_reported_as_unauthorized() {
        let (_t, store, clock) = setup().await;
        let api = industry_api();
        *api.blueprints.lock().unwrap() = Err(SyncError::Unauthorized);
        let source = IndustrySource::new(api, store, clock);
        assert!(matches!(
            source.run(&run_for()).await,
            Err(SyncError::Unauthorized)
        ));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_removed_workspace_is_a_permanent_error() {
        let (t, store, clock) = setup().await;
        let source = IndustrySource::new(industry_api(), store, clock);
        let run = run_for();
        let staged = source.run(&run).await.unwrap();
        sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
            .bind(WS)
            .execute(t.db.pool())
            .await
            .unwrap();
        assert!(matches!(
            source.commit(&run, staged).await,
            Err(SyncError::Permanent(_))
        ));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_skills_source_stores_skills_and_standings() {
        let (_t, store, clock) = setup().await;
        let source = SkillsSource::new(skills_api(), store.clone(), clock);
        let report = sync(&source).await;
        assert_eq!(
            report.next_eligible_in,
            Some(Duration::from_millis(120_000))
        );
        let w = ws(WS);
        assert_eq!(
            store.skills_of(&w, character()).await.unwrap(),
            Some(vec![(3380, 5)])
        );
        assert_eq!(store.standings_of(&w, character()).await.unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn purging_one_feature_keeps_the_other_features_data() {
        let (_t, store, clock) = setup().await;
        let industry = IndustrySource::new(industry_api(), store.clone(), clock.clone());
        let skills = SkillsSource::new(skills_api(), store.clone(), clock);
        sync(&industry).await;
        sync(&skills).await;
        let w = ws(WS);
        industry.purge(&w, character()).await.unwrap();
        assert!(store
            .blueprints_of(&w, character())
            .await
            .unwrap()
            .is_empty());
        assert!(store.jobs_of(&w, character()).await.unwrap().is_empty());
        assert!(store.skills_of(&w, character()).await.unwrap().is_some());
        skills.purge(&w, character()).await.unwrap();
        assert!(store.skills_of(&w, character()).await.unwrap().is_none());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_job_write_keeps_the_old_blueprints_too() {
        let (_t, store, clock) = setup().await;
        let api = industry_api();
        let source = IndustrySource::new(api.clone(), store.clone(), clock);
        sync(&source).await;
        *api.blueprints.lock().unwrap() = Ok(BlueprintsFetch {
            blueprints: vec![blueprint(3)],
            observed_at: None,
            expires: None,
            skipped_invalid: 0,
        });
        // The same job twice breaks the table's key, so the second write fails.
        *api.jobs.lock().unwrap() = Ok(JobsFetch {
            jobs: vec![job(7), job(7)],
            observed_at: None,
            expires: None,
            skipped_invalid: 0,
        });
        let run = run_for();
        let staged = source.run(&run).await.unwrap();
        assert!(source.commit(&run, staged).await.is_err());
        let w = ws(WS);
        let kept = store.blueprints_of(&w, character()).await.unwrap();
        assert_eq!(
            kept.iter().map(|b| b.item_id).collect::<Vec<_>>(),
            vec![1, 2]
        );
        let jobs = store.jobs_of(&w, character()).await.unwrap();
        assert_eq!(jobs.iter().map(|j| j.job_id).collect::<Vec<_>>(), vec![9]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_standings_write_keeps_the_old_skills_too() {
        let (_t, store, clock) = setup().await;
        let api = skills_api();
        let source = SkillsSource::new(api.clone(), store.clone(), clock);
        sync(&source).await;
        *api.skills.lock().unwrap() = Ok(SkillsFetch {
            skills: vec![(3380, 1)],
            observed_at: None,
            expires: None,
            skipped_invalid: 0,
        });
        let standing = EsiStanding {
            from_id: 500_002,
            from_type: "faction".into(),
            standing_milli: 1000,
        };
        *api.standings.lock().unwrap() = Ok(StandingsFetch {
            standings: vec![standing.clone(), standing],
            observed_at: None,
            expires: None,
            skipped_invalid: 0,
        });
        let run = run_for();
        let staged = source.run(&run).await.unwrap();
        assert!(source.commit(&run, staged).await.is_err());
        assert_eq!(
            store.skills_of(&ws(WS), character()).await.unwrap(),
            Some(vec![(3380, 5)])
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_list_with_unreadable_rows_is_refused_and_the_old_data_stays() {
        let (_t, store, clock) = setup().await;
        let skills_api = skills_api();
        let skills = SkillsSource::new(skills_api.clone(), store.clone(), clock.clone());
        sync(&skills).await;
        *skills_api.skills.lock().unwrap() = Ok(SkillsFetch {
            skills: vec![],
            observed_at: None,
            expires: None,
            skipped_invalid: 1,
        });
        assert!(matches!(
            skills.run(&run_for()).await,
            Err(SyncError::Transient(_))
        ));
        assert_eq!(
            store.skills_of(&ws(WS), character()).await.unwrap(),
            Some(vec![(3380, 5)])
        );

        let api = industry_api();
        let industry = IndustrySource::new(api.clone(), store.clone(), clock);
        sync(&industry).await;
        for bad_jobs in [false, true] {
            if bad_jobs {
                *api.jobs.lock().unwrap() = Ok(JobsFetch {
                    jobs: vec![],
                    observed_at: None,
                    expires: None,
                    skipped_invalid: 2,
                });
            } else {
                *api.blueprints.lock().unwrap() = Ok(BlueprintsFetch {
                    blueprints: vec![],
                    observed_at: None,
                    expires: None,
                    skipped_invalid: 1,
                });
            }
            assert!(matches!(
                industry.run(&run_for()).await,
                Err(SyncError::Transient(_))
            ));
        }
        assert_eq!(
            store
                .blueprints_of(&ws(WS), character())
                .await
                .unwrap()
                .len(),
            2
        );
    }
}
