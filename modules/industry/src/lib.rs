//! Industry module (P07): manufacturing plans, blueprint run limits, exact material rounding and
//! job state. Stock is reached through the `kernel` inventory port only; this crate never imports
//! another module. `rules` is pure and knows no PostgreSQL, Discord or HTTP types.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

pub mod rules;

mod attention;
mod eraser;
mod fill;
mod fill_store;
mod reference;
mod service;
mod sources;
mod store;

pub use attention::IndustryAttention;
pub use eraser::IndustryEraser;
pub use fill::{FillSettings, IndustryFillService};
pub use reference::{
    CostFeed, CostOutcome, CostRefresh, EsiCostFeed, RecipeFeed, RecipeOutcome, RecipeSync,
    SdeRecipeFeed,
};
pub use service::{IndustryService, IndustrySettings};
pub use sources::{
    EsiIndustryApi, EsiSkillsApi, IndustryApi, IndustrySource, SkillsApi, SkillsSource,
    INDUSTRY_FEATURE, SKILLS_FEATURE,
};
pub use store::IndustryStore;

#[cfg(test)]
mod e2e_tests;
#[cfg(test)]
mod eraser_tests;
#[cfg(test)]
mod fill_store_tests;
#[cfg(test)]
mod fill_tests;
#[cfg(test)]
mod service_tests;
#[cfg(test)]
mod testkit;
