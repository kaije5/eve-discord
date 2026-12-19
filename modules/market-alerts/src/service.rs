//! Alert management use cases: create, list, pause, resume, delete. Every call is scoped to the
//! calling Discord user; another user's alert id behaves exactly like a missing one.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    BaselineView, CatalogLookup, Clock, CommandAdmission, DiscordUserId, Isk, JobEnvelope,
    MarketView, NotificationPermission, NotificationPolicy, PortError, PriceObservation, Scope,
    UnixMillis,
};
use platform_storage::{outbox, Database, StorageError};
use rust_decimal::Decimal;
use uuid::Uuid;

use crate::demand::DemandSync;
use crate::domain::{deviation_percent, Threshold};
use crate::jobs::EvaluateMarketAlerts;
use crate::model::{holder_key, AlertId, AlertSpec, Delivery, Status, StoredAlert};
use crate::{store, AlertError};

/// Location ids from here up are player structures (not in the static data).
const FIRST_STRUCTURE_ID: u64 = 1_000_000_000_000;

#[derive(Debug, Clone)]
pub struct AlertSettings {
    pub cooldown: Duration,
    pub max_alerts_per_user: u32,
    /// Averaging windows users may choose, in days.
    pub periods_days: Vec<u32>,
    /// Region used when a command omits one (The Forge by default).
    pub default_region: kernel::RegionId,
}

/// What `/eve-list-alerts` shows for one alert.
#[derive(Debug, Clone, PartialEq)]
pub struct AlertSummary {
    pub alert: StoredAlert,
    pub item_name: String,
    pub region_name: String,
    /// The station name, or `None` for a player structure or non-location scope.
    pub location_name: Option<String>,
    pub price: PriceObservation,
    pub baseline: Option<BaselineView>,
    pub deviation: Option<Decimal>,
    /// When the alert last triggered and what happened to that notification.
    pub last_trigger: Option<(UnixMillis, Delivery)>,
}

pub struct AlertService {
    db: Database,
    demand: Arc<DemandSync>,
    catalog: Arc<dyn CatalogLookup>,
    view: Arc<dyn MarketView>,
    admission: Arc<dyn CommandAdmission>,
    policy: Arc<dyn NotificationPolicy>,
    clock: Arc<dyn Clock>,
    settings: AlertSettings,
}

/// The ports the service uses.
pub struct AlertPorts {
    pub demand: Arc<DemandSync>,
    pub catalog: Arc<dyn CatalogLookup>,
    pub view: Arc<dyn MarketView>,
    pub admission: Arc<dyn CommandAdmission>,
    pub policy: Arc<dyn NotificationPolicy>,
}

impl AlertService {
    #[must_use]
    pub fn new(
        db: Database,
        ports: AlertPorts,
        clock: Arc<dyn Clock>,
        settings: AlertSettings,
    ) -> Self {
        Self {
            db,
            demand: ports.demand,
            catalog: ports.catalog,
            view: ports.view,
            admission: ports.admission,
            policy: ports.policy,
            clock,
            settings,
        }
    }

    /// Whether the user's notifications would be sent now, for command replies.
    pub async fn permission(
        &self,
        owner: DiscordUserId,
    ) -> Result<NotificationPermission, AlertError> {
        Ok(self.policy.permission(owner).await?)
    }

    #[must_use]
    pub fn now(&self) -> UnixMillis {
        self.clock.now()
    }

    #[must_use]
    pub fn settings(&self) -> &AlertSettings {
        &self.settings
    }

    #[must_use]
    pub fn catalog(&self) -> &dyn CatalogLookup {
        self.catalog.as_ref()
    }

    /// Counts one command against the shared per-user limit.
    pub fn admit_command(&self, user: DiscordUserId) -> Result<(), AlertError> {
        if self.admission.admit(user) {
            Ok(())
        } else {
            Err(AlertError::RateLimited)
        }
    }

    async fn validate(&self, spec: &AlertSpec) -> Result<(), AlertError> {
        if let Threshold::Percentage { days, .. } = spec.threshold {
            if !self.settings.periods_days.contains(&days) {
                let list = self
                    .settings
                    .periods_days
                    .iter()
                    .map(|d| format!("{d}d"))
                    .collect::<Vec<_>>()
                    .join(", ");
                return Err(AlertError::Validation(format!(
                    "Choose one of the supported periods: {list}."
                )));
            }
        }
        if self.catalog.item_name(spec.market.type_id).await?.is_none() {
            return Err(AlertError::Validation(
                "Unknown item. Pick one from the suggestions.".into(),
            ));
        }
        if self
            .catalog
            .region_name(spec.market.region)
            .await?
            .is_none()
        {
            return Err(AlertError::Validation(
                "Unknown region. Pick one from the suggestions.".into(),
            ));
        }
        if let Scope::Location(id) = spec.scope {
            if id == 0 {
                return Err(AlertError::Validation("Unknown station.".into()));
            }
            if id < FIRST_STRUCTURE_ID {
                match self.catalog.station(id).await? {
                    Some(station) if station.region_id == spec.market.region => {}
                    Some(_) => {
                        return Err(AlertError::Validation(
                            "That station is not in the chosen region.".into(),
                        ))
                    }
                    None => {
                        return Err(AlertError::Validation(
                            "Unknown station. Pick one from the suggestions.".into(),
                        ))
                    }
                }
            }
        }
        Ok(())
    }

    /// Creates an active alert, holds its market and queues a first evaluation, so a condition
    /// that already holds triggers once (ADR 0010).
    pub async fn create(
        &self,
        owner: DiscordUserId,
        spec: AlertSpec,
    ) -> Result<AlertId, AlertError> {
        self.validate(&spec).await?;
        let max = self.settings.max_alerts_per_user;
        {
            let mut conn = self.db.pool().acquire().await?;
            if store::count_held(&mut conn, owner).await? >= max {
                return Err(AlertError::LimitReached(max));
            }
        }
        let demand_key = Uuid::new_v4().simple().to_string();
        let holder = holder_key(&demand_key);
        // Hold first: it validates the market, and a hold without an alert is removed at the
        // next start, while an alert without a hold would not be collected.
        self.demand.port().hold(holder.clone(), spec.market).await?;
        match self.insert(owner, &demand_key, &spec, max).await {
            Ok(Some(id)) => Ok(id),
            Ok(None) => {
                self.release_quietly(holder).await;
                Err(AlertError::LimitReached(max))
            }
            Err(error) => {
                self.release_quietly(holder).await;
                Err(error)
            }
        }
    }

    async fn release_quietly(&self, holder: String) {
        if let Err(error) = self.demand.port().release(holder).await {
            tracing::warn!(error = %error, "releasing an unused market hold failed; start-up reconcile removes it");
        }
    }

    async fn insert(
        &self,
        owner: DiscordUserId,
        demand_key: &str,
        spec: &AlertSpec,
        max: u32,
    ) -> Result<Option<AlertId>, AlertError> {
        let now = self.clock.now();
        let cooldown = u64::try_from(self.settings.cooldown.as_millis()).unwrap_or(u64::MAX);
        let mut tx = self.db.begin().await?;
        let Some(id) = store::insert(&mut tx, owner, demand_key, spec, cooldown, max, now).await?
        else {
            return Ok(None);
        };
        enqueue_evaluation(&mut tx, spec, &format!("alert-created:{}", id.0), now).await?;
        tx.commit().await.map_err(StorageError::from)?;
        Ok(Some(id))
    }

    /// The caller's alerts with current market data, in id order.
    pub async fn list(&self, owner: DiscordUserId) -> Result<Vec<AlertSummary>, AlertError> {
        let mut conn = self.db.pool().acquire().await?;
        let alerts = store::by_owner(&mut conn, owner).await?;
        let mut details = Vec::with_capacity(alerts.len());
        for alert in alerts {
            let last_trigger = store::last_trigger(&mut conn, alert.id).await?;
            details.push((alert, last_trigger));
        }
        drop(conn);
        let mut out = Vec::with_capacity(details.len());
        for (alert, last_trigger) in details {
            out.push(self.describe(alert, last_trigger).await?);
        }
        Ok(out)
    }

    pub(crate) async fn summary(
        &self,
        user: DiscordUserId,
        id: AlertId,
    ) -> Result<AlertSummary, AlertError> {
        let mut conn = self.db.pool().acquire().await?;
        let alert = store::get(&mut conn, id)
            .await?
            .filter(|a| a.owner == user && a.status != Status::Deleted)
            .ok_or(AlertError::NotFound)?;
        let last = store::last_trigger(&mut conn, id).await?;
        drop(conn);
        self.describe(alert, last).await
    }

    async fn describe(
        &self,
        alert: StoredAlert,
        last_trigger: Option<(UnixMillis, Delivery)>,
    ) -> Result<AlertSummary, AlertError> {
        let spec = &alert.spec;
        let item_name = self
            .catalog
            .item_name(spec.market.type_id)
            .await?
            .unwrap_or_else(|| format!("item {}", spec.market.type_id.get()));
        let region_name = self
            .catalog
            .region_name(spec.market.region)
            .await?
            .unwrap_or_else(|| format!("region {}", spec.market.region.get()));
        let location_name = match spec.scope {
            Scope::Location(id) => self.catalog.station(id).await?.map(|s| s.name),
            _ => None,
        };
        let price = self.view.price(spec.market, spec.scope, spec.side).await?;
        let baseline = match spec.threshold.window_days() {
            Some(days) => self.view.baseline(spec.market, days).await?,
            None => None,
        };
        let deviation = match (price.price, baseline) {
            (Some(p), Some(b)) => deviation_percent(p, b.average),
            _ => None,
        };
        Ok(AlertSummary {
            alert,
            item_name,
            region_name,
            location_name,
            price,
            baseline,
            deviation,
            last_trigger,
        })
    }

    pub(crate) async fn sent_alert(
        &self,
        user: DiscordUserId,
        event: i64,
    ) -> Result<AlertId, AlertError> {
        store::notifications::sent_alert(&self.db, user, event).await
    }

    pub(crate) async fn pause_from_notification(
        &self,
        user: DiscordUserId,
        id: AlertId,
        event: i64,
    ) -> Result<(), AlertError> {
        self.change(user, id, &[Status::Active], Status::Paused, Some(event))
            .await
    }

    async fn change(
        &self,
        owner: DiscordUserId,
        id: AlertId,
        from: &[Status],
        to: Status,
        source_event: Option<i64>,
    ) -> Result<(), AlertError> {
        let now = self.clock.now();
        let mut tx = self.db.begin().await?;
        // First lock of the transaction: an evaluation of this alert, which updates the same row
        // before it writes a crossing, waits here and then finds the new status.
        store::lock_alert(&mut tx, id).await?;
        if let Some(event) = source_event {
            store::notifications::validate_pause(&mut tx, id, event).await?;
        }
        let before = store::transition(&mut tx, owner, id, from, to, now).await?;
        match before {
            None => return Err(AlertError::NotFound),
            Some(Status::Active) if to == Status::Active => {
                // A previous resume may have committed before its hold failed.
                tx.commit().await.map_err(StorageError::from)?;
                return self.demand.sync(id).await;
            }
            Some(status) if !from.contains(&status) => {
                return Err(AlertError::WrongState(status.as_str()))
            }
            Some(_) => {}
        }
        if matches!(to, Status::Paused | Status::Deleted) {
            store::notifications::cancel(&mut tx, id).await?;
        }
        if to == Status::Active {
            if let Some(alert) = store::get(&mut tx, id).await? {
                let key = format!("alert-resumed:{}:{}", id.0, alert.version);
                enqueue_evaluation(&mut tx, &alert.spec, &key, now).await?;
            }
        }
        tx.commit().await.map_err(StorageError::from)?;
        self.demand.sync(id).await
    }

    /// Stops evaluating an active alert and releases its market.
    pub async fn pause(&self, owner: DiscordUserId, id: AlertId) -> Result<(), AlertError> {
        self.change(owner, id, &[Status::Active], Status::Paused, None)
            .await
    }

    /// Re-activates a paused alert: it is re-armed and evaluated now.
    pub async fn resume(&self, owner: DiscordUserId, id: AlertId) -> Result<(), AlertError> {
        self.change(owner, id, &[Status::Paused], Status::Active, None)
            .await
    }

    /// Removes an alert from the user's configuration. Its events are kept until retention.
    pub async fn delete(&self, owner: DiscordUserId, id: AlertId) -> Result<(), AlertError> {
        self.change(
            owner,
            id,
            &[Status::Active, Status::Paused, Status::Completed],
            Status::Deleted,
            None,
        )
        .await
    }

    pub async fn active_count(&self, owner: DiscordUserId) -> Result<u32, AlertError> {
        let mut conn = self.db.pool().acquire().await?;
        store::count_active(&mut conn, owner).await
    }

    /// Owned alerts for autocomplete: id and a short label.
    pub async fn choices(
        &self,
        owner: DiscordUserId,
    ) -> Result<Vec<(AlertId, String)>, AlertError> {
        let mut conn = self.db.pool().acquire().await?;
        let alerts = store::by_owner(&mut conn, owner).await?;
        drop(conn);
        let mut out = Vec::with_capacity(alerts.len());
        for alert in alerts {
            let name = self
                .catalog
                .item_name(alert.spec.market.type_id)
                .await?
                .unwrap_or_default();
            out.push((
                alert.id,
                format!("#{} {} ({})", alert.id.0, name, alert.status.as_str()),
            ));
        }
        Ok(out)
    }
}

pub(crate) async fn enqueue_evaluation(
    conn: &mut platform_storage::Connection,
    spec: &AlertSpec,
    key: &str,
    now: UnixMillis,
) -> Result<(), AlertError> {
    let job = EvaluateMarketAlerts::new(spec.market);
    let envelope = JobEnvelope::new(&job, key, Uuid::new_v4(), now, now)
        .map_err(|e| AlertError::Storage(e.to_string()))?;
    outbox::enqueue(
        conn,
        <EvaluateMarketAlerts as kernel::Job>::JOB_TYPE,
        <EvaluateMarketAlerts as kernel::Job>::QUEUE,
        &envelope,
        now,
    )
    .await?;
    Ok(())
}

/// The active-alert count for account screens. Needs only the database, so the accounts service
/// can be built before the alert service (which depends on accounts for admission and consent).
pub struct AlertCounter(pub Database);

impl AlertCounter {
    /// The active alerts of one Discord user, the key market alerts are stored under. The
    /// composition root maps a workspace to its Discord user and calls this.
    pub async fn active_for_user(&self, user: DiscordUserId) -> Result<u32, PortError> {
        let mut conn =
            self.0.pool().acquire().await.map_err(|e| {
                PortError::new(kernel::ErrorCategory::TransientInfra, e.to_string())
            })?;
        store::count_active(&mut conn, user)
            .await
            .map_err(|e| PortError::new(e.category(), e.to_string()))
    }
}

/// Formats ISK with thousands separators, for messages.
#[must_use]
pub fn format_isk(isk: Isk) -> String {
    let text = isk.to_string();
    let (whole, cents) = text.split_once('.').unwrap_or((&text, "00"));
    let mut grouped = String::new();
    for (i, c) in whole.chars().enumerate() {
        if i > 0 && (whole.len() - i) % 3 == 0 {
            grouped.push(',');
        }
        grouped.push(c);
    }
    format!("{grouped}.{cents} ISK")
}
