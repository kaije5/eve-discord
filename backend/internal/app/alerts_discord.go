package app

import (
	"context"

	accdiscord "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/discord"
	alertsdiscord "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/discord"
	alertsapp "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	marketpg "github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

var (
	_ accdiscord.Extension     = (*lateAlerts)(nil)
	_ accdiscord.Autocompleter = (*lateAlerts)(nil)
)

// lateAlerts is the six alert commands and the buttons under a notification, bound once market
// alerts is wired. Accounts is built before alerts, so the router takes this and finds the
// commands later; until then it has none and owns no button.
type lateAlerts struct{ a *alertsdiscord.Actions }

func (l *lateAlerts) Commands() []discord.Command {
	if l.a == nil {
		return nil
	}
	return l.a.Commands()
}

func (l *lateAlerts) OwnsButton(customID string) bool { return l.a != nil && l.a.OwnsButton(customID) }

func (l *lateAlerts) Command(ctx context.Context, in discord.Interaction) discord.Reply {
	if l.a == nil {
		return discord.Reply{Title: "Unknown command", Lines: []string{"This command is not available."}}
	}
	return l.a.Command(ctx, in)
}

func (l *lateAlerts) Button(ctx context.Context, in discord.Interaction) discord.Reply {
	if l.a == nil {
		return discord.Reply{Title: "This button does not work", Lines: []string{"It is not valid any more. Run the command again."}}
	}
	return l.a.Button(ctx, in)
}

func (l *lateAlerts) Autocomplete(ctx context.Context, in discord.Interaction) []discord.Choice {
	if l.a == nil {
		return nil
	}
	return l.a.Autocomplete(ctx, in)
}

// catalogSearch lets alerts search the market data catalog without importing it.
type catalogSearch struct{ s *marketpg.Store }

func hits(in []marketpg.Hit, err error) ([]alertsapp.Hit, error) {
	out := make([]alertsapp.Hit, len(in))
	for i, h := range in {
		out[i] = alertsapp.Hit{ID: h.ID, Name: h.Name}
	}
	return out, err
}

func (c catalogSearch) SearchItems(ctx context.Context, text string, limit int) ([]alertsapp.Hit, error) {
	return hits(c.s.SearchItems(ctx, text, limit))
}

func (c catalogSearch) SearchRegions(ctx context.Context, text string, limit int) ([]alertsapp.Hit, error) {
	return hits(c.s.SearchRegions(ctx, text, limit))
}

func (c catalogSearch) SearchStations(ctx context.Context, text string, limit int) ([]alertsapp.Hit, error) {
	return hits(c.s.SearchStations(ctx, text, limit))
}
