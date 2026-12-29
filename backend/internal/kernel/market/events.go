package market

// The two messages market data publishes when new evidence exists. They are only triggers: a
// consumer reads the current data, so a duplicate, late or reordered message cannot move anything
// backwards (docs/architecture/market-data.md). Shapes are frozen in contracts/messages.

// EventQueue is the registry name of the queue both messages travel on.
const EventQueue = "AlertsEvaluate"

const (
	SnapshotUpdatedType = "MarketSnapshotUpdated"
	BaselineUpdatedType = "MarketBaselineUpdated"
)

// SnapshotUpdated is written with each stored snapshot. ObservedAt is Unix milliseconds as a JSON
// integer, which is what the contract says; clock.Millis would write a decimal string.
type SnapshotUpdated struct {
	Region     uint32 `json:"region_id"`
	Type       uint32 `json:"type_id"`
	ObservedAt int64  `json:"observed_at"`
}

// BaselineUpdated is written at most once per market and UTC day.
type BaselineUpdated struct {
	Region uint32 `json:"region_id"`
	Type   uint32 `json:"type_id"`
	UTCDay int32  `json:"utc_day"`
}

// Hold names a market a holder wants collected.
type Hold struct {
	Holder string
	Market Market
}
