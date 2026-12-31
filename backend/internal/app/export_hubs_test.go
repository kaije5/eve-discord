package app

// Hubs is the wired hub price and demand adapter planning's build trees will use, for end-to-end
// tests. Its own file keeps it apart from export_test.go, which other tasks extend.
func (r *Running) Hubs() *HubMarkets { return r.hubs }
