//! Industry data (L01): a character's blueprints, industry jobs, skills and standings (each
//! behind its own scope) and two public lists, system cost indices and adjusted prices. A list is
//! complete or it is an error. The bearer token never appears in an error.

use kernel::{EveCharacterId, TypeId, UnixMillis};
use secrecy::SecretString;
use serde::Deserialize;
use serde_json::value::RawValue;

use super::contracts::parse_iso;
use super::{parse_http_date, EsiClient, EsiError, EsiResponse};

const MAX_PAGES: u32 = 500;
const BLUEPRINTS_GROUP: &str = "character-blueprints";
const JOBS_GROUP: &str = "character-industry-jobs";
const SKILLS_GROUP: &str = "character-skills";
const STANDINGS_GROUP: &str = "character-standings";
const SYSTEMS_GROUP: &str = "industry-systems";
const PRICES_GROUP: &str = "market-prices";
/// Largest cost index kept: 100 % in parts per billion. A real index is a few percent.
const MAX_INDEX_PPB: u128 = 1_000_000_000;
/// Standings run from -10 to 10.
const MAX_STANDING_MILLI: u128 = 10_000;

/// A decimal number from JSON text, exactly, as a multiple of `10^-scale`, rounded half up
/// (away from zero). Exponents are accepted (ESI may print `1.2e-05`). `None` for anything that
/// is not a finite plain number or does not fit.
fn scaled(raw: &RawValue, scale: u32) -> Option<(bool, u128)> {
    let text = raw.get().trim();
    let (negative, text) = match text.strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, text),
    };
    let (mantissa, exponent) = match text.split_once(['e', 'E']) {
        Some((m, e)) => (m, e.parse::<i32>().ok()?),
        None => (text, 0),
    };
    if exponent.unsigned_abs() > 60 {
        return None;
    }
    let (int, frac) = mantissa.split_once('.').unwrap_or((mantissa, ""));
    if int.is_empty()
        || !int.bytes().all(|b| b.is_ascii_digit())
        || !frac.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    let digits: String = format!("{int}{frac}");
    let digits = digits.trim_start_matches('0');
    if digits.len() > 30 {
        return None;
    }
    let value: u128 = if digits.is_empty() {
        0
    } else {
        digits.parse().ok()?
    };
    // Digits after the decimal point once the exponent is applied.
    let after_point = i64::try_from(frac.len()).ok()? - i64::from(exponent);
    let shift = i64::from(scale) - after_point;
    let scaled = if shift >= 0 {
        value.checked_mul(10_u128.checked_pow(u32::try_from(shift).ok()?)?)?
    } else {
        let divisor = 10_u128.checked_pow(u32::try_from(-shift).ok()?)?;
        let (q, r) = (value / divisor, value % divisor);
        if r * 2 >= divisor {
            q + 1
        } else {
            q
        }
    };
    Some((negative && scaled != 0, scaled))
}

fn elements(response: &EsiResponse) -> Result<Vec<Box<RawValue>>, EsiError> {
    serde_json::from_slice(&response.body)
        .map_err(|_| EsiError::Protocol("response is not a JSON array".into()))
}

/// One owned blueprint. `quantity` is ESI's: -1 an original, -2 a copy, positive a stack of
/// fresh originals. `runs` is -1 for an original.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiBlueprint {
    pub item_id: u64,
    pub type_id: TypeId,
    pub location_id: u64,
    pub location_flag: String,
    pub quantity: i64,
    pub runs: i64,
    pub me: u8,
    pub te: u8,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct BlueprintsFetch {
    pub blueprints: Vec<EsiBlueprint>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

#[derive(Deserialize)]
struct RawBlueprint {
    item_id: u64,
    type_id: u32,
    location_id: u64,
    location_flag: String,
    quantity: i64,
    runs: i64,
    material_efficiency: u8,
    time_efficiency: u8,
}

fn parse_blueprint(raw: &RawValue) -> Option<EsiBlueprint> {
    let r: RawBlueprint = serde_json::from_str(raw.get()).ok()?;
    Some(EsiBlueprint {
        item_id: r.item_id,
        type_id: TypeId::new(r.type_id),
        location_id: r.location_id,
        location_flag: r.location_flag,
        quantity: r.quantity,
        runs: r.runs,
        me: r.material_efficiency,
        te: r.time_efficiency,
    })
}

/// One live industry job.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiJob {
    pub job_id: u64,
    pub activity_id: u32,
    /// The blueprint's item id: the same number as `EsiBlueprint::item_id`.
    pub blueprint_id: u64,
    pub blueprint_type_id: TypeId,
    pub product_type_id: Option<TypeId>,
    pub runs: u64,
    pub facility_id: u64,
    /// ESI's status (`active`, `paused`, `ready`, ...), kept as sent.
    pub status: String,
    pub start_date: UnixMillis,
    pub end_date: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct JobsFetch {
    pub jobs: Vec<EsiJob>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

#[derive(Deserialize)]
struct RawJob {
    job_id: u64,
    activity_id: u32,
    blueprint_id: u64,
    blueprint_type_id: u32,
    product_type_id: Option<u32>,
    runs: u64,
    facility_id: u64,
    status: String,
    start_date: String,
    end_date: String,
}

fn parse_job(raw: &RawValue) -> Option<EsiJob> {
    let r: RawJob = serde_json::from_str(raw.get()).ok()?;
    Some(EsiJob {
        job_id: r.job_id,
        activity_id: r.activity_id,
        blueprint_id: r.blueprint_id,
        blueprint_type_id: TypeId::new(r.blueprint_type_id),
        product_type_id: r.product_type_id.map(TypeId::new),
        runs: r.runs,
        facility_id: r.facility_id,
        status: r.status,
        start_date: parse_iso(&r.start_date)?,
        end_date: parse_iso(&r.end_date)?,
    })
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SkillsFetch {
    /// `(skill type id, active level)`.
    pub skills: Vec<(u32, u8)>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

#[derive(Deserialize)]
struct RawSkills {
    skills: Vec<Box<RawValue>>,
}

#[derive(Deserialize)]
struct RawSkill {
    skill_id: u32,
    active_skill_level: u8,
}

/// A standing toward a faction, NPC corporation or agent, in thousandths (5.5 is 5500).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiStanding {
    pub from_id: u64,
    pub from_type: String,
    pub standing_milli: i32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StandingsFetch {
    pub standings: Vec<EsiStanding>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

#[derive(Deserialize)]
struct RawStanding {
    from_id: u64,
    from_type: String,
    standing: Box<RawValue>,
}

fn parse_standing(raw: &RawValue) -> Option<EsiStanding> {
    let r: RawStanding = serde_json::from_str(raw.get()).ok()?;
    let (negative, milli) = scaled(&r.standing, 3)?;
    if milli > MAX_STANDING_MILLI {
        return None;
    }
    let milli = i32::try_from(milli).ok()?;
    Some(EsiStanding {
        from_id: r.from_id,
        from_type: r.from_type,
        standing_milli: if negative { -milli } else { milli },
    })
}

/// A system's manufacturing cost index in parts per billion (0.0357 is 35,700,000).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiCostIndex {
    pub system_id: u32,
    pub manufacturing_ppb: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SystemsFetch {
    pub systems: Vec<EsiCostIndex>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    /// Rows that are malformed or whose manufacturing index is not a usable number. A system
    /// with no manufacturing index at all is simply absent.
    pub skipped_invalid: u32,
}

#[derive(Deserialize)]
struct RawSystem {
    solar_system_id: u32,
    cost_indices: Vec<RawIndexEntry>,
}

#[derive(Deserialize)]
struct RawIndexEntry {
    activity: String,
    cost_index: Box<RawValue>,
}

/// `None` is a malformed row; `Some(None)` a system that simply has no manufacturing index.
fn parse_system(raw: &RawValue) -> Option<Option<EsiCostIndex>> {
    let r: RawSystem = serde_json::from_str(raw.get()).ok()?;
    let Some(entry) = r
        .cost_indices
        .iter()
        .find(|e| e.activity == "manufacturing")
    else {
        return Some(None);
    };
    let (negative, ppb) = scaled(&entry.cost_index, 9)?;
    if negative || ppb > MAX_INDEX_PPB {
        return None;
    }
    Some(Some(EsiCostIndex {
        system_id: r.solar_system_id,
        manufacturing_ppb: u64::try_from(ppb).ok()?,
    }))
}

/// CCP's adjusted price of a type in ISK hundredths. `None` when ESI sent none: unknown, not zero.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EsiPrice {
    pub type_id: TypeId,
    pub adjusted_hundredths: Option<u64>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PricesFetch {
    pub prices: Vec<EsiPrice>,
    pub observed_at: Option<UnixMillis>,
    pub expires: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

#[derive(Deserialize)]
struct RawPrice {
    type_id: u32,
    adjusted_price: Option<Box<RawValue>>,
}

fn parse_price(raw: &RawValue) -> Option<EsiPrice> {
    let r: RawPrice = serde_json::from_str(raw.get()).ok()?;
    let adjusted_hundredths = match r.adjusted_price {
        None => None,
        Some(value) => {
            let (negative, hundredths) = scaled(&value, 2)?;
            if negative {
                return None;
            }
            Some(u64::try_from(hundredths).ok()?)
        }
    };
    Some(EsiPrice {
        type_id: TypeId::new(r.type_id),
        adjusted_hundredths,
    })
}

/// Parses every element of `response`, counting what does not parse.
fn parse_all<T>(
    response: &EsiResponse,
    parse: impl Fn(&RawValue) -> Option<T>,
) -> Result<(Vec<T>, u32), EsiError> {
    let mut rows = Vec::new();
    let mut skipped = 0;
    for element in elements(response)? {
        match parse(&element) {
            Some(row) => rows.push(row),
            None => skipped += 1,
        }
    }
    Ok((rows, skipped))
}

impl EsiClient {
    /// Every blueprint of `character`. `Err` unless every page was read consistently.
    pub async fn character_blueprints(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<BlueprintsFetch, EsiError> {
        let path = |page: u32| format!("/characters/{}/blueprints?page={page}", character.get());
        let first = self.get_authed(&path(1), BLUEPRINTS_GROUP, token).await?;
        let last_modified = first.last_modified.clone();
        let pages = first.pages.unwrap_or(1);
        if pages == 0 || pages > MAX_PAGES {
            return Err(EsiError::Protocol("unexpected number of pages".into()));
        }
        let (mut blueprints, mut skipped_invalid) = parse_all(&first, parse_blueprint)?;
        for page in 2..=pages {
            let next = self
                .get_authed(&path(page), BLUEPRINTS_GROUP, token)
                .await?;
            if next.last_modified != last_modified {
                return Err(EsiError::Inconsistent(
                    "Last-Modified changed between pages".into(),
                ));
            }
            if next.pages.unwrap_or(1) != pages {
                return Err(EsiError::Inconsistent(
                    "X-Pages changed between pages".into(),
                ));
            }
            let (rows, skipped) = parse_all(&next, parse_blueprint)?;
            blueprints.extend(rows);
            skipped_invalid += skipped;
        }
        Ok(BlueprintsFetch {
            blueprints,
            observed_at: last_modified.as_deref().and_then(parse_http_date),
            expires: first.expires,
            skipped_invalid,
        })
    }

    /// The live (not completed) industry jobs of `character`.
    pub async fn character_industry_jobs(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<JobsFetch, EsiError> {
        let path = format!(
            "/characters/{}/industry/jobs?include_completed=false",
            character.get()
        );
        let response = self.get_authed(&path, JOBS_GROUP, token).await?;
        let (jobs, skipped_invalid) = parse_all(&response, parse_job)?;
        Ok(JobsFetch {
            jobs,
            observed_at: response.last_modified.as_deref().and_then(parse_http_date),
            expires: response.expires,
            skipped_invalid,
        })
    }

    /// The trained skills of `character`, with the level in effect.
    pub async fn character_skills(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<SkillsFetch, EsiError> {
        let path = format!("/characters/{}/skills", character.get());
        let response = self.get_authed(&path, SKILLS_GROUP, token).await?;
        let raw: RawSkills = serde_json::from_slice(&response.body)
            .map_err(|_| EsiError::Protocol("response is not a skills object".into()))?;
        let mut skills = Vec::new();
        let mut skipped_invalid = 0;
        for element in &raw.skills {
            match serde_json::from_str::<RawSkill>(element.get()) {
                Ok(s) => skills.push((s.skill_id, s.active_skill_level)),
                Err(_) => skipped_invalid += 1,
            }
        }
        Ok(SkillsFetch {
            skills,
            observed_at: response.last_modified.as_deref().and_then(parse_http_date),
            expires: response.expires,
            skipped_invalid,
        })
    }

    /// The standings of `character` toward factions, NPC corporations and agents.
    pub async fn character_standings(
        &self,
        character: EveCharacterId,
        token: &SecretString,
    ) -> Result<StandingsFetch, EsiError> {
        let path = format!("/characters/{}/standings", character.get());
        let response = self.get_authed(&path, STANDINGS_GROUP, token).await?;
        let (standings, skipped_invalid) = parse_all(&response, parse_standing)?;
        Ok(StandingsFetch {
            standings,
            observed_at: response.last_modified.as_deref().and_then(parse_http_date),
            expires: response.expires,
            skipped_invalid,
        })
    }

    /// Public: every system's manufacturing cost index. One request for everyone.
    pub async fn industry_systems(&self) -> Result<SystemsFetch, EsiError> {
        let response = self.get("/industry/systems", SYSTEMS_GROUP, None).await?;
        let (rows, skipped_invalid) = parse_all(&response, parse_system)?;
        Ok(SystemsFetch {
            systems: rows.into_iter().flatten().collect(),
            observed_at: response.last_modified.as_deref().and_then(parse_http_date),
            expires: response.expires,
            skipped_invalid,
        })
    }

    /// Public: CCP's adjusted price of every type. One request for everyone.
    pub async fn market_prices(&self) -> Result<PricesFetch, EsiError> {
        let response = self.get("/markets/prices", PRICES_GROUP, None).await?;
        let (prices, skipped_invalid) = parse_all(&response, parse_price)?;
        Ok(PricesFetch {
            prices,
            observed_at: response.last_modified.as_deref().and_then(parse_http_date),
            expires: response.expires,
            skipped_invalid,
        })
    }
}

#[cfg(test)]
mod tests {
    use std::sync::Arc;
    use std::time::Duration;

    use kernel::{EveCharacterId, ManualClock, TypeId, UnixMillis};
    use secrecy::SecretString;
    use url::Url;
    use wiremock::matchers::{header, method, path, query_param};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    use super::*;
    use crate::{EsiClient, EsiConfig, EsiError};

    const LM: &str = "Tue, 15 Dec 2026 14:34:22 GMT";
    const CHARACTER: u64 = 2_112_625_428;

    fn client(server: &MockServer) -> EsiClient {
        EsiClient::new(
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
        .unwrap()
    }

    fn token() -> SecretString {
        SecretString::from("tok-secret-123".to_owned())
    }

    fn character() -> EveCharacterId {
        EveCharacterId::new(CHARACTER)
    }

    async fn serve(server: &MockServer, route: &str, body: &str) {
        Mock::given(method("GET"))
            .and(path(route))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("last-modified", LM)
                    .set_body_string(body),
            )
            .mount(server)
            .await;
    }

    #[tokio::test]
    async fn blueprints_convert_and_hide_the_token() {
        let server = MockServer::start().await;
        let rows = r#"[
            {"item_id":1,"type_id":681,"location_id":60003760,"location_flag":"Hangar","quantity":-1,"runs":-1,"material_efficiency":10,"time_efficiency":20},
            {"item_id":2,"type_id":682,"location_id":60003760,"location_flag":"Hangar","quantity":-2,"runs":30,"material_efficiency":2,"time_efficiency":4},
            {"item_id":3,"type_id":683}
        ]"#;
        Mock::given(method("GET"))
            .and(path(format!("/characters/{CHARACTER}/blueprints")))
            .and(query_param("page", "1"))
            .and(header("authorization", "Bearer tok-secret-123"))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("x-pages", "1")
                    .insert_header("last-modified", LM)
                    .set_body_string(rows),
            )
            .mount(&server)
            .await;
        let fetched = client(&server)
            .character_blueprints(character(), &token())
            .await
            .unwrap();
        assert_eq!(fetched.skipped_invalid, 1);
        assert_eq!(
            fetched.blueprints,
            vec![
                EsiBlueprint {
                    item_id: 1,
                    type_id: TypeId::new(681),
                    location_id: 60_003_760,
                    location_flag: "Hangar".into(),
                    quantity: -1,
                    runs: -1,
                    me: 10,
                    te: 20
                },
                EsiBlueprint {
                    item_id: 2,
                    type_id: TypeId::new(682),
                    location_id: 60_003_760,
                    location_flag: "Hangar".into(),
                    quantity: -2,
                    runs: 30,
                    me: 2,
                    te: 4
                },
            ]
        );
        assert!(fetched.observed_at.is_some());
        assert!(!format!("{fetched:?}").contains("tok-secret"));
    }

    #[tokio::test]
    async fn blueprint_pages_must_agree() {
        let server = MockServer::start().await;
        for (page, lm) in [("1", LM), ("2", "Tue, 15 Dec 2026 14:40:00 GMT")] {
            Mock::given(method("GET"))
                .and(path(format!("/characters/{CHARACTER}/blueprints")))
                .and(query_param("page", page))
                .respond_with(
                    ResponseTemplate::new(200)
                        .insert_header("x-pages", "2")
                        .insert_header("last-modified", lm)
                        .set_body_string("[]"),
                )
                .mount(&server)
                .await;
        }
        let result = client(&server)
            .character_blueprints(character(), &token())
            .await;
        assert!(matches!(result, Err(EsiError::Inconsistent(_))));
    }

    #[tokio::test]
    async fn jobs_convert_dates_and_optional_product() {
        let server = MockServer::start().await;
        let rows = r#"[
            {"job_id":9,"activity_id":1,"blueprint_id":1,"blueprint_type_id":681,"product_type_id":165,"runs":3,"facility_id":60003760,"status":"active","start_date":"2026-12-15T05:00:00Z","end_date":"2026-12-15T06:00:00Z"},
            {"job_id":10,"activity_id":3,"blueprint_id":2,"blueprint_type_id":682,"runs":1,"facility_id":60003760,"status":"ready","start_date":"2026-12-15T05:00:00Z","end_date":"2026-12-15T05:30:00Z"},
            {"job_id":11,"activity_id":1,"blueprint_id":2,"blueprint_type_id":682,"runs":1,"facility_id":1,"status":"active","start_date":"bad","end_date":"bad"}
        ]"#;
        serve(
            &server,
            &format!("/characters/{CHARACTER}/industry/jobs"),
            rows,
        )
        .await;
        let fetched = client(&server)
            .character_industry_jobs(character(), &token())
            .await
            .unwrap();
        assert_eq!(fetched.skipped_invalid, 1);
        assert_eq!(fetched.jobs.len(), 2);
        let first = &fetched.jobs[0];
        assert_eq!(first.job_id, 9);
        assert_eq!(first.product_type_id, Some(TypeId::new(165)));
        assert_eq!(
            first.end_date.as_i64() - first.start_date.as_i64(),
            3_600_000
        );
        assert_eq!(fetched.jobs[1].product_type_id, None);
        assert_eq!(fetched.jobs[1].status, "ready");
    }

    #[tokio::test]
    async fn skills_keep_active_level() {
        let server = MockServer::start().await;
        let body = r#"{"skills":[{"skill_id":3380,"active_skill_level":5,"trained_skill_level":5,"skillpoints_in_skill":1},{"skill_id":3388,"active_skill_level":2,"trained_skill_level":4,"skillpoints_in_skill":1},{"skill_id":1}],"total_sp":3}"#;
        serve(&server, &format!("/characters/{CHARACTER}/skills"), body).await;
        let fetched = client(&server)
            .character_skills(character(), &token())
            .await
            .unwrap();
        assert_eq!(fetched.skills, vec![(3380, 5), (3388, 2)]);
        assert_eq!(fetched.skipped_invalid, 1);
    }

    #[tokio::test]
    async fn standings_become_thousandths() {
        let server = MockServer::start().await;
        let body = r#"[{"from_id":500001,"from_type":"faction","standing":5.5},{"from_id":1000125,"from_type":"npc_corp","standing":-1.2345}]"#;
        serve(&server, &format!("/characters/{CHARACTER}/standings"), body).await;
        let fetched = client(&server)
            .character_standings(character(), &token())
            .await
            .unwrap();
        assert_eq!(
            fetched.standings,
            vec![
                EsiStanding {
                    from_id: 500_001,
                    from_type: "faction".into(),
                    standing_milli: 5500
                },
                EsiStanding {
                    from_id: 1_000_125,
                    from_type: "npc_corp".into(),
                    standing_milli: -1235
                },
            ]
        );
    }

    #[tokio::test]
    async fn cost_indices_become_parts_per_billion_and_skip_bad_rows() {
        let server = MockServer::start().await;
        let body = r#"[
            {"solar_system_id":30000142,"cost_indices":[{"activity":"reaction","cost_index":0.5},{"activity":"manufacturing","cost_index":0.0357}]},
            {"solar_system_id":30000144,"cost_indices":[{"activity":"copying","cost_index":0.01}]},
            {"solar_system_id":30000145,"cost_indices":[{"activity":"manufacturing","cost_index":-0.1}]},
            {"solar_system_id":30000146,"cost_indices":[{"activity":"manufacturing","cost_index":2.0}]}
        ]"#;
        serve(&server, "/industry/systems", body).await;
        let fetched = client(&server).industry_systems().await.unwrap();
        assert_eq!(
            fetched.systems,
            vec![EsiCostIndex {
                system_id: 30_000_142,
                manufacturing_ppb: 35_700_000
            }]
        );
        // A system with no manufacturing index is absent; an impossible index is skipped.
        assert_eq!(fetched.skipped_invalid, 2);
    }

    #[tokio::test]
    async fn adjusted_price_absent_stays_unknown_not_zero() {
        let server = MockServer::start().await;
        let body = r#"[{"type_id":34,"adjusted_price":5.25,"average_price":5.0},{"type_id":35,"average_price":1.0},{"type_id":36,"adjusted_price":0.0}]"#;
        serve(&server, "/markets/prices", body).await;
        let fetched = client(&server).market_prices().await.unwrap();
        assert_eq!(
            fetched.prices,
            vec![
                EsiPrice {
                    type_id: TypeId::new(34),
                    adjusted_hundredths: Some(525)
                },
                EsiPrice {
                    type_id: TypeId::new(35),
                    adjusted_hundredths: None
                },
                EsiPrice {
                    type_id: TypeId::new(36),
                    adjusted_hundredths: Some(0)
                },
            ]
        );
    }
}
