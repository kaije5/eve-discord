//! The features and sync sources modules registered. Production wiring registers none until a
//! module (P03 onward) adds its source.

use std::sync::Arc;

use kernel::{FeatureOffer, SyncSource};

pub struct FeatureRegistry {
    sources: Vec<Arc<dyn SyncSource>>,
    cleanup_only: Vec<Arc<dyn SyncSource>>,
}

impl FeatureRegistry {
    #[must_use]
    pub fn new(sources: Vec<Arc<dyn SyncSource>>) -> Self {
        Self {
            sources,
            cleanup_only: Vec::new(),
        }
    }

    #[must_use]
    pub fn all(&self) -> &[Arc<dyn SyncSource>] {
        &self.sources
    }

    /// Adds a source after construction, so a module wired later in the composition root can
    /// register without the caller rebuilding the list.
    #[must_use]
    pub fn with_source(mut self, source: Arc<dyn SyncSource>) -> Self {
        self.sources.push(source);
        self
    }

    /// Keeps cleanup available for a feature that cannot offer consent or run syncs.
    #[must_use]
    pub fn with_cleanup_only(mut self, source: Arc<dyn SyncSource>) -> Self {
        self.cleanup_only.push(source);
        self
    }

    pub(crate) fn sources_to_purge<'a>(
        &'a self,
        features: &'a [String],
    ) -> impl Iterator<Item = &'a Arc<dyn SyncSource>> {
        self.sources
            .iter()
            .chain(&self.cleanup_only)
            .filter(move |s| features.iter().any(|f| f == s.spec().feature.id))
    }

    /// The scopes of `feature`, or `None` when no source registered it.
    #[must_use]
    pub fn feature_scopes(&self, feature: &str) -> Option<&'static [&'static str]> {
        self.sources
            .iter()
            .map(|s| s.spec().feature)
            .find(|f| f.id == feature)
            .map(|f| f.scopes)
    }

    /// Every registered feature once, sorted by id.
    #[must_use]
    pub fn offers(&self) -> Vec<FeatureOffer> {
        let mut offers: Vec<FeatureOffer> = Vec::new();
        for source in &self.sources {
            let feature = source.spec().feature;
            if offers.iter().all(|o| o.id != feature.id) {
                offers.push(FeatureOffer {
                    id: feature.id.to_owned(),
                    scopes: feature.scopes.iter().map(|s| (*s).to_owned()).collect(),
                });
            }
        }
        offers.sort_by(|a, b| a.id.cmp(&b.id));
        offers
    }

    /// The sorted union of the scopes of `features`; `None` if the list is empty or names a
    /// feature nobody registered.
    #[must_use]
    pub fn scopes_for(&self, features: &[String]) -> Option<Vec<String>> {
        if features.is_empty() {
            return None;
        }
        let mut scopes = Vec::new();
        for feature in features {
            for scope in self.feature_scopes(feature)? {
                scopes.push((*scope).to_owned());
            }
        }
        scopes.sort();
        scopes.dedup();
        Some(scopes)
    }

    /// The sources that belong to any of `features`.
    #[must_use]
    pub fn sources_for(&self, features: &[String]) -> Vec<Arc<dyn SyncSource>> {
        self.sources
            .iter()
            .filter(|s| features.iter().any(|f| f == s.spec().feature.id))
            .cloned()
            .collect()
    }
}
