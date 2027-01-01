package discord_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/discord"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

var alice = id.NewDiscordUser(111)

// console records what the commands asked for.
type console struct {
	created []application.Spec
	changed []string
	err     error
	hits    []application.Hit
	kinds   []string
	text    string
}

func (c *console) Create(_ context.Context, _ id.DiscordUser, s application.Spec) (application.AlertID, error) {
	c.created = append(c.created, s)
	return 7, c.err
}
func (c *console) change(verb string, a application.AlertID) error {
	c.changed = append(c.changed, verb+":"+strings.TrimSpace(string(rune('0'+a))))
	return c.err
}
func (c *console) Pause(_ context.Context, _ id.DiscordUser, a application.AlertID) error {
	return c.change("pause", a)
}
func (c *console) Resume(_ context.Context, _ id.DiscordUser, a application.AlertID) error {
	return c.change("resume", a)
}
func (c *console) Delete(_ context.Context, _ id.DiscordUser, a application.AlertID) error {
	return c.change("delete", a)
}
func (c *console) Summaries(context.Context, id.DiscordUser) ([]application.Summary, error) {
	return nil, c.err
}
func (c *console) Choices(context.Context, id.DiscordUser) ([]application.Choice, error) {
	return []application.Choice{{ID: 3, Label: "#3 Tritanium (active)"}}, c.err
}
func (c *console) Permission(context.Context, id.DiscordUser) (application.Permission, error) {
	return application.Allowed, nil
}
func (c *console) Labels(context.Context, application.Spec) (string, string, error) {
	return "Tritanium", "all orders in The Forge", nil
}
func (c *console) Suggest(_ context.Context, kind, _ string) ([]application.Hit, error) {
	c.kinds = append(c.kinds, kind)
	return c.hits, c.err
}
func (c *console) NotificationAction(context.Context, id.DiscordUser, string) (string, error) {
	return c.text, c.err
}
func (c *console) DefaultRegion() id.Region { return 10000002 }
func (c *console) DefaultPeriod() uint32    { return 7 }
func (c *console) Now() application.Millis  { return 0 }

func cmd(name string, opts map[string]string) platform.Interaction {
	return platform.Interaction{Kind: platform.KindCommand, User: alice, Command: name, Options: opts}
}

func TestTheSixCommandsAreRegisteredWithTheRustNamesDescriptionsAndOptions(t *testing.T) {
	got := discord.New(&console{}).Commands()
	type opt struct {
		name string
		typ  platform.OptionType
		req  bool
		auto bool
		n    int
	}
	want := map[string][]opt{
		"eve-market-price-alert": {{"item", platform.OptionString, true, true, 0}, {"price", platform.OptionString, true, false, 0}, {"direction", platform.OptionInteger, false, false, 2},
			{"region", platform.OptionString, false, true, 0}, {"price_type", platform.OptionInteger, false, false, 2}, {"station", platform.OptionString, false, true, 0},
			{"scope", platform.OptionInteger, false, false, 2}, {"repeat", platform.OptionBoolean, false, false, 0}},
		"eve-market-average-alert": {{"item", platform.OptionString, true, true, 0}, {"percentage", platform.OptionString, true, false, 0}, {"direction", platform.OptionInteger, false, false, 2},
			{"region", platform.OptionString, false, true, 0}, {"price_type", platform.OptionInteger, false, false, 2}, {"period", platform.OptionInteger, false, false, 0},
			{"station", platform.OptionString, false, true, 0}, {"scope", platform.OptionInteger, false, false, 2}, {"repeat", platform.OptionBoolean, false, false, 0}},
		"eve-list-alerts":  {{"page", platform.OptionInteger, false, false, 0}},
		"eve-pause-alert":  {{"alert", platform.OptionString, true, true, 0}},
		"eve-resume-alert": {{"alert", platform.OptionString, true, true, 0}},
		"eve-delete-alert": {{"alert", platform.OptionString, true, true, 0}},
	}
	descriptions := map[string]string{
		"eve-market-price-alert":   "Alert when an item's price crosses a fixed ISK amount",
		"eve-market-average-alert": "Alert when an item's price deviates from its historical average by a percentage",
		"eve-list-alerts":          "Show your alerts with current prices",
		"eve-pause-alert":          "Pause one of your alerts",
		"eve-resume-alert":         "Resume one of your paused alerts",
		"eve-delete-alert":         "Delete one of your alerts",
	}
	if len(got) != len(want) {
		t.Fatalf("%d commands", len(got))
	}
	for _, c := range got {
		w, ok := want[c.Name]
		if !ok || c.Description != descriptions[c.Name] || len(c.Options) != len(w) {
			t.Errorf("%s: %+v", c.Name, c)
			continue
		}
		seenOptional := false
		for i, o := range c.Options {
			if o.Name != w[i].name || o.Type != w[i].typ || o.Required != w[i].req || o.Autocomplete != w[i].auto || len(o.Choices) != w[i].n || o.Description == "" {
				t.Errorf("%s option %d = %+v, want %+v", c.Name, i, o, w[i])
			}
			if seenOptional && o.Required {
				t.Errorf("%s: a required option after an optional one", c.Name)
			}
			seenOptional = seenOptional || !o.Required
		}
	}
	// poise registers every u32 option with the bounds 0 and u32::MAX (a #[min] replaces the lower
	// one), so Discord refuses a negative or an over-large day count and page before the bot sees it.
	bounds := func(o platform.Option, lo int64) {
		t.Helper()
		if o.MinValue == nil || *o.MinValue != lo || o.MaxValue == nil || *o.MaxValue != 4294967295 {
			t.Errorf("%s bounds = %v..%v, want %d..4294967295", o.Name, o.MinValue, o.MaxValue, lo)
		}
	}
	for _, c := range got {
		switch c.Name {
		case "eve-market-average-alert":
			for _, o := range c.Options {
				if o.Name == "period" {
					bounds(o, 0)
				}
			}
		case "eve-list-alerts":
			bounds(c.Options[0], 1)
		}
	}
	for _, c := range got {
		if c.Name == "eve-list-alerts" && (c.Options[0].MinValue == nil || *c.Options[0].MinValue != 1) {
			t.Error("page must start at 1")
		}
		if c.Name == "eve-market-price-alert" {
			if c.Options[2].Choices[1] != (platform.OptionChoice{Name: "below", Value: 1}) || c.Options[4].Choices[0].Name != "sell (lowest sell order)" ||
				c.Options[6].Choices[1].Name != "NPC stations only" {
				t.Errorf("choices = %+v", c.Options)
			}
		}
	}
}

func TestAPriceAlertIsBuiltFromTheOptionsWithTheRustDefaults(t *testing.T) {
	c := &console{}
	a := discord.New(c)
	r := a.Command(context.Background(), cmd("eve-market-price-alert", map[string]string{"item": "34", "price": "1,800.5"}))
	if r.Title != "Alert created" || r.Content != "" || len(c.created) != 1 {
		t.Fatalf("reply = %+v created %d", r, len(c.created))
	}
	s := c.created[0]
	if s.Market != (market.Market{Region: 10000002, Type: 34}) || s.Scope.Kind() != "region" || s.Side != market.Sell || !s.Repeat ||
		!s.Threshold.IsAbsolute() || s.Threshold.Amount().Hundredths() != 180050 || s.Threshold.Direction() != domain.Above {
		t.Fatalf("spec = %+v", s)
	}
	c.created = nil
	a.Command(context.Background(), cmd("eve-market-price-alert", map[string]string{"item": "35", "price": "10", "direction": "1", "region": "10000043",
		"price_type": "1", "station": "60003760", "scope": "1", "repeat": "false"}))
	s = c.created[0]
	loc, isLoc := s.Scope.LocationID()
	if s.Market != (market.Market{Region: 10000043, Type: 35}) || !isLoc || loc != 60003760 || s.Side != market.Buy || s.Repeat || s.Threshold.Direction() != domain.Below {
		t.Fatalf("spec = %+v", s)
	}
	c.created = nil
	a.Command(context.Background(), cmd("eve-market-price-alert", map[string]string{"item": "34", "price": "5", "scope": "1"}))
	if c.created[0].Scope.Kind() != "npc-stations" {
		t.Fatalf("scope = %v", c.created[0].Scope)
	}
}

func TestAnAverageAlertUsesTheDefaultPeriodAndAcceptsAPercentSign(t *testing.T) {
	c := &console{}
	a := discord.New(c)
	r := a.Command(context.Background(), cmd("eve-market-average-alert", map[string]string{"item": "34", "percentage": "2.5%", "direction": "1"}))
	if r.Title != "Alert created" {
		t.Fatalf("reply = %+v", r)
	}
	days, windowed := c.created[0].Threshold.WindowDays()
	if !windowed || days != 7 || c.created[0].Threshold.Percent().Hundredths() != 250 || c.created[0].Threshold.Direction() != domain.Below {
		t.Fatalf("threshold = %+v", c.created[0].Threshold)
	}
	a.Command(context.Background(), cmd("eve-market-average-alert", map[string]string{"item": "34", "percentage": "10", "period": "30"}))
	if days, _ := c.created[1].Threshold.WindowDays(); days != 30 {
		t.Fatalf("period = %d", days)
	}
}

func TestBadInputIsRefusedInThePlainWordsOfTheRustReferenceAndCreatesNothing(t *testing.T) {
	c := &console{}
	a := discord.New(c)
	for _, tc := range []struct {
		command string
		opts    map[string]string
		want    string
	}{
		{"eve-market-price-alert", map[string]string{"item": "Tritanium", "price": "5"}, "Pick the item from the suggestions while typing."},
		{"eve-market-price-alert", map[string]string{"item": "0", "price": "5"}, "Pick the item from the suggestions while typing."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "5", "region": "The Forge"}, "Pick the region from the suggestions while typing."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "5", "station": "Jita"}, "Pick the station from the suggestions, or enter a structure id."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "1.001"}, "Use at most two decimals for ISK."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "0"}, "The price must be above zero."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "-1"}, "The price cannot be negative."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "99999999999999999999"}, "That price is too large."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "1e3"}, "Enter the price as a number, such as 180000 or 4.50."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "1.234"}, "Use at most two decimals for the percentage."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "0"}, "The percentage must be above zero."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": ".5"}, "Enter the percentage as a number, such as 15 or 2.5."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "abc"}, "Enter the percentage as a number, such as 15 or 2.5."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "5", "station": "18446744073709551615"}, "Pick the station from the suggestions, or enter a structure id."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": ""}, "Enter the price as a number, such as 180000 or 4.50."},
		{"eve-market-price-alert", map[string]string{"item": "34", "price": "abc"}, "Enter the price as a number, such as 180000 or 4.50."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "1e2"}, "Enter the percentage as a number, such as 15 or 2.5."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "5."}, "Enter the percentage as a number, such as 15 or 2.5."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "1.2.3"}, "Enter the percentage as a number, such as 15 or 2.5."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "NaN"}, "Enter the percentage as a number, such as 15 or 2.5."},
		{"eve-market-average-alert", map[string]string{"item": "34", "percentage": "-5"}, "Enter the percentage as a number, such as 15 or 2.5."},
		{"eve-pause-alert", map[string]string{"alert": "x"}, "Pick the alert from the suggestions, or enter its number."},
		{"eve-pause-alert", map[string]string{"alert": "-1"}, "Pick the alert from the suggestions, or enter its number."},
	} {
		r := a.Command(context.Background(), cmd(tc.command, tc.opts))
		if r.Content != tc.want || r.Title != "" {
			t.Errorf("%s %v = %+v, want content %q", tc.command, tc.opts, r, tc.want)
		}
	}
	if len(c.created) != 0 || len(c.changed) != 0 {
		t.Fatalf("a refused input reached the use case: %v %v", c.created, c.changed)
	}
}

func TestUseCaseFailuresAreAnsweredWithFixedSentences(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{application.ErrNotFound, "You have no alert with that number. Run /eve-list-alerts to see yours."},
		{&application.LimitError{Max: 25}, "You already have 25 alerts, the most allowed. Delete one with /eve-delete-alert first."},
		{&application.StateError{Status: application.Paused}, "That alert is paused, so nothing changed."},
		{fault.New(fault.Validation, "Unknown station. Pick one from the suggestions."), "Unknown station. Pick one from the suggestions."},
		{errors.New("pq: password=hunter2 refused"), "Something went wrong on our side. Please try again in a moment."},
		{fault.New(fault.TransientInfra, "db down at 10.0.0.5"), "Something went wrong on our side. Please try again in a moment."},
	} {
		c := &console{err: tc.err}
		a := discord.New(c)
		for _, r := range []platform.Reply{
			a.Command(context.Background(), cmd("eve-market-price-alert", map[string]string{"item": "34", "price": "5"})),
			a.Command(context.Background(), cmd("eve-pause-alert", map[string]string{"alert": "#3"})),
			a.Command(context.Background(), cmd("eve-delete-alert", map[string]string{"alert": "3"})),
		} {
			if r.Content != tc.want || r.Title != "" {
				t.Errorf("%v -> %+v, want %q", tc.err, r, tc.want)
			}
		}
	}
}

func TestPauseResumeAndDeleteAcceptAHashAndConfirmInAnEmbed(t *testing.T) {
	c := &console{}
	a := discord.New(c)
	for command, what := range map[string]string{"eve-pause-alert": "paused", "eve-resume-alert": "resumed", "eve-delete-alert": "deleted"} {
		r := a.Command(context.Background(), cmd(command, map[string]string{"alert": "#3"}))
		if r.Title != "Alert "+what || len(r.Lines) != 1 || r.Lines[0] != "Alert #3 is "+what+"." {
			t.Errorf("%s = %+v", command, r)
		}
	}
	if strings.Join(c.changed, ",") != "pause:3,resume:3,delete:3" && len(c.changed) != 3 {
		t.Fatalf("changed = %v", c.changed)
	}
}

func TestAutocompleteOffersCatalogEntriesAndOnlyTheCallersAlerts(t *testing.T) {
	c := &console{hits: []application.Hit{{ID: 34, Name: "Tritanium"}}}
	a := discord.New(c)
	for _, focus := range []string{"item", "region", "station"} {
		got := a.Autocomplete(context.Background(), platform.Interaction{Kind: platform.KindAutocomplete, User: alice, Focused: focus, Options: map[string]string{focus: "tri"}})
		if len(got) != 1 || got[0] != (platform.Choice{Name: "Tritanium", Value: "34"}) {
			t.Errorf("%s = %v", focus, got)
		}
	}
	if strings.Join(c.kinds, ",") != "item,region,station" {
		t.Fatalf("kinds = %v", c.kinds)
	}
	got := a.Autocomplete(context.Background(), platform.Interaction{User: alice, Focused: "alert"})
	if len(got) != 1 || got[0] != (platform.Choice{Name: "#3 Tritanium (active)", Value: "3"}) {
		t.Fatalf("alert = %v", got)
	}
	if got := a.Autocomplete(context.Background(), platform.Interaction{User: alice, Focused: "price"}); got != nil {
		t.Fatalf("a free-text option offers %v", got)
	}
	c.err = errors.New("boom")
	if got := a.Autocomplete(context.Background(), platform.Interaction{User: alice, Focused: "item"}); len(got) != 0 {
		t.Fatalf("a failure must offer nothing: %v", got)
	}
}

func TestOnlyTheMarketButtonsAreOwnedAndTheirAnswerIsPlainText(t *testing.T) {
	c := &console{text: "Paused alert #1. Use /eve-resume-alert to restart it."}
	a := discord.New(c)
	if !a.OwnsButton("market:pause:7") || a.OwnsButton("trip:c:1:0:1") || a.OwnsButton("acct:x") {
		t.Fatal("button ownership")
	}
	r := a.Button(context.Background(), platform.Interaction{Kind: platform.KindComponent, User: alice, CustomID: "market:pause:7"})
	if r.Content != c.text || r.Title != "" {
		t.Fatalf("reply = %+v", r)
	}
	c.err = application.ErrNotFound
	if r = a.Button(context.Background(), platform.Interaction{User: alice, CustomID: "market:pause:7"}); r.Content != "You have no alert with that number. Run /eve-list-alerts to see yours." {
		t.Fatalf("not found = %+v", r)
	}
}
