//! Adapters that let the planning module read other modules through `kernel` ports only.

use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    DeliveredLine, ErrorCategory, Leg, PortError, TripConsole, TripDeliveries, WorkspaceId,
};

/// Delivered trip return lines, read through the trip console. Trips are listed and read one
/// by one: a personal workspace holds few, and the console enforces the workspace boundary.
pub struct TripDeliveryReader {
    trips: Arc<dyn TripConsole>,
}

impl TripDeliveryReader {
    #[must_use]
    pub fn new(trips: Arc<dyn TripConsole>) -> Self {
        Self { trips }
    }
}

fn port(error: impl std::fmt::Display) -> PortError {
    PortError::new(ErrorCategory::TransientInfra, error.to_string())
}

impl TripDeliveries for TripDeliveryReader {
    fn delivered<'a>(
        &'a self,
        w: &'a WorkspaceId,
        ref_prefix: &'a str,
    ) -> BoxFuture<'a, Result<Vec<DeliveredLine>, PortError>> {
        Box::pin(async move {
            let mut out = Vec::new();
            for summary in self.trips.list(w).await.map_err(port)? {
                let trip = self.trips.get(w, &summary.id).await.map_err(port)?;
                out.extend(
                    trip.lines
                        .into_iter()
                        .filter(|l| l.leg == Leg::Return)
                        .filter(|l| l.requirement_ref.starts_with(ref_prefix))
                        .map(|l| DeliveredLine {
                            line_id: l.id,
                            requirement_ref: l.requirement_ref,
                            type_id: l.type_id,
                            planned: l.quantity,
                            delivered: l.delivered,
                        }),
                );
            }
            Ok(out)
        })
    }
}

/// Used when logistics is switched off: no trip can carry a requirement, so nothing is delivered.
pub struct NoTrips;

impl TripDeliveries for NoTrips {
    fn delivered<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _ref_prefix: &'a str,
    ) -> BoxFuture<'a, Result<Vec<DeliveredLine>, PortError>> {
        Box::pin(async { Ok(Vec::new()) })
    }
}
