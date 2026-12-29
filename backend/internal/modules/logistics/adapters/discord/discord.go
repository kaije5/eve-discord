// Package discord is the Discord side of trips: /eve-trips shows what is outstanding with
// version-checked buttons, and the buttons confirm collection and delivery through the same use
// cases as the web.
//
// A button carries a line id and the totals it was drawn from (trip:c:{line}:{from}:{to}). That is
// not proof of ownership: the line is looked up in the clicking user's own workspace, so another
// user's id answers "not found". Pressing a button twice, or after the same step was confirmed on
// the web, changes nothing. Every answer is a fixed, safe sentence.
package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/discord"
)

const (
	// ActionPrefix is the namespace of the component ids this module handles.
	ActionPrefix = "trip"
	// Command is the slash command.
	Command = "eve-trips"

	maxButtons = 25
	maxText    = 1800
	more       = "More lines are on the web.\n"
)

// Console is what the commands need from the trip use cases.
type Console interface {
	OpenTrips(ctx context.Context, a actor.Actor) ([]application.TripView, error)
	Collect(ctx context.Context, a actor.Actor, line string, expected, target uint64, ch application.Channel) (application.TripView, error)
	Deliver(ctx context.Context, a actor.Actor, line string, expected, target uint64, ch application.Channel) (application.TripView, error)
}

// Workspaces finds the workspace of a Discord user without creating one.
type Workspaces interface {
	FindDiscordWorkspace(ctx context.Context, user id.DiscordUser) (id.Workspace, bool, error)
}

// Card is what /eve-trips shows: text and the buttons under it.
type Card struct {
	Text    string
	Buttons []platform.Button
}

func nameOf(l application.LineView) string {
	if l.TypeName != nil {
		return *l.TypeName
	}
	return fmt.Sprintf("item %d", l.TypeID)
}

func phaseWord(p domain.Phase) string {
	switch p {
	case domain.Draft:
		return "draft"
	case domain.Allocated:
		return "allocated"
	case domain.PartiallyPickedUp:
		return "partly collected"
	case domain.InTransit:
		return "in transit"
	case domain.PartiallyDelivered:
		return "partly delivered"
	case domain.Reconciled:
		return "complete"
	}
	return "cancelled"
}

func label(text string) string {
	if utf8.RuneCountInString(text) <= 80 {
		return text
	}
	return string([]rune(text)[:80])
}

// BuildCard is the card for a user's open trips. Collect buttons appear only for lines that can be
// collected now; deliver buttons for goods the pilot holds.
func BuildCard(trips []application.TripView) Card {
	if len(trips) == 0 {
		return Card{Text: "You have no trips in progress. Plan one on the web."}
	}
	var (
		text    strings.Builder
		buttons []platform.Button
		length  int
	)
	// append adds a row and its button unless either limit would be passed.
	add := func(row string, b *platform.Button) bool {
		n := utf8.RuneCountInString(row)
		if length+n > maxText-len(more) || (b != nil && len(buttons) == maxButtons) {
			return false
		}
		text.WriteString(row)
		length += n
		if b != nil {
			buttons = append(buttons, *b)
		}
		return true
	}
	truncated := false
trips:
	for ti, trip := range trips {
		cancelled := trip.Phase == domain.Cancelled
		heading := fmt.Sprintf("**%s** · %s\n", trip.Name, phaseWord(trip.Phase))
		if cancelled && trip.CustodyOpen {
			heading += "Cancelled. These goods are still with you: deliver them here or mark them returned or lost on the web.\n"
		}
		if !add(heading, nil) {
			truncated = true
			break
		}
		for li, line := range trip.Lines {
			ref := fmt.Sprintf("[%d.%d]", ti+1, li+1)
			name := nameOf(line)
			toCollect := line.ToCollect()
			if cancelled {
				toCollect = 0
			}
			if toCollect > 0 {
				verb := "Buy"
				if line.Leg == domain.Outbound {
					verb = "Take"
				}
				var b *platform.Button
				if line.Leg == domain.Return || line.Allocated {
					b = &platform.Button{
						CustomID: fmt.Sprintf("%s:c:%s:%d:%d", ActionPrefix, line.ID, line.Collected, line.Quantity),
						Label:    label(fmt.Sprintf("%s Collected %d %s", ref, toCollect, name))}
				}
				if !add(fmt.Sprintf("• %s %s %d × %s (%s)\n", ref, verb, toCollect, name, line.RequirementRef), b) {
					truncated = true
					break trips
				}
			}
			if held := line.InCustody(); held > 0 {
				place := trip.OriginLabel
				if line.Leg == domain.Outbound {
					place = trip.DestinationLabel
				}
				b := platform.Button{
					CustomID: fmt.Sprintf("%s:d:%s:%d:%d", ActionPrefix, line.ID, line.Delivered, line.Delivered+held),
					Label:    label(fmt.Sprintf("%s Delivered %d %s", ref, held, name))}
				if !add(fmt.Sprintf("• %s Deliver %d × %s to %s\n", ref, held, name, place), &b) {
					truncated = true
					break trips
				}
			}
		}
		if !add("\n", nil) {
			truncated = true
			break
		}
	}
	if truncated {
		text.WriteString(more)
	}
	return Card{Text: text.String(), Buttons: buttons}
}

// Actions handles /eve-trips and its buttons. It holds only ports.
type Actions struct {
	console Console
	ws      Workspaces
}

// New builds the handler.
func New(c Console, w Workspaces) *Actions { return &Actions{console: c, ws: w} }

// Commands are the slash commands to register.
func (*Actions) Commands() []platform.Command {
	return []platform.Command{{Name: Command, Description: "Shows your trips in progress, with buttons to confirm collection and delivery."}}
}

// OwnsButton says whether a component id is one of this module's.
func (*Actions) OwnsButton(customID string) bool {
	return strings.HasPrefix(customID, ActionPrefix+":")
}

func reply(text string) platform.Reply { return platform.Reply{Title: "Trips", Lines: []string{text}} }

const (
	notFoundText    = "That trip line was not found. Run /eve-trips for your current trips."
	unavailableText = "Trips are unavailable right now. Try again soon."
)

// Command answers /eve-trips: the caller's open trips as a card.
func (a *Actions) Command(ctx context.Context, in platform.Interaction) platform.Reply {
	if in.Command != Command {
		return reply(unavailableText)
	}
	ws, found, err := a.ws.FindDiscordWorkspace(ctx, in.User)
	if err != nil {
		slog.Warn("trip command failed", "command", Command)
		return reply(unavailableText)
	}
	if !found {
		return reply(BuildCard(nil).Text)
	}
	trips, err := a.console.OpenTrips(ctx, authority.Mint(ws))
	if err != nil {
		slog.Warn("trip command failed", "command", Command)
		return reply(failureText(err))
	}
	card := BuildCard(trips)
	return platform.Reply{Title: "Your trips", Lines: []string{card.Text}, Buttons: card.Buttons}
}

// parse reads trip:{verb}:{line}:{from}:{to}.
func parse(customID string) (verb, line string, from, to uint64, ok bool) {
	parts := strings.Split(customID, ":")
	if len(parts) != 5 || parts[0] != ActionPrefix || len(parts[2]) != 32 {
		return
	}
	for i := 0; i < len(parts[2]); i++ {
		if c := parts[2][i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return
		}
	}
	from, err := strconv.ParseUint(parts[3], 10, 64)
	if err != nil {
		return
	}
	to, err = strconv.ParseUint(parts[4], 10, 64)
	if err != nil || (parts[1] != "c" && parts[1] != "d") {
		return
	}
	return parts[1], parts[2], from, to, true
}

// Button runs one button. The answer is always a fixed, safe sentence.
func (a *Actions) Button(ctx context.Context, in platform.Interaction) platform.Reply {
	verb, line, from, to, ok := parse(in.CustomID)
	if !ok {
		return reply(notFoundText)
	}
	// The workspace is the clicking user's own; the line id is only looked up inside it.
	ws, found, err := a.ws.FindDiscordWorkspace(ctx, in.User)
	if err != nil {
		return reply(unavailableText)
	}
	if !found {
		return reply(notFoundText)
	}
	who := authority.Mint(ws)
	var trip application.TripView
	if verb == "c" {
		trip, err = a.console.Collect(ctx, who, line, from, to, application.Discord)
	} else {
		trip, err = a.console.Deliver(ctx, who, line, from, to, application.Discord)
	}
	if err != nil {
		return reply(failureText(err))
	}
	for _, l := range trip.Lines {
		if l.ID != line {
			continue
		}
		if verb == "c" {
			return reply(fmt.Sprintf("Recorded: %d of %d × %s collected. %s is %s.", l.Collected, l.Quantity, nameOf(l), trip.Name, phaseWord(trip.Phase)))
		}
		return reply(fmt.Sprintf("Recorded: %d of %d × %s delivered. %s is %s.", l.Delivered, l.Quantity, nameOf(l), trip.Name, phaseWord(trip.Phase)))
	}
	return reply("Recorded.")
}

// failureText is the sentence for a failed use case. The module's own sentences are safe to show;
// anything else is the generic one, never the cause.
func failureText(err error) string {
	var (
		invalid application.Invalid
		blocked application.Blocked
		fits    *application.DoesNotFit
		short   *application.Insufficient
	)
	switch {
	case errors.Is(err, application.ErrConflict):
		return "This changed since the message was sent. Run /eve-trips for the current state."
	case errors.Is(err, application.ErrNotFound):
		return notFoundText
	case errors.Is(err, application.ErrPaused):
		return "Dispatch is paused."
	case errors.As(err, &invalid):
		return string(invalid)
	case errors.As(err, &blocked):
		return string(blocked)
	case errors.As(err, &fits):
		return fits.Error()
	case errors.As(err, &short):
		return short.Error()
	}
	return unavailableText
}
