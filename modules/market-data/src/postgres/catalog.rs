use kernel::UnixMillis;
use platform_storage::Database;

use crate::catalog::CatalogData;
use crate::MarketError;

pub(crate) async fn stored_fingerprint(db: &Database) -> Result<Option<String>, MarketError> {
    Ok(
        sqlx::query_scalar("SELECT fingerprint FROM market_data_sde_release WHERE id = 1")
            .fetch_optional(db.pool())
            .await?,
    )
}

/// Replaces the catalog in one transaction. Returns the number of types, regions and stations
/// written. Unpublished types are not stored.
pub(crate) async fn replace(
    db: &Database,
    data: &CatalogData,
    now: UnixMillis,
) -> Result<(usize, usize, usize), MarketError> {
    let mut tx = db.begin().await?;
    for clear in [
        "DELETE FROM market_data_types",
        "DELETE FROM market_data_regions",
        "DELETE FROM market_data_stations",
    ] {
        sqlx::query(clear).execute(&mut *tx).await?;
    }
    let mut types = 0;
    for t in data.types.iter().filter(|t| t.published) {
        sqlx::query(
            "INSERT INTO market_data_types
                 (type_id, name, name_lower, market_group_id, marketable, volume_micro_m3,
                  category_id)
             VALUES ($1, $2, $3, $4, $5, $6, $7)",
        )
        .bind(i64::from(t.type_id.get()))
        .bind(&t.name)
        .bind(t.name.to_lowercase())
        .bind(t.market_group_id.map(i64::from))
        .bind(i64::from(t.market_group_id.is_some()))
        .bind(
            t.volume_micro_m3
                .map(|v| {
                    i64::try_from(v).map_err(|_| MarketError::Validation("volume too large".into()))
                })
                .transpose()?,
        )
        .bind(t.category_id.map(i64::from))
        .execute(&mut *tx)
        .await?;
        types += 1;
    }
    for r in &data.regions {
        sqlx::query(
            "INSERT INTO market_data_regions (region_id, name, name_lower) VALUES ($1, $2, $3)",
        )
        .bind(i64::from(r.region_id.get()))
        .bind(&r.name)
        .bind(r.name.to_lowercase())
        .execute(&mut *tx)
        .await?;
    }
    for s in &data.stations {
        let id = i64::try_from(s.station_id)
            .map_err(|_| MarketError::Validation("station id too large".into()))?;
        sqlx::query(
            "INSERT INTO market_data_stations (station_id, name, name_lower, region_id)
             VALUES ($1, $2, $3, $4)",
        )
        .bind(id)
        .bind(&s.name)
        .bind(s.name.to_lowercase())
        .bind(i64::from(s.region_id.get()))
        .execute(&mut *tx)
        .await?;
    }
    sqlx::query(
        "INSERT INTO market_data_sde_release (id, release_id, fingerprint, imported_at)
         VALUES (1, $1, $2, $3)
         ON CONFLICT (id) DO UPDATE SET release_id = excluded.release_id,
             fingerprint = excluded.fingerprint, imported_at = excluded.imported_at",
    )
    .bind(&data.release.id)
    .bind(&data.release.fingerprint)
    .bind(now.as_i64())
    .execute(&mut *tx)
    .await?;
    tx.commit().await?;
    Ok((types, data.regions.len(), data.stations.len()))
}
