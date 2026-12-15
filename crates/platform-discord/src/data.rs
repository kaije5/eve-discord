//! The data every command sees: one service registry shared by all modules, so the composition
//! root can register commands from several modules on one client without modules knowing each
//! other's service types.

use std::any::{Any, TypeId};
use std::collections::HashMap;
use std::sync::Arc;

/// Services by type. Each module's commands fetch their own service with [`BotData::get`].
#[derive(Default)]
pub struct BotData {
    services: HashMap<TypeId, Arc<dyn Any + Send + Sync>>,
}

impl BotData {
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    /// Adds `service`, replacing any earlier one of the same type.
    #[must_use]
    pub fn with<T: Send + Sync + 'static>(mut self, service: Arc<T>) -> Self {
        self.services.insert(TypeId::of::<T>(), service);
        self
    }

    /// The registered service of type `T`, if any.
    #[must_use]
    pub fn get<T: Send + Sync + 'static>(&self) -> Option<Arc<T>> {
        self.services
            .get(&TypeId::of::<T>())
            .and_then(|s| Arc::clone(s).downcast::<T>().ok())
    }
}

/// A command ran without its module's service registered: a wiring mistake in the composition root.
#[derive(Debug, thiserror::Error)]
#[error("service {0} is not registered with the Discord client")]
pub struct MissingService(pub &'static str);

#[cfg(test)]
mod tests {
    use super::*;

    struct A(u8);
    struct B;

    #[test]
    fn services_are_found_by_type() {
        let data = BotData::new().with(Arc::new(A(7)));
        assert_eq!(data.get::<A>().map(|a| a.0), Some(7));
        assert!(data.get::<B>().is_none());
        let data = data.with(Arc::new(A(8)));
        assert_eq!(data.get::<A>().map(|a| a.0), Some(8));
    }
}
