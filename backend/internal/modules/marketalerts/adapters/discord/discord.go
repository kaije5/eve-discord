// Package discord is the Discord side of market alerts: six slash commands with their options and
// autocompletes, and the three buttons under a notification. It reads the arguments, calls the
// alert use cases and words the answer; it decides nothing itself.
//
// A button carries an event id, never an owner (market:{pause|manage|info}:{event}): the use case
// looks the event up for the user who pressed it, so another user's id behaves like a missing one.
// Every failure is answered with a fixed sentence that names no internals.
package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

// Command names.
const (
	PriceAlert   = "eve-market-price-alert"
	AverageAlert = "eve-market-average-alert"
	ListAlerts   = "eve-list-alerts"
	PauseAlert   = "eve-pause-alert"
	ResumeAlert  = "eve-resume-alert"
	DeleteAlert  = "eve-delete-alert"
)

// Console is what the commands need from the alert use cases; *application.Service is one.
type Console interface {
	Create(ctx context.Context, owner id.DiscordUser, spec application.Spec) (application.AlertID, error)
	Pause(ctx context.Context, owner id.DiscordUser, alertID application.AlertID) error
	Resume(ctx context.Context, owner id.DiscordUser, alertID application.AlertID) error
	Delete(ctx context.Context, owner id.DiscordUser, alertID application.AlertID) error
	Summaries(ctx context.Context, owner id.DiscordUser) ([]application.Summary, error)
	Choices(ctx context.Context, owner id.DiscordUser) ([]application.Choice, error)
	Permission(ctx context.Context, owner id.DiscordUser) (application.Permission, error)
	Labels(ctx context.Context, spec application.Spec) (item, scope string, err error)
	Suggest(ctx context.Context, kind, text string) ([]application.Hit, error)
	NotificationAction(ctx context.Context, user id.DiscordUser, customID string) (string, error)
	DefaultRegion() id.Region
	DefaultPeriod() uint32
	Now() application.Millis
}

// Actions are the alert commands and buttons.
type Actions struct{ c Console }

// New returns the commands over the use cases.
func New(c Console) *Actions { return &Actions{c: c} }

func choices(names ...string) []platform.OptionChoice {
	out := make([]platform.OptionChoice, len(names))
	for i, n := range names {
		out[i] = platform.OptionChoice{Name: n, Value: int64(i)}
	}
	return out
}

func str(name, desc string, required, auto bool) platform.Option {
	return platform.Option{Name: name, Description: desc, Type: platform.OptionString, Required: required, Autocomplete: auto}
}

func choice(name, desc string, names ...string) platform.Option {
	return platform.Option{Name: name, Description: desc, Type: platform.OptionInteger, Choices: choices(names...)}
}

func common(direction string) (dir, region, side, station, scope, repeat platform.Option) {
	return choice("direction", direction, "above", "below"),
		str("region", "Region (default: The Forge)", false, true),
		choice("price_type", "Sell (default) or buy orders", "sell (lowest sell order)", "buy (highest buy order)"),
		str("station", "One station only (or a structure id)", false, true),
		choice("scope", "Which orders count when no station is given", "whole region (includes player structures)", "NPC stations only"),
		platform.Option{Name: "repeat", Description: "Notify every time the price crosses again (default: yes)", Type: platform.OptionBoolean}
}

func alertOption() platform.Option {
	return str("alert", "The alert", true, true)
}

// Commands are the slash commands to register.
func (a *Actions) Commands() []platform.Command {
	// poise bounds every u32 option by 0 and u32::MAX; a #[min] replaces the lower bound.
	zero, one, u32Max := int64(0), int64(1), int64(1<<32-1)
	dir, region, side, station, scope, repeat := common("Trigger when the price is at or above (default) or at or below")
	price := platform.Command{Name: PriceAlert, Description: "Alert when an item's price crosses a fixed ISK amount", Options: []platform.Option{
		str("item", "Item to watch", true, true), str("price", "Price in ISK, such as 180000 or 4.50", true, false), dir, region, side, station, scope, repeat}}
	dir, region, side, station, scope, repeat = common("Above (default) or below the average")
	average := platform.Command{Name: AverageAlert, Description: "Alert when an item's price deviates from its historical average by a percentage", Options: []platform.Option{
		str("item", "Item to watch", true, true), str("percentage", "Deviation in percent, such as 15 or 2.5", true, false), dir, region, side,
		{Name: "period", Description: "Averaging period in days (defaults to 7 if supported, otherwise the first configured period)", Type: platform.OptionInteger, MinValue: &zero, MaxValue: &u32Max},
		station, scope, repeat}}
	return []platform.Command{price, average,
		{Name: ListAlerts, Description: "Show your alerts with current prices", Options: []platform.Option{
			{Name: "page", Description: "Page number (default: 1)", Type: platform.OptionInteger, MinValue: &one, MaxValue: &u32Max}}},
		{Name: PauseAlert, Description: "Pause one of your alerts", Options: []platform.Option{alertOption()}},
		{Name: ResumeAlert, Description: "Resume one of your paused alerts", Options: []platform.Option{alertOption()}},
		{Name: DeleteAlert, Description: "Delete one of your alerts", Options: []platform.Option{alertOption()}},
	}
}

// OwnsButton says whether a component id is one of the notification buttons.
func (a *Actions) OwnsButton(customID string) bool {
	return strings.HasPrefix(customID, application.ActionPrefix)
}

// ---- answers

func plain(text string) platform.Reply { return platform.Reply{Content: text} }

func embed(r application.Reply) platform.Reply { return platform.Reply{Title: r.Title, Lines: r.Lines} }

// message is what a user sees when a use case fails: a rule the user broke says which, anything
// else is the generic apology, never the cause.
func message(err error) string {
	var limit *application.LimitError
	var state *application.StateError
	switch {
	case errors.Is(err, application.ErrNotFound):
		return "You have no alert with that number. Run /eve-list-alerts to see yours."
	case errors.As(err, &limit):
		return fmt.Sprintf("You already have %d alerts, the most allowed. Delete one with /eve-delete-alert first.", limit.Max)
	case errors.As(err, &state):
		return fmt.Sprintf("That alert is %s, so nothing changed.", state.Status)
	case fault.CategoryOf(err) == fault.Validation:
		var fe *fault.Error
		if errors.As(err, &fe) {
			return fe.Message
		}
	}
	return generic
}

const generic = "Something went wrong on our side. Please try again in a moment."

func failed(command string, err error) platform.Reply {
	text := message(err)
	if text == generic {
		slog.Warn("a market alert command failed", "command", command, "category", fault.CategoryOf(err).String())
	}
	return plain(text)
}

// ---- input

func invalid(text string) error { return fault.New(fault.Validation, text) }

func itemID(raw string) (id.Type, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil || n == 0 {
		return 0, invalid("Pick the item from the suggestions while typing.")
	}
	return id.Type(n), nil
}

func regionID(raw string, def id.Region) (id.Region, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || n == 0 {
		return 0, invalid("Pick the region from the suggestions while typing.")
	}
	return id.Region(n), nil
}

func locationID(raw string) (uint64, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 63)
	if err != nil || n == 0 {
		return 0, invalid("Pick the station from the suggestions, or enter a structure id.")
	}
	return n, nil
}

func isk(raw string) (money.Price, error) {
	text := strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	p, err := money.ParsePrice(text)
	switch {
	case errors.Is(err, money.ErrTooPrecise):
		return money.Price{}, invalid("Use at most two decimals for ISK.")
	case errors.Is(err, money.ErrOverflow):
		return money.Price{}, invalid("That price is too large.")
	case errors.Is(err, money.ErrNegative):
		return money.Price{}, invalid("The price cannot be negative.")
	case err != nil:
		return money.Price{}, invalid("Enter the price as a number, such as 180000 or 4.50.")
	case p.Hundredths() == 0:
		return money.Price{}, invalid("The price must be above zero.")
	}
	return p, nil
}

func percent(raw string) (domain.Percent, error) {
	text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "%"))
	whole, frac, _ := strings.Cut(text, ".")
	digits := func(s string) bool {
		for _, r := range s {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	if text == "" || whole == "" || !digits(whole) || !digits(frac) || strings.HasSuffix(text, ".") || strings.Count(text, ".") > 1 {
		return domain.Percent{}, invalid("Enter the percentage as a number, such as 15 or 2.5.")
	}
	if len(frac) > 2 {
		return domain.Percent{}, invalid("Use at most two decimals for the percentage.")
	}
	p, err := domain.ParsePercent(text)
	if err != nil {
		return domain.Percent{}, invalid("Enter the percentage as a number, such as 15 or 2.5.")
	}
	if p.Hundredths() == 0 {
		return domain.Percent{}, invalid("The percentage must be above zero.")
	}
	return p, nil
}

func alertID(raw string) (application.AlertID, error) {
	n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(raw), "#"), 10, 64)
	if err != nil || n <= 0 {
		return 0, invalid("Pick the alert from the suggestions, or enter its number.")
	}
	return application.AlertID(n), nil
}

func direction(in platform.Interaction) domain.Direction {
	if in.Options["direction"] == "1" {
		return domain.Below
	}
	return domain.Above
}

func side(in platform.Interaction) market.Side {
	if in.Options["price_type"] == "1" {
		return market.Buy
	}
	return market.Sell
}

// scopeOf: a station narrows to that location; otherwise the scope option decides.
func scopeOf(in platform.Interaction) (market.Scope, error) {
	if raw := in.Options["station"]; raw != "" {
		loc, err := locationID(raw)
		return market.Location(loc), err
	}
	if in.Options["scope"] == "1" {
		return market.NPCStations(), nil
	}
	return market.Region(), nil
}

// ---- commands

// Command answers one of the alert commands.
func (a *Actions) Command(ctx context.Context, in platform.Interaction) platform.Reply {
	switch in.Command {
	case PriceAlert, AverageAlert:
		return a.create(ctx, in)
	case ListAlerts:
		return a.list(ctx, in)
	case PauseAlert:
		return a.change(ctx, in, "paused", a.c.Pause)
	case ResumeAlert:
		return a.change(ctx, in, "resumed", a.c.Resume)
	case DeleteAlert:
		return a.change(ctx, in, "deleted", a.c.Delete)
	}
	return plain("This command is not available.")
}

func (a *Actions) create(ctx context.Context, in platform.Interaction) platform.Reply {
	spec, err := a.spec(in)
	if err != nil {
		return failed(in.Command, err)
	}
	created, err := a.c.Create(ctx, in.User, spec)
	if err != nil {
		return failed(in.Command, err)
	}
	item, scope, err := a.c.Labels(ctx, spec)
	if err != nil {
		return failed(in.Command, err)
	}
	perm, err := a.c.Permission(ctx, in.User)
	if err != nil {
		return failed(in.Command, err)
	}
	return embed(application.Created(created, item, spec, scope, perm))
}

func (a *Actions) spec(in platform.Interaction) (application.Spec, error) {
	typ, err := itemID(in.Options["item"])
	if err != nil {
		return application.Spec{}, err
	}
	region, err := regionID(in.Options["region"], a.c.DefaultRegion())
	if err != nil {
		return application.Spec{}, err
	}
	scope, err := scopeOf(in)
	if err != nil {
		return application.Spec{}, err
	}
	var th domain.Threshold
	if in.Command == PriceAlert {
		amount, err := isk(in.Options["price"])
		if err != nil {
			return application.Spec{}, err
		}
		if th, err = domain.AbsoluteThreshold(amount, direction(in)); err != nil {
			return application.Spec{}, invalid("The price must be above zero.")
		}
	} else {
		pc, err := percent(in.Options["percentage"])
		if err != nil {
			return application.Spec{}, err
		}
		days := a.c.DefaultPeriod()
		if raw, ok := in.Options["period"]; ok {
			n, perr := strconv.ParseUint(raw, 10, 32)
			if perr != nil {
				return application.Spec{}, invalid("Choose one of the supported periods.")
			}
			days = uint32(n)
		}
		if th, err = domain.PercentageThreshold(pc, direction(in), days); err != nil {
			return application.Spec{}, invalid("Use a percentage above zero; below the average it can be at most 100.")
		}
	}
	return application.Spec{Market: market.Market{Region: region, Type: typ}, Scope: scope, Side: side(in), Threshold: th, Repeat: in.Options["repeat"] != "false"}, nil
}

func (a *Actions) list(ctx context.Context, in platform.Interaction) platform.Reply {
	sums, err := a.c.Summaries(ctx, in.User)
	if err != nil {
		return failed(in.Command, err)
	}
	perm, err := a.c.Permission(ctx, in.User)
	if err != nil {
		return failed(in.Command, err)
	}
	page := 1
	if n, err := strconv.Atoi(in.Options["page"]); err == nil && n > 0 {
		page = n
	}
	return embed(application.ListPage(sums, page, perm, a.c.Now()))
}

func (a *Actions) change(ctx context.Context, in platform.Interaction, what string, do func(context.Context, id.DiscordUser, application.AlertID) error) platform.Reply {
	alert, err := alertID(in.Options["alert"])
	if err != nil {
		return failed(in.Command, err)
	}
	if err := do(ctx, in.User, alert); err != nil {
		return failed(in.Command, err)
	}
	return embed(application.Changed(alert, what))
}

// Button answers a press of a notification button.
func (a *Actions) Button(ctx context.Context, in platform.Interaction) platform.Reply {
	text, err := a.c.NotificationAction(ctx, in.User, in.CustomID)
	if err != nil {
		return failed("button", err)
	}
	return plain(text)
}

// ---- autocomplete

// Autocomplete suggests values while the user types. A failure offers nothing rather than an
// error the user could not act on.
func (a *Actions) Autocomplete(ctx context.Context, in platform.Interaction) []platform.Choice {
	switch in.Focused {
	case "alert":
		list, err := a.c.Choices(ctx, in.User)
		if err != nil {
			return nil
		}
		out := make([]platform.Choice, 0, len(list))
		for _, c := range list {
			out = append(out, platform.Choice{Name: c.Label, Value: strconv.FormatInt(int64(c.ID), 10)})
		}
		return out
	case "item", "region", "station":
		kind := map[string]string{"item": application.SuggestItem, "region": application.SuggestRegion, "station": application.SuggestStation}[in.Focused]
		hits, err := a.c.Suggest(ctx, kind, in.Options[in.Focused])
		if err != nil {
			return nil
		}
		out := make([]platform.Choice, 0, len(hits))
		for _, h := range hits {
			out = append(out, platform.Choice{Name: h.Name, Value: strconv.FormatUint(h.ID, 10)})
		}
		return out
	}
	return nil
}
