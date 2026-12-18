//! Ports the obligations module (P04) consumes from other modules. Each is implemented by the
//! module that owns the data and connected in the composition root (ADR 0031).

use futures_util::future::BoxFuture;

use crate::{
    DiscordUserId, EveCharacterId, Freshness, Isk, PortError, TypeId, UnixMillis, WorkspaceId,
};

/// One price level of an order book side: the units offered or wanted at exactly this price.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct DepthLevel {
    pub price: Isk,
    pub volume: u64,
}

/// Whether a quote exists, and if not why.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DepthState {
    /// The location is not an NPC station of the static data (a structure, or an unknown id), so
    /// its region and market cannot be named.
    UnknownLocation,
    /// The market is known but no complete snapshot of it has been collected.
    NotCollected,
    Quoted,
}

/// The collected order ladders of one item at one location. `asks` are sell orders, cheapest
/// first; `bids` are buy orders, highest first. Only the best levels are kept: a `true`
/// `*_truncated` means more units exist beyond the last level at worse prices, so a quantity
/// larger than the ladder is partly unpriced, never priced at the last level. Buy orders that
/// require a minimum volume above one are left out, so bids are a lower bound.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct DepthQuote {
    pub state: DepthState,
    pub observed_at: Option<UnixMillis>,
    pub freshness: Freshness,
    pub asks: Vec<DepthLevel>,
    pub bids: Vec<DepthLevel>,
    pub asks_truncated: bool,
    pub bids_truncated: bool,
}

impl DepthQuote {
    /// A quote that carries no prices.
    #[must_use]
    pub fn without_prices(state: DepthState) -> Self {
        Self {
            state,
            observed_at: None,
            freshness: Freshness::Unavailable,
            asks: Vec::new(),
            bids: Vec::new(),
            asks_truncated: false,
            bids_truncated: false,
        }
    }
}

/// Order depth from shared market data. Never calls ESI and never starts collection; demand is
/// declared through `MarketDemand`.
pub trait MarketDepth: Send + Sync {
    fn depth(
        &self,
        location_id: u64,
        type_id: TypeId,
    ) -> BoxFuture<'_, Result<DepthQuote, PortError>>;
}

/// When a character's assets were last observed, as inventory knows it.
pub trait AssetObservations: Send + Sync {
    /// The observation time of the character's latest complete asset snapshot (the time ESI
    /// generated the list, or the commit time when ESI sent none). `None` when the workspace has
    /// no snapshot of that character.
    fn latest<'a>(
        &'a self,
        w: &'a WorkspaceId,
        c: EveCharacterId,
    ) -> BoxFuture<'a, Result<Option<UnixMillis>, PortError>>;
}

/// The Discord user attached to a workspace, for private reminders.
pub trait WorkspaceDiscord: Send + Sync {
    /// `None` when no Discord user is attached.
    fn discord_user<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Option<DiscordUserId>, PortError>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    struct Fake;

    impl MarketDepth for Fake {
        fn depth(&self, _l: u64, _t: TypeId) -> BoxFuture<'_, Result<DepthQuote, PortError>> {
            Box::pin(async { Ok(DepthQuote::without_prices(DepthState::NotCollected)) })
        }
    }

    #[tokio::test]
    async fn depth_port_is_object_safe_and_no_quote_carries_no_price() {
        let port: Box<dyn MarketDepth> = Box::new(Fake);
        let quote = port.depth(60_003_760, TypeId::new(34)).await.unwrap();
        assert_eq!(quote.state, DepthState::NotCollected);
        assert!(quote.asks.is_empty() && quote.bids.is_empty());
        assert_eq!(quote.freshness, Freshness::Unavailable);
    }
}
