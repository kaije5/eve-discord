package application

import (
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
)

// Limits of one workspace's trips.
const (
	MaxTrips         = 200
	MaxHolds         = 20
	MaxAcceptedTypes = 50
	MaxLines         = 200
	MaxText          = 80
	// MaxQuantity is the largest quantity of one line: far above any hold, far below int64.
	MaxQuantity = 1_000_000_000_000
	// MaxOpenTripsForDiscord bounds the trips /eve-trips shows.
	MaxOpenTripsForDiscord = 10
	// MaxSuggestions bounds the stock suggested for a trip.
	MaxSuggestions = 50
)

// Channel is the interface that confirmed a step. It is kept in the custody history.
type Channel string

const (
	Web     Channel = "web"
	Discord Channel = "discord"
)

// EventKind is what a custody event records.
type EventKind string

const (
	EventAllocated EventKind = "allocated"
	EventCollected EventKind = "collected"
	EventDelivered EventKind = "delivered"
	// EventReturned records goods taken back to stock; nothing is created in stock automatically.
	EventReturned EventKind = "returned"
	EventLost     EventKind = "lost"
	// EventReleased records a reservation given back because the trip or line was dropped before
	// collection.
	EventReleased EventKind = "released"
)

// ExitKind is what the pilot reported about the way out.
type ExitKind string

const (
	ExitGate     ExitKind = "gate"
	ExitWormhole ExitKind = "wormhole"
)

// Settings are the switches and limits of one deployment.
type Settings struct {
	// ExitStaleAfter is how old a manual exit report may be before a wormhole route needs a new one.
	ExitStaleAfter time.Duration
	// DispatchEnabled false refuses new trips, lines and allocations; reading, collecting,
	// delivering, resolving custody and cancelling still work.
	DispatchEnabled bool
}

// HoldView is a hold the pilot declared. Accepted is the explicit list of a specialised hold; a
// general hold has Specialised false and takes any item with a known volume.
type HoldView struct {
	ID                  string
	Name                string
	CapacityMicroM3     uint64
	Specialised         bool
	Accepted            []id.Type
	UsedOutboundMicroM3 uint64
	UsedReturnMicroM3   uint64
}

// ExitView is the pilot's dated exit report.
type ExitView struct {
	Label      string
	Kind       ExitKind
	ReportedAt clock.Millis
	State      domain.ExitState
}

// LineView is one manifest or shopping row with every unit accounted for: Collected of Quantity,
// and of the collected units Delivered, Returned and Lost.
type LineView struct {
	ID                  string
	Leg                 domain.Leg
	TypeID              id.Type
	TypeName            *string
	Quantity            uint64
	HoldID              string
	LoadedVolumeMicroM3 uint64
	// Source is the stock group an outbound line draws from; nil for a return line.
	Source         *inventory.GroupKey
	RequirementRef string
	// ValueLimitHundredths is an optional ceiling for the whole line, in ISK hundredths.
	ValueLimitHundredths                 *int64
	Allocated                            bool
	Collected, Delivered, Returned, Lost uint64
}

// ToCollect is the units still to collect.
func (l LineView) ToCollect() uint64 {
	if l.Collected >= l.Quantity {
		return 0
	}
	return l.Quantity - l.Collected
}

// InCustody is the collected units not yet delivered, returned or lost: still with the pilot.
func (l LineView) InCustody() uint64 {
	resolved := l.Delivered + l.Returned + l.Lost
	if l.Collected <= resolved {
		return 0
	}
	return l.Collected - resolved
}

// CustodyEvent is one step in a trip's history.
type CustodyEvent struct {
	At         clock.Millis
	Kind       EventKind
	TypeID     id.Type
	Quantity   uint64
	TotalAfter uint64
	Channel    Channel
}

// TripView is everything about one trip, read in one snapshot.
type TripView struct {
	ID                string
	Name              string
	Version           uint64
	Phase             domain.Phase
	CustodyOpen       bool
	UpdatedAt         clock.Millis
	OriginLabel       string
	DestinationLabel  string
	Outbound, Inbound domain.RouteNote
	Exit              *ExitView
	Holds             []HoldView
	Lines             []LineView
	History           []CustodyEvent
	DispatchEnabled   bool
}

// TripSummary is a trip in a list.
type TripSummary struct {
	ID          string
	Name        string
	Version     uint64
	Phase       domain.Phase
	CustodyOpen bool
	UpdatedAt   clock.Millis
	// ToCollect is the units not yet collected across both legs (zero once cancelled).
	ToCollect uint64
	// InCustody is the collected units still with the pilot.
	InCustody uint64
}

// NewTrip is a trip to create.
type NewTrip struct{ Name, OriginLabel, DestinationLabel string }

// TripEdit is a trip's editable header. Outbound and Inbound replace the stored notes.
type TripEdit struct {
	Name, OriginLabel, DestinationLabel string
	Outbound, Inbound                   domain.RouteNote
}

// HoldSpec is a hold to add. Specialised false is a general hold; true takes only Accepted (an
// empty list accepts nothing).
type HoldSpec struct {
	Name            string
	CapacityMicroM3 uint64
	Specialised     bool
	Accepted        []id.Type
}

// ExitReport is a manual exit report; the report time is now.
type ExitReport struct {
	Label string
	Kind  ExitKind
}

// NewLine is a line to add. An outbound line names the stock group it draws from; a return line
// does not.
type NewLine struct {
	Leg                  domain.Leg
	HoldID               string
	TypeID               id.Type
	Quantity             uint64
	Source               *inventory.GroupKey
	RequirementRef       string
	ValueLimitHundredths *int64
}

// Suggestion is stock that could be loaded: a read-only hint.
type Suggestion struct {
	Group         inventory.GroupKey
	TypeName      *string
	LocationLabel *string
	Available     uint64
	// Fits is the units that fit the general holds' remaining outbound capacity; nil when the
	// volume is unknown.
	Fits *uint64
}

// DeliveredLine is one trip return line carrying a requirement reference, with what was delivered
// so far. Planning reads these to receive goods once per line.
type DeliveredLine struct {
	LineID         string
	RequirementRef string
	TypeID         id.Type
	Planned        uint64
	// Delivered is the cumulative delivered total of the line.
	Delivered uint64
}

// StockLine is one group of stock as the suggestions need it.
type StockLine struct {
	Group         inventory.GroupKey
	TypeName      *string
	LocationLabel *string
	Available     uint64
}
