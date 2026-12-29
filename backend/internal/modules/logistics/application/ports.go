package application

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

// ---- ports this module defines for the modules it consumes

// Reservations is the part of inventory trips use: reserving, releasing and consuming the stock of
// outbound lines, and a read of what is free. It is the Holds the allocator needs plus consumption
// and availability; the caller owns the interface and inventory's service satisfies it.
type Reservations interface {
	Holds
	Availability
	Consume(ctx context.Context, a actor.Actor, rid id.Reservation) error
}

// Volumes gives the volume of one unit of an item in micro cubic metres. known is false when the
// static data has none; a zero volume is treated as unknown.
type Volumes interface {
	Volume(ctx context.Context, t id.Type) (micro uint64, known bool, err error)
}

// Catalog names items. A name that is not known is not an error.
type Catalog interface {
	ItemName(ctx context.Context, t id.Type) (name string, found bool, err error)
}

// Stock lists the stock groups with free units, for suggestions only.
type Stock interface {
	Lines(ctx context.Context, a actor.Actor) ([]StockLine, error)
}

// ---- storage ports

// TripRow is a trip as stored.
type TripRow struct {
	ID, Name, OriginLabel, DestinationLabel string
	Outbound, Inbound                       domain.RouteNote
	Exit                                    *ExitRow
	CancelledAt                             *clock.Millis
	Version                                 uint64
	UpdatedAt                               clock.Millis
}

// ExitRow is the stored exit report.
type ExitRow struct {
	Label string
	Kind  ExitKind
	At    clock.Millis
}

// HoldRow is a hold as stored.
type HoldRow struct {
	ID, Name        string
	CapacityMicroM3 uint64
	Specialised     bool
	Accepted        []id.Type
}

// LineRow is a line as stored. ReservationID is empty while the line holds no reservation;
// Revision is the key revision the next reservation of the line starts at.
type LineRow struct {
	ID, TripID                           string
	Leg                                  domain.Leg
	HoldID                               string
	TypeID                               id.Type
	Quantity, UnitVolumeMicroM3          uint64
	Source                               *inventory.GroupKey
	RequirementRef                       string
	ValueLimitHundredths                 *int64
	ReservationID                        string
	Revision                             uint64
	Collected, Delivered, Returned, Lost uint64
}

// Allocated is true for a return line (nothing to reserve) or an outbound line holding stock.
func (l LineRow) Allocated() bool { return l.ReservationID != "" || l.Leg == domain.Return }

// State is the line's quantities for the phase and custody rules.
func (l LineRow) State() domain.LineState {
	return domain.LineState{Leg: l.Leg, Quantity: l.Quantity, Allocated: l.Allocated(),
		Collected: l.Collected, Delivered: l.Delivered, Returned: l.Returned, Lost: l.Lost}
}

// Record is everything about one trip, read in one snapshot.
type Record struct {
	Trip   TripRow
	Holds  []HoldRow
	Lines  []LineRow
	Events []CustodyEvent
}

// NewLineRow is a line to insert.
type NewLineRow struct {
	ID, TripID                  string
	Leg                         domain.Leg
	HoldID                      string
	TypeID                      id.Type
	Quantity, UnitVolumeMicroM3 uint64
	Source                      *inventory.GroupKey
	RequirementRef              string
	ValueLimitHundredths        *int64
}

// Counter is which cumulative total of a line a confirmation moves.
type Counter uint8

const (
	Collected Counter = iota + 1
	Delivered
	Returned
	Lost
)

// Of is the counter's current total on the line.
func (c Counter) Of(l LineRow) uint64 {
	switch c {
	case Collected:
		return l.Collected
	case Delivered:
		return l.Delivered
	case Returned:
		return l.Returned
	}
	return l.Lost
}

// Event is the custody event kind the counter writes.
func (c Counter) Event() EventKind {
	switch c {
	case Collected:
		return EventCollected
	case Delivered:
		return EventDelivered
	case Returned:
		return EventReturned
	}
	return EventLost
}

// Store persists trips. Reads come from one snapshot. Update runs one transaction for one
// workspace: it commits when fn returns nil and rolls back on any error, and it runs fn again from
// the start when the server aborts the transaction (a deadlock or serialization failure), so fn
// must keep no state between runs. Errors that are not the module's own become ErrUnavailable.
type Store interface {
	// Trip reads one trip. ErrNotFound: not in this workspace.
	Trip(ctx context.Context, ws id.Workspace, trip string) (Record, error)
	// Trips reads every trip of the workspace (newest change first) with all its lines.
	Trips(ctx context.Context, ws id.Workspace) ([]TripRow, []LineRow, error)
	// Line reads one line of the workspace. ErrNotFound: not in this workspace.
	Line(ctx context.Context, ws id.Workspace, line string) (LineRow, error)
	// TripHeader reads one trip row without locking it.
	TripHeader(ctx context.Context, ws id.Workspace, trip string) (TripRow, error)
	// AdvanceRevision moves a line without a reservation to at least revision.
	AdvanceRevision(ctx context.Context, ws id.Workspace, line string, revision uint64) error
	Update(ctx context.Context, ws id.Workspace, fn func(ctx context.Context, tx Tx) error) error

	// PendingWorkspaces lists the workspaces that have stock releases waiting.
	PendingWorkspaces(ctx context.Context) ([]id.Workspace, error)
	// Pending lists a workspace's reservations that still have to be released.
	Pending(ctx context.Context, ws id.Workspace) ([]string, error)
	// DonePending removes a release that happened.
	DonePending(ctx context.Context, ws id.Workspace, reservation string) error

	// EraseWorkspace removes every row of the workspace and returns how many it removed.
	EraseWorkspace(ctx context.Context, ws id.Workspace) (uint64, error)
	// CharacterRemoved drops the character's uncollected outbound lines and keeps collected goods.
	CharacterRemoved(ctx context.Context, ws id.Workspace, ch id.Character) error
}

// Tx is the rows a trip change touches, inside one transaction of one workspace.
type Tx interface {
	// LockWorkspace takes the workspace row; false when there is none.
	LockWorkspace(ctx context.Context) (bool, error)
	CountOpenTrips(ctx context.Context) (uint64, error)
	InsertTrip(ctx context.Context, tripID, name, origin, destination string, now clock.Millis) error
	// Bump locks the trip, checks the version the caller saw (ErrConflict) and that the trip is not
	// cancelled (Blocked), then advances its version and change time.
	Bump(ctx context.Context, trip string, version uint64, now clock.Millis) (TripRow, error)
	// LockTrip locks the trip without checking anything.
	LockTrip(ctx context.Context, trip string) (TripRow, error)
	Touch(ctx context.Context, trip string, now clock.Millis) error
	UpdateHeader(ctx context.Context, trip string, edit TripEdit) error
	SetExit(ctx context.Context, trip string, label string, kind ExitKind, now clock.Millis) error
	MarkCancelled(ctx context.Context, trip string, now clock.Millis) error

	CountHolds(ctx context.Context, trip string) (uint64, error)
	InsertHold(ctx context.Context, trip string, h HoldRow) error
	DeleteHold(ctx context.Context, trip, hold string) (bool, error)
	Holds(ctx context.Context, trip string) ([]HoldRow, error)

	Lines(ctx context.Context, trip string) ([]LineRow, error)
	LineIn(ctx context.Context, trip, line string) (LineRow, error)
	LineOf(ctx context.Context, line string) (LineRow, error)
	InsertLine(ctx context.Context, l NewLineRow, now clock.Millis) error
	DeleteLine(ctx context.Context, line string) error
	// SetReservation saves a reservation on a line that has none and nothing collected; false when
	// the line no longer qualifies.
	SetReservation(ctx context.Context, line, reservation string, revision uint64, now clock.Millis) (bool, error)
	ClearReservation(ctx context.Context, line string) error
	// ReservationSaved is true when a line of the workspace holds this reservation.
	ReservationSaved(ctx context.Context, line, reservation string) (bool, error)
	AdvanceRevision(ctx context.Context, line string, revision uint64) error
	// SetCounter moves a total from expected to target; false when it was not at expected.
	SetCounter(ctx context.Context, line string, c Counter, expected, target uint64, now clock.Millis) (bool, error)

	InsertEvent(ctx context.Context, trip, line string, kind EventKind, t id.Type, quantity, totalAfter uint64, ch Channel, at clock.Millis) error
	// QueueRelease records a reservation to give back, in the same transaction as the change that
	// retires it.
	QueueRelease(ctx context.Context, reservation string) error
	Record(ctx context.Context, trip string) (Record, error)
}
