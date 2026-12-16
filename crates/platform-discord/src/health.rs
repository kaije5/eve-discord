//! Gateway connectivity for monitoring (ADR 0026). It says whether the bot is connected to
//! Discord, nothing about whether a user accepts a direct message: a recipient rejection is not
//! a gateway outage.

use std::collections::BTreeMap;
use std::sync::Mutex;

use serenity::gateway::ConnectionStage;

/// Connection state per shard, fed by the gateway's stage updates.
#[derive(Debug, Default)]
pub struct GatewayHealth {
    shards: Mutex<BTreeMap<u32, bool>>,
}

impl GatewayHealth {
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    /// Records a shard's new connection stage. Only a fully connected shard counts as connected;
    /// connecting, handshaking, identifying, resuming and disconnected all count as not.
    pub fn observe(&self, shard: u32, stage: ConnectionStage) {
        // A poisoned lock only means another thread panicked mid-update; the map stays usable.
        self.shards
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .insert(shard, stage == ConnectionStage::Connected);
    }

    /// `None` before the gateway has reported anything, `Some(true)` when every known shard is
    /// connected.
    #[must_use]
    pub fn connected(&self) -> Option<bool> {
        let shards = self
            .shards
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        (!shards.is_empty()).then(|| shards.values().all(|up| *up))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unknown_until_the_gateway_reports() {
        assert_eq!(GatewayHealth::new().connected(), None);
    }

    #[test]
    fn connected_only_when_the_shard_is_fully_connected() {
        let h = GatewayHealth::new();
        for stage in [
            ConnectionStage::Handshake,
            ConnectionStage::Identifying,
            ConnectionStage::Connecting,
            ConnectionStage::Resuming,
            ConnectionStage::Disconnected,
        ] {
            h.observe(0, stage);
            assert_eq!(h.connected(), Some(false), "{stage:?}");
        }
        h.observe(0, ConnectionStage::Connected);
        assert_eq!(h.connected(), Some(true));
        h.observe(0, ConnectionStage::Resuming);
        assert_eq!(h.connected(), Some(false), "a drop is visible again");
    }

    #[test]
    fn every_known_shard_must_be_connected() {
        let h = GatewayHealth::new();
        h.observe(0, ConnectionStage::Connected);
        h.observe(1, ConnectionStage::Disconnected);
        assert_eq!(h.connected(), Some(false));
        h.observe(1, ConnectionStage::Connected);
        assert_eq!(h.connected(), Some(true));
    }
}
