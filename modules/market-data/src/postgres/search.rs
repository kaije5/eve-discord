use std::collections::HashMap;

use kernel::{ItemHit, RegionHit, RegionId, StationHit, TypeId};
use platform_storage::Database;

use crate::MarketError;

/// Longest search text used; longer input is cut.
const MAX_INPUT_CHARS: usize = 64;
const MAX_LIMIT: i64 = 25;

/// LIKE patterns for a search text: `(contains, starts_with)`. `%`, `_` and the escape character
/// in user input are escaped, so they match literally (the queries use `ESCAPE '\'`).
fn patterns(text: &str) -> (String, String) {
    let mut escaped = String::new();
    for c in text
        .chars()
        .take(MAX_INPUT_CHARS)
        .flat_map(char::to_lowercase)
    {
        if matches!(c, '%' | '_' | '\\') {
            escaped.push('\\');
        }
        escaped.push(c);
    }
    (format!("%{escaped}%"), format!("{escaped}%"))
}

fn clamp(limit: u8) -> i64 {
    i64::from(limit).clamp(1, MAX_LIMIT)
}

pub(crate) async fn items(
    db: &Database,
    text: &str,
    limit: u8,
) -> Result<Vec<ItemHit>, MarketError> {
    let (contains, prefix) = patterns(text);
    let rows: Vec<(i64, String)> = sqlx::query_as(
        "SELECT type_id, name FROM market_data_types
         WHERE marketable = 1 AND name_lower LIKE $1 ESCAPE '\\'
         ORDER BY (name_lower LIKE $2 ESCAPE '\\') DESC, name_lower COLLATE \"C\"
         LIMIT $3",
    )
    .bind(contains)
    .bind(prefix)
    .bind(clamp(limit))
    .fetch_all(db.pool())
    .await?;
    rows.into_iter()
        .map(|(id, name)| {
            let id = u32::try_from(id).map_err(|_| MarketError::Storage("bad type id".into()))?;
            Ok(ItemHit {
                type_id: TypeId::new(id),
                name,
            })
        })
        .collect()
}

pub(crate) async fn regions(
    db: &Database,
    text: &str,
    limit: u8,
) -> Result<Vec<RegionHit>, MarketError> {
    let (contains, prefix) = patterns(text);
    let rows: Vec<(i64, String)> = sqlx::query_as(
        "SELECT region_id, name FROM market_data_regions
         WHERE name_lower LIKE $1 ESCAPE '\\'
         ORDER BY (name_lower LIKE $2 ESCAPE '\\') DESC, name_lower COLLATE \"C\"
         LIMIT $3",
    )
    .bind(contains)
    .bind(prefix)
    .bind(clamp(limit))
    .fetch_all(db.pool())
    .await?;
    rows.into_iter()
        .map(|(id, name)| {
            let id = u32::try_from(id).map_err(|_| MarketError::Storage("bad region id".into()))?;
            Ok(RegionHit {
                region_id: RegionId::new(id),
                name,
            })
        })
        .collect()
}

pub(crate) async fn stations(
    db: &Database,
    text: &str,
    region: Option<RegionId>,
    limit: u8,
) -> Result<Vec<StationHit>, MarketError> {
    let (contains, prefix) = patterns(text);
    let rows: Vec<(i64, String, i64)> = sqlx::query_as(
        "SELECT station_id, name, region_id FROM market_data_stations
         WHERE name_lower LIKE $1 ESCAPE '\\' AND ($4::bigint IS NULL OR region_id = $4)
         ORDER BY (name_lower LIKE $2 ESCAPE '\\') DESC, name_lower COLLATE \"C\"
         LIMIT $3",
    )
    .bind(contains)
    .bind(prefix)
    .bind(clamp(limit))
    .bind(region.map(|r| i64::from(r.get())))
    .fetch_all(db.pool())
    .await?;
    rows.into_iter()
        .map(|(id, name, region)| {
            let station_id =
                u64::try_from(id).map_err(|_| MarketError::Storage("bad station id".into()))?;
            let region =
                u32::try_from(region).map_err(|_| MarketError::Storage("bad region id".into()))?;
            Ok(StationHit {
                station_id,
                name,
                region_id: RegionId::new(region),
            })
        })
        .collect()
}

pub(crate) async fn item_name(
    db: &Database,
    type_id: TypeId,
) -> Result<Option<String>, MarketError> {
    Ok(
        sqlx::query_scalar("SELECT name FROM market_data_types WHERE type_id = $1")
            .bind(i64::from(type_id.get()))
            .fetch_optional(db.pool())
            .await?,
    )
}

pub(crate) async fn volume_micro_m3(
    db: &Database,
    type_id: TypeId,
) -> Result<Option<u64>, MarketError> {
    let raw: Option<Option<i64>> =
        sqlx::query_scalar("SELECT volume_micro_m3 FROM market_data_types WHERE type_id = $1")
            .bind(i64::from(type_id.get()))
            .fetch_optional(db.pool())
            .await?;
    // A row with a NULL volume and no row at all both mean "unknown".
    Ok(raw.flatten().and_then(|v| u64::try_from(v).ok()))
}

/// The stored SDE category of each of `type_ids`. A type with no row or no category is left out.
pub(crate) async fn categories(
    db: &Database,
    type_ids: &[TypeId],
) -> Result<HashMap<TypeId, u32>, MarketError> {
    let ids: Vec<i64> = type_ids.iter().map(|t| i64::from(t.get())).collect();
    let rows: Vec<(i64, i64)> = sqlx::query_as(
        "SELECT type_id, category_id FROM market_data_types
         WHERE type_id = ANY($1) AND category_id IS NOT NULL",
    )
    .bind(ids)
    .fetch_all(db.pool())
    .await?;
    Ok(rows
        .into_iter()
        .filter_map(|(type_id, category)| {
            Some((
                TypeId::new(u32::try_from(type_id).ok()?),
                u32::try_from(category).ok()?,
            ))
        })
        .collect())
}

pub(crate) async fn region_name(
    db: &Database,
    region: RegionId,
) -> Result<Option<String>, MarketError> {
    Ok(
        sqlx::query_scalar("SELECT name FROM market_data_regions WHERE region_id = $1")
            .bind(i64::from(region.get()))
            .fetch_optional(db.pool())
            .await?,
    )
}

/// An NPC station by id; `None` for unknown ids, including every id too large for a BIGINT.
pub(crate) async fn station(
    db: &Database,
    station_id: u64,
) -> Result<Option<StationHit>, MarketError> {
    let Ok(id) = i64::try_from(station_id) else {
        return Ok(None);
    };
    let row: Option<(String, i64)> =
        sqlx::query_as("SELECT name, region_id FROM market_data_stations WHERE station_id = $1")
            .bind(id)
            .fetch_optional(db.pool())
            .await?;
    row.map(|(name, region)| {
        let region =
            u32::try_from(region).map_err(|_| MarketError::Storage("bad region id".into()))?;
        Ok(StationHit {
            station_id,
            name,
            region_id: RegionId::new(region),
        })
    })
    .transpose()
}
