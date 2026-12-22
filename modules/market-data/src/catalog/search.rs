//! Local autocomplete over the imported catalog. Never calls ESI.

use std::collections::HashMap;

use futures_util::future::BoxFuture;
use kernel::{
    CatalogLookup, ItemHit, PortError, RegionHit, RegionId, StationHit, TypeCategories, TypeId,
    TypeVolumes, Volume,
};
use platform_storage::Database;

use crate::postgres::search;

pub struct CatalogSearch {
    db: Database,
}

impl CatalogSearch {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }
}

impl CatalogLookup for CatalogSearch {
    fn items(&self, prefix: &str, limit: u8) -> BoxFuture<'_, Result<Vec<ItemHit>, PortError>> {
        let text = prefix.to_owned();
        Box::pin(async move { Ok(search::items(&self.db, &text, limit).await?) })
    }

    fn regions(&self, prefix: &str, limit: u8) -> BoxFuture<'_, Result<Vec<RegionHit>, PortError>> {
        let text = prefix.to_owned();
        Box::pin(async move { Ok(search::regions(&self.db, &text, limit).await?) })
    }

    fn stations(
        &self,
        prefix: &str,
        region: Option<RegionId>,
        limit: u8,
    ) -> BoxFuture<'_, Result<Vec<StationHit>, PortError>> {
        let text = prefix.to_owned();
        Box::pin(async move { Ok(search::stations(&self.db, &text, region, limit).await?) })
    }

    fn item_name(&self, type_id: TypeId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async move { Ok(search::item_name(&self.db, type_id).await?) })
    }

    fn region_name(&self, region: RegionId) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        Box::pin(async move { Ok(search::region_name(&self.db, region).await?) })
    }

    fn station(&self, station_id: u64) -> BoxFuture<'_, Result<Option<StationHit>, PortError>> {
        Box::pin(async move { Ok(search::station(&self.db, station_id).await?) })
    }
}

impl TypeVolumes for CatalogSearch {
    fn volume(&self, type_id: TypeId) -> BoxFuture<'_, Result<Option<Volume>, PortError>> {
        Box::pin(async move {
            Ok(search::volume_micro_m3(&self.db, type_id)
                .await?
                .map(Volume))
        })
    }
}

impl TypeCategories for CatalogSearch {
    fn categories<'a>(
        &'a self,
        type_ids: &'a [TypeId],
    ) -> BoxFuture<'a, Result<HashMap<TypeId, u32>, PortError>> {
        Box::pin(async move { Ok(search::categories(&self.db, type_ids).await?) })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::catalog::{CatalogImporter, CatalogType};
    use crate::testkit::{catalog, clock, test_db, FakeSource};

    fn ty(id: u32, name: &str, group: Option<u32>) -> CatalogType {
        CatalogType {
            type_id: TypeId::new(id),
            name: name.into(),
            market_group_id: group,
            published: true,
            volume_micro_m3: None,
            category_id: None,
        }
    }

    async fn seeded() -> (crate::testkit::TestDb, CatalogSearch) {
        let t = test_db().await;
        let mut data = catalog("R1");
        data.types.extend([
            ty(100, "Mega Tritanium Crate", Some(1)),
            ty(101, "Pyerite", Some(1)),
            ty(102, "50% Off Coupon", Some(1)),
            ty(103, "Under_score", Some(1)),
            ty(104, "Ünïcode Ore", Some(1)),
        ]);
        let importer = CatalogImporter::new(t.db.clone(), FakeSource::new(data), clock());
        importer.import().await.unwrap();
        let search = CatalogSearch::new(t.db.clone());
        (t, search)
    }

    fn names(hits: &[ItemHit]) -> Vec<&str> {
        hits.iter().map(|h| h.name.as_str()).collect()
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn volume_port_returns_stored_volume_and_none_otherwise() {
        let (_t, s) = seeded().await;
        // Stored with a volume.
        assert_eq!(
            s.volume(TypeId::new(34)).await.unwrap(),
            Some(Volume(10_000))
        );
        // Stored without a volume, not stored at all, and not published: all unknown.
        assert_eq!(s.volume(TypeId::new(25)).await.unwrap(), None);
        assert_eq!(s.volume(TypeId::new(999_999)).await.unwrap(), None);
        assert_eq!(s.volume(TypeId::new(2)).await.unwrap(), None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn category_port_returns_stored_categories_and_omits_unknown_types() {
        let (_t, s) = seeded().await;
        let ids = [
            TypeId::new(34),
            TypeId::new(25),
            TypeId::new(999_999),
            TypeId::new(2),
        ];
        let got = s.categories(&ids).await.unwrap();
        // Stored with a category. Stored without one, not stored at all, and not published:
        // all absent, so the caller never mistakes "unknown" for a category.
        assert_eq!(got, HashMap::from([(TypeId::new(34), 4)]));
        assert!(s.categories(&[]).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn prefix_matches_come_first() {
        let (_t, s) = seeded().await;
        let hits = s.items("trit", 10).await.unwrap();
        assert_eq!(names(&hits), vec!["Tritanium", "Mega Tritanium Crate"]);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn non_marketable_types_are_hidden() {
        let (_t, s) = seeded().await;
        assert!(s.items("corpse", 10).await.unwrap().is_empty());
        // The name is still resolvable by id for display.
        assert_eq!(
            s.item_name(TypeId::new(25)).await.unwrap().as_deref(),
            Some("Corpse Male")
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn regions_and_stations_resolve_by_id() {
        let (_t, s) = seeded().await;
        assert_eq!(
            s.region_name(RegionId::new(10_000_002))
                .await
                .unwrap()
                .as_deref(),
            Some("The Forge")
        );
        assert_eq!(s.region_name(RegionId::new(1)).await.unwrap(), None);
        let jita = s.station(60_003_760).await.unwrap().unwrap();
        assert_eq!(jita.region_id, RegionId::new(10_000_002));
        assert!(jita.name.starts_with("Jita"));
        assert_eq!(s.station(1_000_000_000_001).await.unwrap(), None);
        assert_eq!(s.station(u64::MAX).await.unwrap(), None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn like_wildcards_are_literal() {
        let (_t, s) = seeded().await;
        assert_eq!(
            names(&s.items("%", 10).await.unwrap()),
            vec!["50% Off Coupon"]
        );
        assert_eq!(names(&s.items("_", 10).await.unwrap()), vec!["Under_score"]);
        assert!(s.items("\\", 10).await.unwrap().is_empty());
        assert!(s.items("' OR '1'='1", 10).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn input_is_bounded() {
        let (_t, s) = seeded().await;
        let long = "a".repeat(10_000);
        assert!(s.items(&long, 10).await.unwrap().is_empty());
        // Only the first 64 characters count.
        let padded = format!("trit{}", "x".repeat(10_000));
        assert!(s.items(&padded, 10).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unicode_and_empty_input() {
        let (_t, s) = seeded().await;
        assert_eq!(
            names(&s.items("ünï", 10).await.unwrap()),
            vec!["Ünïcode Ore"]
        );
        let all = s.items("", 25).await.unwrap();
        assert_eq!(all.len(), 6);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn limit_is_clamped_to_25() {
        let t = test_db().await;
        let mut data = catalog("R1");
        for i in 0..40 {
            data.types
                .push(ty(1000 + i, &format!("Item {i:02}"), Some(1)));
        }
        let importer = CatalogImporter::new(t.db.clone(), FakeSource::new(data), clock());
        importer.import().await.unwrap();
        let s = CatalogSearch::new(t.db.clone());
        assert_eq!(s.items("item", 255).await.unwrap().len(), 25);
        assert_eq!(s.items("item", 0).await.unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn regions_and_station_filter_by_region() {
        let (_t, s) = seeded().await;
        let regions = s.regions("the", 5).await.unwrap();
        assert_eq!(regions.len(), 1);
        assert_eq!(regions[0].name, "The Forge");
        let forge = Some(RegionId::new(10_000_002));
        assert_eq!(s.stations("jita", forge, 5).await.unwrap().len(), 1);
        assert!(s
            .stations("jita", Some(RegionId::new(10_000_043)), 5)
            .await
            .unwrap()
            .is_empty());
        assert_eq!(s.stations("jita", None, 5).await.unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn matching_ignores_case_in_ascii_and_unicode() {
        let (_t, s) = seeded().await;
        assert_eq!(names(&s.items("TRIT", 10).await.unwrap())[0], "Tritanium");
        assert_eq!(
            names(&s.items("tRiTaNiUm", 1).await.unwrap()),
            ["Tritanium"]
        );
        assert_eq!(
            names(&s.items("ÜNÏCODE", 10).await.unwrap()),
            ["Ünïcode Ore"]
        );
        let regions = s.regions("THE FORGE", 10).await.unwrap();
        assert_eq!(regions.len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn equal_matches_sort_by_bytes_not_by_the_database_collation() {
        let t = test_db().await;
        let mut data = catalog("R1");
        data.types.extend([
            ty(200, "Zulu Ore", Some(1)),
            ty(201, "Éclair Ore", Some(1)),
            ty(202, "Alpha Ore", Some(1)),
        ]);
        CatalogImporter::new(t.db.clone(), FakeSource::new(data), clock())
            .import()
            .await
            .unwrap();
        let hits = CatalogSearch::new(t.db.clone())
            .items("ore", 10)
            .await
            .unwrap();
        // Every name contains "ore" but none starts with it: byte order puts "é" after "z".
        assert_eq!(names(&hits), ["Alpha Ore", "Zulu Ore", "Éclair Ore"]);
    }
}
