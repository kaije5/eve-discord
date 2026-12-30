package application

// RetentionPolicy says what market data to keep.
type RetentionPolicy struct {
	// SnapshotDays: the snapshot of a market nobody holds is kept this many days after it was
	// fetched. A market that has demand is never touched.
	SnapshotDays uint32
	// HistoryDays: daily history is kept this many UTC days...
	HistoryDays uint32
	// BaselineFloorDays: ...but never fewer than the longest baseline window, whatever the
	// setting, so a configured average can always be computed.
	BaselineFloorDays uint32
}

// PruneReport counts the rows one prune call removed.
type PruneReport struct {
	// Snapshots removed (their location rows go with them).
	Snapshots   int64
	HistoryRows int64
}
