package application

// PruneReport counts the rows one retention call removed.
type PruneReport struct {
	// Events: finished crossings removed (their notification rows go with them).
	Events int64
	// Alerts: soft-deleted alerts removed once nothing refers to them.
	Alerts int64
}
