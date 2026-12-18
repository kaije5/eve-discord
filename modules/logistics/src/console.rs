//! `kernel::TripConsole` over the service: one implementation for the web layer and Discord.

use futures_util::future::BoxFuture;
use kernel::{
    Channel, DiscordUserId, ExitReport, HoldSpec, NewLine, NewTrip, Suggestion, TripConsole,
    TripEdit, TripError, TripSummary, TripView, WorkspaceId,
};

use crate::TripService;

type Reply<'a, T> = BoxFuture<'a, Result<T, TripError>>;

impl TripConsole for TripService {
    fn list<'a>(&'a self, w: &'a WorkspaceId) -> Reply<'a, Vec<TripSummary>> {
        Box::pin(TripService::list(self, w))
    }
    fn get<'a>(&'a self, w: &'a WorkspaceId, trip: &'a str) -> Reply<'a, TripView> {
        Box::pin(TripService::get(self, w, trip))
    }
    fn create<'a>(&'a self, w: &'a WorkspaceId, new: NewTrip) -> Reply<'a, TripView> {
        Box::pin(TripService::create(self, w, new))
    }
    fn edit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        edit: TripEdit,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::edit(self, w, trip, version, edit))
    }
    fn add_hold<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        hold: HoldSpec,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::add_hold(self, w, trip, version, hold))
    }
    fn remove_hold<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        hold: &'a str,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::remove_hold(self, w, trip, version, hold))
    }
    fn report_exit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        exit: ExitReport,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::report_exit(self, w, trip, version, exit))
    }
    fn add_line<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        line: NewLine,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::add_line(self, w, trip, version, line))
    }
    fn remove_line<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
        line: &'a str,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::remove_line(self, w, trip, version, line))
    }
    fn allocate<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::allocate(self, w, trip, version))
    }
    fn collect<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        expected: u64,
        target: u64,
        channel: Channel,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::collect(
            self, w, line, expected, target, channel,
        ))
    }
    fn deliver<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        expected: u64,
        target: u64,
        channel: Channel,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::deliver(
            self, w, line, expected, target, channel,
        ))
    }
    fn resolve<'a>(
        &'a self,
        w: &'a WorkspaceId,
        line: &'a str,
        expected: u64,
        target: u64,
        lost: bool,
        channel: Channel,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::resolve(
            self, w, line, expected, target, lost, channel,
        ))
    }
    fn cancel<'a>(
        &'a self,
        w: &'a WorkspaceId,
        trip: &'a str,
        version: u64,
    ) -> Reply<'a, TripView> {
        Box::pin(TripService::cancel(self, w, trip, version))
    }
    fn suggestions<'a>(&'a self, w: &'a WorkspaceId, trip: &'a str) -> Reply<'a, Vec<Suggestion>> {
        Box::pin(TripService::suggestions(self, w, trip))
    }
    fn open_trips_for_discord<'a>(&'a self, user: DiscordUserId) -> Reply<'a, Vec<TripView>> {
        Box::pin(TripService::open_trips_for_discord(self, user))
    }
}
