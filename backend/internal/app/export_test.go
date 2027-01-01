package app

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	colapp "github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	conapp "github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	indapp "github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	alertsapp "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	todayapp "github.com/kaije5/eve-discord/backend/internal/modules/today/application"
)

// Alerts is the wired alert service, for end-to-end tests that stand in for the Discord commands
// of a later gate.
func (r *Running) Alerts() *alertsapp.Service { return r.link.alerts }

// EraseUser runs the user erasure market alerts registers with accounts.
func (r *Running) EraseUser(ctx context.Context, u id.DiscordUser) (uint64, error) {
	return r.link.EraseUser(ctx, u)
}

// Stock is the reservation service of the inventory module; nil when the module is off.
func (r *Running) Stock() *Stock { return r.stock }

// Colonies is the wired colonies service, for end-to-end tests that stand in for the Discord
// commands of a later gate.
func (r *Running) Colonies() *colapp.Service { return r.colonies }

// Contracts is the wired obligations console, for end-to-end tests that stand in for the Discord
// commands of a later gate; nil when the module is off.
func (r *Running) Contracts() *conapp.Service { return r.contracts }

// Industry is the wired industry service, for end-to-end tests that stand in for the Discord
// commands of a later gate.
func (r *Running) Industry() *indapp.Service { return r.industry }

// IndustryFill is the wired fill-in service.
func (r *Running) IndustryFill() *indapp.FillService { return r.fill }

// Logistics is the wired trip service, for end-to-end tests that stand in for planning and Today;
// nil when the module is off.
func (r *Running) Logistics() *logapp.Service { return r.logistics }

// Planning is the wired goal service, for end-to-end tests; nil when the module is off.
func (r *Running) Planning() *planapp.Service { return r.planning }

// PlanningTrees is the wired build tree use cases, for tests; nil with planning off.
func (r *Running) PlanningTrees() *planapp.Trees { return r.trees }

// PlanningProfit is the wired profit finder, for tests; nil with planning off.
func (r *Running) PlanningProfit() *planapp.Profit { return r.profit }

// Today is the wired Today console, for end-to-end tests.
func (r *Running) Today() *todayapp.Service { return r.today }

// WithoutFeature makes the build stop providing one feature until the returned function runs. Every
// feature of the configuration is built now, so the refusal of an unbuilt one can only be shown
// this way. The tests of this package do not run in parallel.
func WithoutFeature(name string) (restore func()) {
	was, had := provided[name]
	delete(provided, name)
	return func() {
		if had {
			provided[name] = was
		}
	}
}

// ActiveAlerts is the count accounts asks for on the dashboard: the active alerts of the workspace.
func (r *Running) ActiveAlerts(ctx context.Context, ws id.Workspace) (uint32, error) {
	return r.link.ActiveAlerts(ctx, ws)
}
