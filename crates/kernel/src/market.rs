//! Ports and data types for shared market data. `modules/market-data` implements them; other
//! modules (alerts) use only these, never the module itself.

use std::time::Duration;

use futures_util::future::BoxFuture;

use crate::{Isk, PortError, RegionId, TypeId, UnixMillis};

/// A shared market: one item in one region (ADR 0008).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct MarketId {
    pub region: RegionId,
    pub type_id: TypeId,
}

/// Which orders count. `NpcStations` excludes player structures (`location_id` of 1e12 or more).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Scope {
    Region,
    NpcStations,
    Location(u64),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum PriceSide {
    Sell,
    Buy,
}

/// How current an observation is against the configured freshness limit.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Freshness {
    Fresh,
    Stale { age: Duration },
    Unavailable,
}

/// The best current price in a scope. `price` is `None` when no matching order exists; that is
/// never a zero price.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct PriceObservation {
    pub price: Option<Isk>,
    pub observed_at: Option<UnixMillis>,
    pub freshness: Freshness,
}

/// A volume-weighted regional average over complete UTC days.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct BaselineView {
    pub average: Isk,
    pub days_used: u32,
    pub total_volume: u64,
    pub window_days: u32,
}

/// Declares interest in a market. Each `acquire` is paired with one `release` by the caller; the
/// provider counts demand and stops collecting at zero.
pub trait MarketDemand: Send + Sync {
    fn acquire(&self, market: MarketId) -> BoxFuture<'_, Result<(), PortError>>;
    fn release(&self, market: MarketId) -> BoxFuture<'_, Result<(), PortError>>;
}

/// Read access to collected market data.
pub trait MarketView: Send + Sync {
    fn price(
        &self,
        market: MarketId,
        scope: Scope,
        side: PriceSide,
    ) -> BoxFuture<'_, Result<PriceObservation, PortError>>;

    fn baseline(
        &self,
        market: MarketId,
        window_days: u32,
    ) -> BoxFuture<'_, Result<Option<BaselineView>, PortError>>;
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ItemHit {
    pub type_id: TypeId,
    pub name: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RegionHit {
    pub region_id: RegionId,
    pub name: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StationHit {
    pub station_id: u64,
    pub name: String,
    pub region_id: RegionId,
}

/// Local autocomplete over imported static data. Never calls ESI.
pub trait CatalogLookup: Send + Sync {
    fn items(&self, prefix: &str, limit: u8) -> BoxFuture<'_, Result<Vec<ItemHit>, PortError>>;
    fn regions(&self, prefix: &str, limit: u8) -> BoxFuture<'_, Result<Vec<RegionHit>, PortError>>;
    fn stations(
        &self,
        prefix: &str,
        region: Option<RegionId>,
        limit: u8,
    ) -> BoxFuture<'_, Result<Vec<StationHit>, PortError>>;
    fn item_name(&self, type_id: TypeId) -> BoxFuture<'_, Result<Option<String>, PortError>>;
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::ErrorCategory;

    struct Fake;

    impl MarketDemand for Fake {
        fn acquire(&self, _m: MarketId) -> BoxFuture<'_, Result<(), PortError>> {
            Box::pin(async { Ok(()) })
        }
        fn release(&self, _m: MarketId) -> BoxFuture<'_, Result<(), PortError>> {
            Box::pin(async { Err(PortError::new(ErrorCategory::PermanentInfra, "x")) })
        }
    }

    impl MarketView for Fake {
        fn price(
            &self,
            _m: MarketId,
            _s: Scope,
            _side: PriceSide,
        ) -> BoxFuture<'_, Result<PriceObservation, PortError>> {
            Box::pin(async {
                Ok(PriceObservation {
                    price: None,
                    observed_at: None,
                    freshness: Freshness::Unavailable,
                })
            })
        }
        fn baseline(
            &self,
            _m: MarketId,
            _w: u32,
        ) -> BoxFuture<'_, Result<Option<BaselineView>, PortError>> {
            Box::pin(async { Ok(None) })
        }
    }

    #[tokio::test]
    async fn ports_are_object_safe_and_callable() {
        let market = MarketId {
            region: RegionId::new(10_000_002),
            type_id: TypeId::new(34),
        };
        let demand: Box<dyn MarketDemand> = Box::new(Fake);
        assert!(demand.acquire(market).await.is_ok());
        assert!(demand.release(market).await.is_err());
        let view: Box<dyn MarketView> = Box::new(Fake);
        let obs = view
            .price(market, Scope::Region, PriceSide::Sell)
            .await
            .unwrap();
        assert_eq!(obs.price, None);
        assert_eq!(obs.freshness, Freshness::Unavailable);
    }
}

/// Published (through the outbox) when a market has a new complete snapshot. Consumers evaluate
/// against it and must tolerate duplicates.
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct MarketSnapshotUpdated {
    pub region_id: u32,
    pub type_id: u32,
    pub observed_at: UnixMillis,
}

impl crate::Job for MarketSnapshotUpdated {
    const JOB_TYPE: &'static str = "MarketSnapshotUpdated";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: crate::Queue = crate::Queue::AlertsEvaluate;
}

/// Published when a market's historical baselines were recomputed (at most once per UTC day).
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub struct MarketBaselineUpdated {
    pub region_id: u32,
    pub type_id: u32,
    pub utc_day: i32,
}

impl crate::Job for MarketBaselineUpdated {
    const JOB_TYPE: &'static str = "MarketBaselineUpdated";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: crate::Queue = crate::Queue::AlertsEvaluate;
}

#[cfg(test)]
mod event_tests {
    use super::*;
    use crate::{JobEnvelope, ManualClock, Queue};
    use uuid::Uuid;

    #[test]
    fn events_round_trip_through_an_envelope_on_the_evaluation_queue() {
        let event = MarketSnapshotUpdated {
            region_id: 10_000_002,
            type_id: 34,
            observed_at: UnixMillis(5),
        };
        let now = ManualClock::new(UnixMillis(1));
        let envelope = JobEnvelope::new(
            &event,
            "snapshot:1:5",
            Uuid::new_v4(),
            crate::Clock::now(&now),
            UnixMillis(1),
        )
        .unwrap();
        assert_eq!(envelope.job_type, "MarketSnapshotUpdated");
        assert_eq!(envelope.decode::<MarketSnapshotUpdated>().unwrap(), event);
        assert_eq!(
            <MarketSnapshotUpdated as crate::Job>::QUEUE,
            Queue::AlertsEvaluate
        );
        assert_eq!(
            <MarketBaselineUpdated as crate::Job>::QUEUE,
            Queue::AlertsEvaluate
        );
        assert!(envelope.decode::<MarketBaselineUpdated>().is_err());
    }
}
