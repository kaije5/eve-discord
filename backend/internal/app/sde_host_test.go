package app

// The catalog refresh is due at every start and replaces the catalog. The tests of this package seed
// that catalog directly and assert that no job failed, so by default they neither schedule the
// refresh nor can reach the real static data export: the default host is a closed loopback port.
// A test of the refresh turns the schedule back on and names its own server in Options.SDEBaseURL
// (sde_e2e_test.go, through EnableCatalogRefresh).
func init() {
	sdeHost = "http://127.0.0.1:1"
	scheduleCatalogRefresh = false
}

// EnableCatalogRefresh schedules the catalog refresh at start-up until the returned function runs.
// The tests of this package do not run in parallel.
func EnableCatalogRefresh() (restore func()) {
	scheduleCatalogRefresh = true
	return func() { scheduleCatalogRefresh = false }
}
