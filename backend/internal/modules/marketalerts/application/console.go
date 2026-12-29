package application

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// This file is what the Discord commands need beyond create, pause, resume and delete: the
// listing with current prices, the suggestions while typing, and the buttons of a notification.

// Millis is a time in milliseconds since the Unix epoch.
type Millis = clock.Millis

// Hit is one catalog suggestion.
type Hit struct {
	ID   uint64
	Name string
}

// Search suggests catalog entries by name. The market-data catalog satisfies it through the
// composition root.
type Search interface {
	SearchItems(ctx context.Context, text string, limit int) ([]Hit, error)
	SearchRegions(ctx context.Context, text string, limit int) ([]Hit, error)
	SearchStations(ctx context.Context, text string, limit int) ([]Hit, error)
}

// Trigger is the newest crossing of an alert that was meant to notify, and what became of its
// notification: the delivery state when a notification row exists, else the event's disposition.
type Trigger struct {
	At       clock.Millis
	Delivery string
}

// ActionStore reads what the buttons under a notification need.
type ActionStore interface {
	// LastTrigger is nil when the alert never triggered.
	LastTrigger(ctx context.Context, alertID AlertID) (*Trigger, error)
	// SentAlert is the alert of a notification that was sent to this owner for a live alert.
	SentAlert(ctx context.Context, owner id.DiscordUser, event int64) (AlertID, bool, error)
	// PauseAllowed is true when the event is the alert's newest triggered one, was sent and still
	// offers the pause button.
	PauseAllowed(ctx context.Context, alertID AlertID, event int64) (bool, error)
}

// Summary is an alert with the current market data around it.
type Summary struct {
	Alert Alert
	Item  string
	// Region and Location are the catalog names; Location is empty for a scope that is not a
	// station or that the catalog does not know (a structure).
	Region, Location string
	Price            market.Observation
	Baseline         *market.Baseline
	// Deviation is the price against the baseline in percent to two decimals, empty when either
	// is missing.
	Deviation string
	Last      *Trigger
}

// Choice is an alert offered by the autocomplete.
type Choice struct {
	ID    AlertID
	Label string
}

// Labels are the item name and the scope text a reply names an alert by.
func (s *Service) Labels(ctx context.Context, spec Spec) (item, scope string, err error) {
	sum, err := s.describeNames(ctx, spec)
	if err != nil {
		return "", "", err
	}
	return sum.Item, ScopeText(spec.Scope, sum.Region, sum.Location), nil
}

// Summaries are the owner's alerts with current prices, in id order.
func (s *Service) Summaries(ctx context.Context, owner id.DiscordUser) ([]Summary, error) {
	alerts, err := s.d.Store.ByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]Summary, 0, len(alerts))
	for _, a := range alerts {
		sum, err := s.describe(ctx, a)
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	return out, nil
}

// Summary is one of the owner's alerts; another user's or a deleted one is ErrNotFound.
func (s *Service) Summary(ctx context.Context, owner id.DiscordUser, alertID AlertID) (Summary, error) {
	a, err := s.d.Store.Get(ctx, alertID)
	if err != nil {
		return Summary{}, err
	}
	if a == nil || a.Owner != owner || a.Status == Deleted {
		return Summary{}, ErrNotFound
	}
	return s.describe(ctx, *a)
}

func (s *Service) describe(ctx context.Context, a Alert) (Summary, error) {
	spec := a.Spec
	sum, err := s.describeNames(ctx, spec)
	if err != nil {
		return Summary{}, err
	}
	sum.Alert = a
	if sum.Price, err = s.d.Prices.Price(ctx, spec.Market, spec.Scope, spec.Side); err != nil {
		return Summary{}, err
	}
	if days, windowed := spec.Threshold.WindowDays(); windowed {
		if sum.Baseline, err = s.d.Prices.Baseline(ctx, spec.Market, days); err != nil {
			return Summary{}, err
		}
		if sum.Baseline != nil && sum.Price.Price != nil {
			if dev, ok := domain.Deviation(*sum.Price.Price, sum.Baseline.Average); ok {
				sum.Deviation = dev.Rounded(2)
			}
		}
	}
	if sum.Last, err = s.d.Actions.LastTrigger(ctx, a.ID); err != nil {
		return Summary{}, err
	}
	return sum, nil
}

// describeNames fills the catalog names of a summary; a name the catalog lacks is "item 34".
func (s *Service) describeNames(ctx context.Context, spec Spec) (Summary, error) {
	var sum Summary
	var found bool
	var err error
	if sum.Item, found, err = s.d.Catalog.ItemName(ctx, spec.Market.Type); err != nil {
		return Summary{}, err
	} else if !found {
		sum.Item = fmt.Sprintf("item %d", spec.Market.Type)
	}
	if sum.Region, found, err = s.d.Catalog.RegionName(ctx, spec.Market.Region); err != nil {
		return Summary{}, err
	} else if !found {
		sum.Region = fmt.Sprintf("region %d", spec.Market.Region)
	}
	if loc, ok := spec.Scope.LocationID(); ok {
		if name, _, found, err := s.d.Catalog.Station(ctx, loc); err != nil {
			return Summary{}, err
		} else if found {
			sum.Location = name
		}
	}
	return sum, nil
}

// Choices are the owner's alerts for the autocomplete: id and a short label.
func (s *Service) Choices(ctx context.Context, owner id.DiscordUser) ([]Choice, error) {
	alerts, err := s.d.Store.ByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]Choice, 0, len(alerts))
	for _, a := range alerts {
		name, _, err := s.d.Catalog.ItemName(ctx, a.Spec.Market.Type)
		if err != nil {
			return nil, err
		}
		out = append(out, Choice{ID: a.ID, Label: fmt.Sprintf("#%d %s (%s)", a.ID, name, a.Status)})
	}
	return out, nil
}

// Permission is whether the owner may be sent notifications now.
func (s *Service) Permission(ctx context.Context, owner id.DiscordUser) (Permission, error) {
	return s.d.Policy.Permission(ctx, owner)
}

// Now is the service clock.
func (s *Service) Now() Millis { return s.d.Clock.Now() }

// DefaultRegion is the region a command uses when none is chosen.
func (s *Service) DefaultRegion() id.Region { return s.s.DefaultRegion }

// DefaultPeriod is the averaging window used when a command names none: seven days when
// supported, else the first supported one.
func (s *Service) DefaultPeriod() uint32 {
	if len(s.s.PeriodsDays) == 0 || contains(s.s.PeriodsDays, 7) {
		return 7
	}
	return s.s.PeriodsDays[0]
}

func contains(days []uint32, d uint32) bool {
	for _, v := range days {
		if v == d {
			return true
		}
	}
	return false
}

// Suggestion kinds.
const (
	SuggestItem    = "item"
	SuggestRegion  = "region"
	SuggestStation = "station"
)

// Suggest is up to 25 catalog entries whose name contains text.
func (s *Service) Suggest(ctx context.Context, kind, text string) ([]Hit, error) {
	if s.d.Search == nil {
		return nil, nil
	}
	switch kind {
	case SuggestItem:
		return s.d.Search.SearchItems(ctx, text, 25)
	case SuggestRegion:
		return s.d.Search.SearchRegions(ctx, text, 25)
	case SuggestStation:
		return s.d.Search.SearchStations(ctx, text, 25)
	}
	return nil, nil
}

// ---- the buttons of a notification

// ActionPrefix starts the component id of every notification button: market:{verb}:{event}.
const ActionPrefix = "market:"

// Actions are the buttons under a notification. Pausing is offered only for a repeating alert.
func Actions(event int64, repeat bool) []notify.MessageAction {
	verbs := []struct{ verb, label string }{{"manage", "Manage alerts"}, {"info", "Market details"}}
	if repeat {
		verbs = append([]struct{ verb, label string }{{"pause", "Pause alert"}}, verbs...)
	}
	out := make([]notify.MessageAction, len(verbs))
	for i, v := range verbs {
		out[i] = notify.MessageAction{ID: fmt.Sprintf("%s%s:%d", ActionPrefix, v.verb, event), Label: v.label}
	}
	return out
}

// NotificationAction answers a press of a notification button. The component id names an event,
// never an owner: the event must belong to the presser and have been sent to them.
func (s *Service) NotificationAction(ctx context.Context, user id.DiscordUser, customID string) (string, error) {
	verb, raw, ok := strings.Cut(strings.TrimPrefix(customID, ActionPrefix), ":")
	if !strings.HasPrefix(customID, ActionPrefix) || !ok {
		return "", ErrNotFound
	}
	event, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return "", ErrNotFound
	}
	alertID, found, err := s.d.Actions.SentAlert(ctx, user, event)
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrNotFound
	}
	switch verb {
	case "pause":
		allowed, err := s.d.Actions.PauseAllowed(ctx, alertID, event)
		if err != nil {
			return "", err
		}
		if !allowed {
			return "", invalid("This alert has changed. Run /eve-list-alerts to review it.")
		}
		if err := s.Pause(ctx, user, alertID); err != nil {
			return "", err
		}
		return fmt.Sprintf("Paused alert #%d. Use /eve-resume-alert to restart it.", alertID), nil
	case "manage", "info":
		sum, err := s.Summary(ctx, user, alertID)
		if err != nil {
			return "", err
		}
		if verb == "info" {
			return Entry(sum, s.d.Clock.Now()), nil
		}
		command := "/eve-delete-alert"
		switch sum.Alert.Status {
		case Active:
			command = "/eve-pause-alert"
		case Paused:
			command = "/eve-resume-alert"
		}
		return fmt.Sprintf("Alert #%d · %s (%s)\nUse %s with alert #%d or /eve-list-alerts to review all alerts.", alertID, sum.Item, sum.Alert.Status, command, alertID), nil
	}
	return "", ErrNotFound
}
