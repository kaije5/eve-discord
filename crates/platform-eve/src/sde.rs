//! Reader for the EVE Static Data Export: the release index and the few tables the catalog needs.
//! Table files are JSON lines served with `content-encoding: gzip` (decoded by `reqwest`).

use std::collections::{BTreeMap, HashMap};
use std::time::Duration;

use kernel::{RegionId, TypeId};
use reqwest::redirect::Policy;
use serde::de::DeserializeOwned;
use serde::Deserialize;
use thiserror::Error;
use url::Url;

use crate::body::{read_limited, BodyError};

const LATEST_PATH: &str = "tranquility/latest/";
const INDEX_MAX_BYTES: usize = 8 * 1024 * 1024;
/// Tables read from the export.
const TABLES: [&str; 7] = [
    "types",
    "groups",
    "mapRegions",
    "mapSolarSystems",
    "npcStations",
    "npcCorporations",
    "stationOperations",
];

#[derive(Debug, Clone)]
pub struct SdeConfig {
    /// `https://sde.evetech.net` in production.
    pub base_url: Url,
    pub timeout: Duration,
    /// Largest decoded table accepted.
    pub max_bytes: u64,
    pub user_agent: String,
}

/// Why an SDE read failed. Messages carry no URLs.
#[derive(Debug, Clone, PartialEq, Eq, Error)]
pub enum SdeError {
    #[error("SDE request failed: {0}")]
    Http(String),
    #[error("SDE server answered status {0}")]
    Status(u16),
    #[error("SDE response is larger than allowed")]
    TooLarge,
    #[error("SDE body ended early or is not valid gzip")]
    Gzip,
    #[error("SDE table {table} has an invalid row at line {line}")]
    Parse { table: String, line: usize },
    #[error("SDE index lacks {0}")]
    Missing(String),
}

/// A published release: its id, the per-table `version` hashes, and where each table lives.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeRelease {
    pub id: String,
    pub table_versions: BTreeMap<String, String>,
    urls: BTreeMap<String, Url>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeType {
    pub type_id: TypeId,
    pub name: String,
    pub market_group_id: Option<u32>,
    pub published: bool,
    /// Unpackaged volume in micro cubic metres; `None` when the SDE has none or it is unusable.
    pub volume_micro_m3: Option<u64>,
    /// The SDE category of the type's group (ship, module, blueprint, ...); `None` when the
    /// type has no group or the group is not in the export.
    pub category_id: Option<u32>,
}

/// One manufacturing recipe: what a blueprint makes per run and what it takes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeRecipe {
    pub blueprint_type_id: TypeId,
    pub product_type_id: TypeId,
    pub product_per_run: u64,
    /// Base job time in seconds, before TE, facility and skill reductions.
    pub time_seconds: u64,
    /// Base quantity per run of each material, before any reduction.
    pub materials: Vec<(TypeId, u64)>,
}

/// The manufacturing recipes of one release.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeBlueprints {
    pub release_id: String,
    /// The `version` hash of the `blueprints` table: unchanged means nothing to reload.
    pub table_version: String,
    pub recipes: Vec<SdeRecipe>,
    /// Rows that are not a single-product manufacturing recipe with usable quantities.
    pub skipped: usize,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeRegion {
    pub region_id: RegionId,
    pub name: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeStation {
    pub station_id: u64,
    pub name: String,
    pub region_id: RegionId,
    pub system_id: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeCatalog {
    pub release: SdeRelease,
    pub types: Vec<SdeType>,
    pub regions: Vec<SdeRegion>,
    pub stations: Vec<SdeStation>,
    /// Rows left out for lack of an English name or a resolvable system.
    pub skipped: usize,
}

#[derive(Deserialize)]
struct Names {
    en: Option<String>,
}

#[derive(Deserialize)]
struct RawType {
    #[serde(rename = "typeID")]
    type_id: u32,
    name: Option<Names>,
    #[serde(rename = "marketGroupID")]
    market_group_id: Option<u32>,
    #[serde(default)]
    published: bool,
    volume: Option<f64>,
    #[serde(rename = "groupID")]
    group_id: Option<u32>,
}

#[derive(Deserialize)]
struct RawGroup {
    #[serde(rename = "groupID")]
    group_id: u32,
    #[serde(rename = "categoryID")]
    category_id: Option<u32>,
}

/// Largest volume kept, in m³: far above any real item, below where `f64` loses integers.
const MAX_VOLUME_M3: f64 = 1e9;

/// Converts an SDE volume in m³ to whole micro cubic metres; `None` when negative or not finite.
fn micro_m3(volume: f64) -> Option<u64> {
    if !volume.is_finite() || !(0.0..=MAX_VOLUME_M3).contains(&volume) {
        return None;
    }
    // Bounded and non-negative above, so the cast cannot wrap or truncate a sign.
    #[allow(clippy::cast_possible_truncation, clippy::cast_sign_loss)]
    Some((volume * 1e6).round() as u64)
}

#[derive(Deserialize)]
struct RawQuantity {
    #[serde(rename = "typeID")]
    type_id: u32,
    quantity: u64,
}

#[derive(Deserialize)]
struct RawManufacturing {
    #[serde(default)]
    time: u64,
    #[serde(default)]
    materials: Vec<RawQuantity>,
    #[serde(default)]
    products: Vec<RawQuantity>,
}

#[derive(Deserialize)]
struct RawActivities {
    manufacturing: Option<RawManufacturing>,
}

#[derive(Deserialize)]
struct RawBlueprint {
    #[serde(rename = "blueprintTypeID")]
    blueprint_type_id: u32,
    activities: RawActivities,
}

/// A manufacturing recipe with exactly one product and at least one material, all quantities
/// at least one. Anything else is not guessed at.
fn recipe_of(row: RawBlueprint) -> Option<SdeRecipe> {
    let m = row.activities.manufacturing?;
    let [product] = m.products.as_slice() else {
        return None;
    };
    if product.quantity == 0
        || m.materials.is_empty()
        || m.materials.iter().any(|x| x.quantity == 0)
    {
        return None;
    }
    Some(SdeRecipe {
        blueprint_type_id: TypeId::new(row.blueprint_type_id),
        product_type_id: TypeId::new(product.type_id),
        product_per_run: product.quantity,
        time_seconds: m.time,
        materials: m
            .materials
            .iter()
            .map(|x| (TypeId::new(x.type_id), x.quantity))
            .collect(),
    })
}

#[derive(Deserialize)]
struct RawRegion {
    #[serde(rename = "regionID")]
    region_id: u32,
    name: Option<Names>,
}

#[derive(Deserialize)]
struct RawSystem {
    #[serde(rename = "solarSystemID")]
    system_id: u32,
    #[serde(rename = "regionID")]
    region_id: u32,
    name: Option<Names>,
}

#[derive(Deserialize)]
struct RawStation {
    #[serde(rename = "stationID")]
    station_id: u64,
    #[serde(rename = "solarSystemID")]
    system_id: u32,
    #[serde(rename = "ownerID")]
    owner_id: u32,
    #[serde(rename = "operationID")]
    operation_id: u32,
    #[serde(rename = "useOperationName", default)]
    use_operation_name: bool,
}

#[derive(Deserialize)]
struct RawCorporation {
    #[serde(rename = "corporationID")]
    id: u32,
    name: Option<Names>,
}

#[derive(Deserialize)]
struct RawOperation {
    #[serde(rename = "operationID")]
    id: u32,
    #[serde(rename = "operationName")]
    name: Option<Names>,
}

#[derive(Deserialize)]
struct RawIndex {
    release: String,
    tables: HashMap<String, RawTable>,
}

#[derive(Deserialize)]
struct RawTable {
    version: String,
    jsonl: RawJsonl,
}

#[derive(Deserialize)]
struct RawJsonl {
    url: String,
}

fn english(names: Option<Names>) -> Option<String> {
    names
        .and_then(|n| n.en)
        .map(|n| n.trim().to_owned())
        .filter(|n| !n.is_empty())
}

pub struct SdeClient {
    config: SdeConfig,
    http: reqwest::Client,
}

impl SdeClient {
    pub fn new(config: SdeConfig) -> Result<SdeClient, SdeError> {
        let http = reqwest::Client::builder()
            .user_agent(&config.user_agent)
            .timeout(config.timeout)
            .redirect(Policy::limited(3))
            .build()
            .map_err(|_| SdeError::Http("client could not be built".into()))?;
        Ok(SdeClient { config, http })
    }

    async fn get(&self, url: Url, limit: usize) -> Result<Vec<u8>, SdeError> {
        let response = self.http.get(url).send().await.map_err(|e| {
            SdeError::Http(
                if e.is_timeout() {
                    "timeout"
                } else {
                    "transport"
                }
                .into(),
            )
        })?;
        if !response.status().is_success() {
            return Err(SdeError::Status(response.status().as_u16()));
        }
        read_limited(response, limit).await.map_err(|e| match e {
            BodyError::TooLarge => SdeError::TooLarge,
            BodyError::CutOff => SdeError::Gzip,
        })
    }

    async fn read_index(&self) -> Result<RawIndex, SdeError> {
        let url = self
            .config
            .base_url
            .join(LATEST_PATH)
            .map_err(|_| SdeError::Http("invalid base URL".into()))?;
        let body = self.get(url, INDEX_MAX_BYTES).await?;
        serde_json::from_slice(&body).map_err(|_| SdeError::Missing("a valid index".into()))
    }

    /// Release id, table version and same-origin URL of the `blueprints` table, if the release
    /// has one. A release without it is not an error: the catalog does not need it.
    async fn blueprints_table(&self) -> Result<Option<(String, String, Url)>, SdeError> {
        let index = self.read_index().await?;
        let Some(table) = index.tables.get("blueprints") else {
            return Ok(None);
        };
        let url = Url::parse(&table.jsonl.url)
            .map_err(|_| SdeError::Missing("url of blueprints".into()))?;
        if url.origin() != self.config.base_url.origin() {
            return Err(SdeError::Missing("same-origin url of blueprints".into()));
        }
        Ok(Some((index.release, table.version.clone(), url)))
    }

    /// The release id and `blueprints` table version, or `None` when the release has no such
    /// table. Costs one small request: compare with what is stored before downloading.
    pub async fn blueprints_version(&self) -> Result<Option<(String, String)>, SdeError> {
        Ok(self
            .blueprints_table()
            .await?
            .map(|(release, version, _)| (release, version)))
    }

    /// Downloads the manufacturing recipes of the current release.
    pub async fn fetch_blueprints(&self) -> Result<SdeBlueprints, SdeError> {
        let (release_id, table_version, url) = self
            .blueprints_table()
            .await?
            .ok_or_else(|| SdeError::Missing("table blueprints".into()))?;
        let limit = usize::try_from(self.config.max_bytes).unwrap_or(usize::MAX);
        let body = self.get(url, limit).await?;
        let mut recipes = Vec::new();
        let mut skipped = 0;
        for (index, line) in body.split(|b| *b == b'\n').enumerate() {
            if line.iter().all(u8::is_ascii_whitespace) {
                continue;
            }
            let row: RawBlueprint = serde_json::from_slice(line).map_err(|_| SdeError::Parse {
                table: "blueprints".to_owned(),
                line: index + 1,
            })?;
            match recipe_of(row) {
                Some(recipe) => recipes.push(recipe),
                None => skipped += 1,
            }
        }
        Ok(SdeBlueprints {
            release_id,
            table_version,
            recipes,
            skipped,
        })
    }

    /// Reads the index of the current release.
    pub async fn release(&self) -> Result<SdeRelease, SdeError> {
        let index = self.read_index().await?;
        let mut table_versions = BTreeMap::new();
        let mut urls = BTreeMap::new();
        for name in TABLES {
            let table = index
                .tables
                .get(name)
                .ok_or_else(|| SdeError::Missing(format!("table {name}")))?;
            let url = Url::parse(&table.jsonl.url)
                .map_err(|_| SdeError::Missing(format!("url of {name}")))?;
            // Tables must come from the SDE host the client was configured for.
            if url.origin() != self.config.base_url.origin() {
                return Err(SdeError::Missing(format!("same-origin url of {name}")));
            }
            table_versions.insert(name.to_owned(), table.version.clone());
            urls.insert(name.to_owned(), url);
        }
        Ok(SdeRelease {
            id: index.release,
            table_versions,
            urls,
        })
    }

    async fn rows<T: DeserializeOwned>(
        &self,
        release: &SdeRelease,
        table: &str,
    ) -> Result<Vec<T>, SdeError> {
        let url = release
            .urls
            .get(table)
            .cloned()
            .ok_or_else(|| SdeError::Missing(format!("table {table}")))?;
        let limit = usize::try_from(self.config.max_bytes).unwrap_or(usize::MAX);
        let body = self.get(url, limit).await?;
        let mut rows = Vec::new();
        for (index, line) in body.split(|b| *b == b'\n').enumerate() {
            if line.iter().all(u8::is_ascii_whitespace) {
                continue;
            }
            let row = serde_json::from_slice(line).map_err(|_| SdeError::Parse {
                table: table.to_owned(),
                line: index + 1,
            })?;
            rows.push(row);
        }
        Ok(rows)
    }

    /// Downloads and assembles the catalog for `release`.
    pub async fn fetch_catalog(&self, release: SdeRelease) -> Result<SdeCatalog, SdeError> {
        let mut skipped = 0;
        let mut types = Vec::new();
        let categories: HashMap<u32, u32> = self
            .rows::<RawGroup>(&release, "groups")
            .await?
            .into_iter()
            .filter_map(|g| g.category_id.map(|c| (g.group_id, c)))
            .collect();
        for row in self.rows::<RawType>(&release, "types").await? {
            match english(row.name) {
                Some(name) => types.push(SdeType {
                    type_id: TypeId::new(row.type_id),
                    name,
                    market_group_id: row.market_group_id,
                    published: row.published,
                    volume_micro_m3: row.volume.and_then(micro_m3),
                    category_id: row.group_id.and_then(|g| categories.get(&g).copied()),
                }),
                None => skipped += 1,
            }
        }
        let mut regions = Vec::new();
        for row in self.rows::<RawRegion>(&release, "mapRegions").await? {
            match english(row.name) {
                Some(name) => regions.push(SdeRegion {
                    region_id: RegionId::new(row.region_id),
                    name,
                }),
                None => skipped += 1,
            }
        }
        let systems: HashMap<u32, (String, u32)> = self
            .rows::<RawSystem>(&release, "mapSolarSystems")
            .await?
            .into_iter()
            .filter_map(|s| english(s.name).map(|n| (s.system_id, (n, s.region_id))))
            .collect();
        let corporations: HashMap<u32, String> = self
            .rows::<RawCorporation>(&release, "npcCorporations")
            .await?
            .into_iter()
            .filter_map(|c| english(c.name).map(|n| (c.id, n)))
            .collect();
        let operations: HashMap<u32, String> = self
            .rows::<RawOperation>(&release, "stationOperations")
            .await?
            .into_iter()
            .filter_map(|o| english(o.name).map(|n| (o.id, n)))
            .collect();
        let mut stations = Vec::new();
        for row in self.rows::<RawStation>(&release, "npcStations").await? {
            let (Some((system, region)), Some(corp)) =
                (systems.get(&row.system_id), corporations.get(&row.owner_id))
            else {
                skipped += 1;
                continue;
            };
            let name = match operations.get(&row.operation_id) {
                Some(op) if row.use_operation_name => format!("{system} - {corp} {op}"),
                _ => format!("{system} - {corp}"),
            };
            stations.push(SdeStation {
                station_id: row.station_id,
                name,
                region_id: RegionId::new(*region),
                system_id: row.system_id,
            });
        }
        Ok(SdeCatalog {
            release,
            types,
            regions,
            stations,
            skipped,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;
    use wiremock::matchers::{method, path};
    use wiremock::{Mock, MockServer, ResponseTemplate};

    fn gzip(data: &[u8]) -> Vec<u8> {
        let mut enc = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::default());
        enc.write_all(data).unwrap();
        enc.finish().unwrap()
    }

    fn fixture(table: &str) -> Vec<u8> {
        let p = format!(
            "{}/tests/fixtures/sde/{table}.jsonl",
            env!("CARGO_MANIFEST_DIR")
        );
        std::fs::read(p).unwrap()
    }

    fn config(server: &MockServer, max_bytes: u64) -> SdeConfig {
        SdeConfig {
            base_url: Url::parse(&server.uri()).unwrap(),
            timeout: Duration::from_secs(5),
            max_bytes,
            user_agent: "test".into(),
        }
    }

    fn index_json(server: &MockServer) -> String {
        let mut tables = serde_json::Map::new();
        for t in TABLES {
            tables.insert(
                t.to_owned(),
                serde_json::json!({
                    "version": format!("{t:0<64}").chars().take(64).collect::<String>(),
                    "jsonl": {"url": format!("{}/tranquility/R1/{t}.jsonl", server.uri())}
                }),
            );
        }
        serde_json::json!({"release": "R1", "buildNumber": 1, "tables": tables}).to_string()
    }

    async fn serve_index(server: &MockServer) {
        Mock::given(method("GET"))
            .and(path("/tranquility/latest/"))
            .respond_with(
                ResponseTemplate::new(302).insert_header("location", "/tranquility/R1/index"),
            )
            .mount(server)
            .await;
        Mock::given(method("GET"))
            .and(path("/tranquility/R1/index"))
            .respond_with(ResponseTemplate::new(200).set_body_string(index_json(server)))
            .mount(server)
            .await;
    }

    async fn serve_table(server: &MockServer, table: &str, body: Vec<u8>) {
        Mock::given(method("GET"))
            .and(path(format!("/tranquility/R1/{table}.jsonl")))
            .respond_with(
                ResponseTemplate::new(200)
                    .insert_header("content-encoding", "gzip")
                    .set_body_bytes(body),
            )
            .mount(server)
            .await;
    }

    /// Serves the index and every table; `replace` swaps the body of one table.
    async fn serve_with(server: &MockServer, replace: Option<(&str, Vec<u8>)>) {
        serve_index(server).await;
        for t in TABLES {
            let body = match &replace {
                Some((name, body)) if *name == t => body.clone(),
                _ => gzip(&fixture(t)),
            };
            serve_table(server, t, body).await;
        }
    }

    #[tokio::test]
    async fn release_reads_redirect_target() {
        let server = MockServer::start().await;
        serve_index(&server).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let release = client.release().await.unwrap();
        assert_eq!(release.id, "R1");
        assert_eq!(release.table_versions.len(), TABLES.len());
        assert_eq!(release.table_versions["types"].len(), 64);
    }

    #[tokio::test]
    async fn parses_types_regions_stations() {
        let server = MockServer::start().await;
        serve_with(&server, None).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let release = client.release().await.unwrap();
        let catalog = client.fetch_catalog(release).await.unwrap();
        let tritanium = catalog
            .types
            .iter()
            .find(|t| t.type_id.get() == 34)
            .unwrap();
        assert_eq!(tritanium.name, "Tritanium");
        assert_eq!(tritanium.market_group_id, Some(1857));
        assert!(tritanium.published);
        assert_eq!(catalog.types.len(), 4);
        assert_eq!(catalog.regions.len(), 2);
        let jita = catalog
            .stations
            .iter()
            .find(|s| s.station_id == 60_003_760)
            .unwrap();
        assert_eq!(jita.name, "Jita - Caldari Navy Assembly Plant");
        assert_eq!(jita.region_id, RegionId::new(10_000_002));
        assert_eq!(catalog.skipped, 0);
    }

    #[tokio::test]
    async fn types_carry_the_category_of_their_group() {
        let server = MockServer::start().await;
        let types = concat!(
            r#"{"typeID":34,"groupID":18,"name":{"en":"Tritanium"},"published":true}"#,
            "\n",
            r#"{"typeID":25,"groupID":14,"name":{"en":"Corpse"},"published":true}"#,
            "\n",
            r#"{"typeID":99,"groupID":9999,"name":{"en":"Orphan"},"published":true}"#,
            "\n",
            r#"{"typeID":98,"name":{"en":"No group"},"published":true}"#,
            "\n",
        );
        serve_with(&server, Some(("types", gzip(types.as_bytes())))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let release = client.release().await.unwrap();
        let catalog = client.fetch_catalog(release).await.unwrap();
        let category = |id: u32| {
            catalog
                .types
                .iter()
                .find(|t| t.type_id.get() == id)
                .unwrap()
                .category_id
        };
        assert_eq!(category(34), Some(4));
        assert_eq!(category(25), Some(2));
        // A group the export does not list, or no group at all, stays unknown, never guessed.
        assert_eq!(category(99), None);
        assert_eq!(category(98), None);
    }

    #[tokio::test]
    async fn parses_type_volume_as_micro_cubic_metres() {
        let server = MockServer::start().await;
        serve_with(&server, None).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let release = client.release().await.unwrap();
        let catalog = client.fetch_catalog(release).await.unwrap();
        let volume = |id: u32| {
            catalog
                .types
                .iter()
                .find(|t| t.type_id.get() == id)
                .unwrap()
                .volume_micro_m3
        };
        assert_eq!(volume(34), Some(10_000));
        assert_eq!(volume(35), None);
    }

    #[test]
    fn volume_conversion_rejects_unusable_values() {
        assert_eq!(micro_m3(0.0025), Some(2_500));
        assert_eq!(micro_m3(0.0), Some(0));
        assert_eq!(micro_m3(-1.0), None);
        assert_eq!(micro_m3(f64::NAN), None);
        assert_eq!(micro_m3(f64::INFINITY), None);
        assert_eq!(micro_m3(1e30), None);
    }

    #[tokio::test]
    async fn skips_types_without_english_name() {
        let server = MockServer::start().await;
        let body = b"{\"typeID\":1,\"name\":{\"de\":\"nur deutsch\"},\"published\":true}\n{\"typeID\":2,\"name\":{\"en\":\"Ok\"},\"published\":true}\n";
        serve_with(&server, Some(("types", gzip(body)))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let release = client.release().await.unwrap();
        let catalog = client.fetch_catalog(release).await.unwrap();
        assert_eq!(catalog.types.len(), 1);
        assert_eq!(catalog.skipped, 1);
    }

    #[tokio::test]
    async fn rejects_truncated_gzip_body() {
        let server = MockServer::start().await;
        let mut cut = gzip(&fixture("types"));
        cut.truncate(cut.len() / 2);
        serve_with(&server, Some(("types", cut))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let release = client.release().await.unwrap();
        assert_eq!(
            client.fetch_catalog(release).await.unwrap_err(),
            SdeError::Gzip
        );
    }

    #[tokio::test]
    async fn rejects_body_over_max_bytes() {
        let server = MockServer::start().await;
        serve_with(&server, None).await;
        let client = SdeClient::new(config(&server, 50)).unwrap();
        let release = client.release().await.unwrap();
        assert_eq!(
            client.fetch_catalog(release).await.unwrap_err(),
            SdeError::TooLarge
        );
    }

    #[tokio::test]
    async fn reports_parse_error_with_line_number() {
        let server = MockServer::start().await;
        let body = b"{\"regionID\":1,\"name\":{\"en\":\"A\"}}\nnot json\n";
        serve_with(&server, Some(("mapRegions", gzip(body)))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let release = client.release().await.unwrap();
        assert_eq!(
            client.fetch_catalog(release).await.unwrap_err(),
            SdeError::Parse {
                table: "mapRegions".into(),
                line: 2
            }
        );
    }

    #[tokio::test]
    async fn index_urls_on_another_host_are_refused() {
        let server = MockServer::start().await;
        Mock::given(method("GET"))
            .and(path("/tranquility/latest/"))
            .respond_with(
                ResponseTemplate::new(200).set_body_string(
                    index_json(&server).replace(&server.uri(), "http://127.0.0.1:1"),
                ),
            )
            .mount(&server)
            .await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        assert!(matches!(client.release().await, Err(SdeError::Missing(_))));
    }

    // ---- blueprints (L01) ----

    /// Serves an index that lists the usual tables and, when `blueprints` is given, that table too.
    async fn serve_blueprint_index(server: &MockServer, blueprints: Option<(&str, Vec<u8>)>) {
        let mut tables = serde_json::Map::new();
        for t in TABLES {
            tables.insert(
                t.to_owned(),
                serde_json::json!({"version": "v", "jsonl": {"url": format!("{}/tranquility/R1/{t}.jsonl", server.uri())}}),
            );
        }
        if let Some((host, _)) = &blueprints {
            tables.insert(
                "blueprints".to_owned(),
                serde_json::json!({"version": "bp-version-1", "jsonl": {"url": format!("{host}/tranquility/R1/blueprints.jsonl")}}),
            );
        }
        let index =
            serde_json::json!({"release": "R1", "buildNumber": 1, "tables": tables}).to_string();
        Mock::given(method("GET"))
            .and(path("/tranquility/latest/"))
            .respond_with(ResponseTemplate::new(200).set_body_string(index))
            .mount(server)
            .await;
        if let Some((_, body)) = blueprints {
            serve_table(server, "blueprints", gzip(&body)).await;
        }
    }

    const BP_ROWS: &str = concat!(
        r#"{"blueprintTypeID":681,"activities":{"manufacturing":{"time":600,"materials":[{"typeID":38,"quantity":86},{"typeID":34,"quantity":5}],"products":[{"typeID":165,"quantity":2}]}}}"#,
        "\n",
        r#"{"blueprintTypeID":682,"activities":{"reaction":{"time":10,"materials":[{"typeID":1,"quantity":1}],"products":[{"typeID":2,"quantity":1}]}}}"#,
        "\n",
        r#"{"blueprintTypeID":683,"activities":{"manufacturing":{"time":60,"materials":[{"typeID":34,"quantity":0}],"products":[{"typeID":9,"quantity":1}]}}}"#,
        "\n",
        r#"{"blueprintTypeID":684,"activities":{"manufacturing":{"time":60,"materials":[{"typeID":34,"quantity":1}],"products":[{"typeID":9,"quantity":1},{"typeID":10,"quantity":1}]}}}"#,
        "\n",
    );

    #[tokio::test]
    async fn blueprints_keep_only_valid_manufacturing_recipes() {
        let server = MockServer::start().await;
        serve_blueprint_index(&server, Some((&server.uri(), BP_ROWS.as_bytes().to_vec()))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        let fetched = client.fetch_blueprints().await.unwrap();
        assert_eq!(fetched.release_id, "R1");
        assert_eq!(fetched.table_version, "bp-version-1");
        assert_eq!(
            fetched.recipes,
            vec![SdeRecipe {
                blueprint_type_id: TypeId::new(681),
                product_type_id: TypeId::new(165),
                product_per_run: 2,
                time_seconds: 600,
                materials: vec![(TypeId::new(38), 86), (TypeId::new(34), 5)],
            }]
        );
        // Reaction only, zero quantity and two products are all skipped, not guessed.
        assert_eq!(fetched.skipped, 3);
    }

    #[tokio::test]
    async fn index_without_blueprints_still_reads_the_catalog() {
        let server = MockServer::start().await;
        serve_blueprint_index(&server, None).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        client.release().await.unwrap();
        assert_eq!(client.blueprints_version().await.unwrap(), None);
    }

    #[tokio::test]
    async fn blueprints_version_names_release_and_table() {
        let server = MockServer::start().await;
        serve_blueprint_index(&server, Some((&server.uri(), Vec::new()))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        assert_eq!(
            client.blueprints_version().await.unwrap(),
            Some(("R1".to_owned(), "bp-version-1".to_owned()))
        );
    }

    #[tokio::test]
    async fn blueprints_on_another_host_are_refused() {
        let server = MockServer::start().await;
        serve_blueprint_index(&server, Some(("http://127.0.0.1:1", Vec::new()))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        assert!(matches!(
            client.blueprints_version().await,
            Err(SdeError::Missing(_))
        ));
    }

    #[tokio::test]
    async fn invalid_blueprint_row_names_its_line() {
        let server = MockServer::start().await;
        let body = format!("{BP_ROWS}not json\n");
        serve_blueprint_index(&server, Some((&server.uri(), body.into_bytes()))).await;
        let client = SdeClient::new(config(&server, 1 << 20)).unwrap();
        assert_eq!(
            client.fetch_blueprints().await.unwrap_err(),
            SdeError::Parse {
                table: "blueprints".into(),
                line: 5
            }
        );
    }
}
