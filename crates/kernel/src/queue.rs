/// A job queue. Each maps to one Redis stream (master prompt §13).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Queue {
    MarketOrders,
    MarketHistory,
    AlertsEvaluate,
    Notifications,
    AuthRefresh,
    StaticData,
    Maintenance,
}

impl Queue {
    pub const ALL: [Queue; 7] = [
        Queue::MarketOrders,
        Queue::MarketHistory,
        Queue::AlertsEvaluate,
        Queue::Notifications,
        Queue::AuthRefresh,
        Queue::StaticData,
        Queue::Maintenance,
    ];

    /// Stream name without the environment namespace.
    #[must_use]
    pub fn stream_suffix(self) -> &'static str {
        match self {
            Self::MarketOrders => "jobs:market:orders",
            Self::MarketHistory => "jobs:market:history",
            Self::AlertsEvaluate => "jobs:alerts:evaluate",
            Self::Notifications => "jobs:notifications",
            Self::AuthRefresh => "jobs:auth:refresh",
            Self::StaticData => "jobs:static-data",
            Self::Maintenance => "jobs:maintenance",
        }
    }

    #[must_use]
    pub fn from_suffix(name: &str) -> Option<Queue> {
        Self::ALL.into_iter().find(|q| q.stream_suffix() == name)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn queue_names_match_spec() {
        let expected = [
            (Queue::MarketOrders, "jobs:market:orders"),
            (Queue::MarketHistory, "jobs:market:history"),
            (Queue::AlertsEvaluate, "jobs:alerts:evaluate"),
            (Queue::Notifications, "jobs:notifications"),
            (Queue::AuthRefresh, "jobs:auth:refresh"),
            (Queue::StaticData, "jobs:static-data"),
            (Queue::Maintenance, "jobs:maintenance"),
        ];
        assert_eq!(Queue::ALL.len(), expected.len());
        for (q, name) in expected {
            assert_eq!(q.stream_suffix(), name);
            assert_eq!(Queue::from_suffix(name), Some(q));
        }
        assert_eq!(Queue::from_suffix("jobs:dead-letter"), None);
    }
}
