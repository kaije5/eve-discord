// Package esi reads a character's planetary colonies (scope esi-planets.manage_planets.v1).
// Despite the scope's name this reads only: GET /characters/{id}/planets/ and
// GET /characters/{id}/planets/{planet_id}/. A fetch is complete or an error: every listed
// colony's layout is read, or nothing is returned. The bearer token never appears in an error.
package esi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	planetsGroup = "character-planets"
	// MaxPlanets is more colonies than a character can own (six at most with the highest skills);
	// a larger list is a protocol error, not something to fetch.
	MaxPlanets = 30
	maxUpgrade = 5
)

// Client is the part of the shared ESI client this adapter uses.
type Client interface {
	GetAuthed(ctx context.Context, pathAndQuery, group string, token secret.Secret) (platform.Response, error)
}

// API implements application.API over ESI, so the rate budget is shared with everything else.
type API struct{ c Client }

// New returns the adapter.
func New(c Client) *API { return &API{c: c} }

var _ application.API = (*API)(nil)

func protocol(what string) error {
	return fault.New(fault.UpstreamProtocol, "ESI colonies response is not usable: "+what)
}

type rawSummary struct {
	PlanetID      uint64 `json:"planet_id"`
	PlanetType    string `json:"planet_type"`
	SolarSystemID uint64 `json:"solar_system_id"`
	UpgradeLevel  uint8  `json:"upgrade_level"`
	LastUpdate    string `json:"last_update"`
}

// rawLayout needs both lists: an object without them is not an empty colony but a malformed
// response, and must not replace the last good layout.
type rawLayout struct {
	Pins   *[]rawPin   `json:"pins"`
	Routes *[]rawRoute `json:"routes"`
}

type rawPin struct {
	PinID      uint64      `json:"pin_id"`
	TypeID     uint32      `json:"type_id"`
	Contents   *[]rawStack `json:"contents"`
	Extractor  *rawExtract `json:"extractor_details"`
	Factory    *rawFactory `json:"factory_details"`
	InstallAt  *string     `json:"install_time"`
	ExpiryTime *string     `json:"expiry_time"`
}

type rawStack struct {
	TypeID uint32 `json:"type_id"`
	Amount uint64 `json:"amount"`
}

type rawExtract struct {
	CycleTime uint64  `json:"cycle_time"`
	HeadCount uint32  `json:"head_count"`
	Product   *uint32 `json:"product_type_id"`
	QtyCycle  uint64  `json:"qty_per_cycle"`
}

type rawFactory struct {
	SchematicID *uint32 `json:"schematic_id"`
}

type rawRoute struct {
	RouteID     uint64 `json:"route_id"`
	Source      uint64 `json:"source_pin_id"`
	Destination uint64 `json:"destination_pin_id"`
	ContentType uint32 `json:"content_type_id"`
	Quantity    uint64 `json:"quantity"`
}

func isoTime(text string) (clock.Millis, error) {
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return 0, protocol("invalid timestamp")
	}
	return clock.FromTime(t), nil
}

func optTime(text *string) (*clock.Millis, error) {
	if text == nil {
		return nil, nil
	}
	v, err := isoTime(*text)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// fits reports whether every value is storable as a non-negative 64-bit integer.
func fits(values ...uint64) bool {
	for _, v := range values {
		if v > math.MaxInt64 {
			return false
		}
	}
	return true
}

func convertPin(raw rawPin) (domain.Pin, error) {
	if !fits(raw.PinID) {
		return domain.Pin{}, protocol("pin id out of range")
	}
	p := domain.Pin{PinID: raw.PinID, Type: id.Type(raw.TypeID)}
	if raw.Contents != nil {
		p.Contents = domain.Contents{Observed: true}
		for _, s := range *raw.Contents {
			if !fits(s.Amount) {
				return domain.Pin{}, protocol("amount out of range")
			}
			p.Contents.Stacks = append(p.Contents.Stacks, domain.Stack{Type: id.Type(s.TypeID), Amount: s.Amount})
		}
	}
	install, err := optTime(raw.InstallAt)
	if err != nil {
		return domain.Pin{}, err
	}
	expiry, err := optTime(raw.ExpiryTime)
	if err != nil {
		return domain.Pin{}, err
	}
	switch {
	case raw.Extractor != nil:
		e := raw.Extractor
		if !fits(e.CycleTime, e.QtyCycle) {
			return domain.Pin{}, protocol("extractor value out of range")
		}
		p.Role = domain.RoleExtractor
		p.Extractor = domain.Extractor{CycleSecs: e.CycleTime, QtyPerCycle: e.QtyCycle, Heads: e.HeadCount, Install: install, Expiry: expiry}
		if e.Product != nil {
			t := id.Type(*e.Product)
			p.Extractor.Product = &t
		}
	case raw.Factory != nil:
		p.Role = domain.RoleFactory
		p.Schematic = raw.Factory.SchematicID
	}
	return p, nil
}

func convertLayout(ch id.Character, s rawSummary, raw rawLayout) (domain.Layout, error) {
	if raw.Pins == nil || raw.Routes == nil {
		return domain.Layout{}, protocol("the colony layout has no pins or routes")
	}
	last, err := isoTime(s.LastUpdate)
	if err != nil {
		return domain.Layout{}, err
	}
	l := domain.Layout{Character: ch, PlanetID: s.PlanetID, PlanetType: s.PlanetType, SolarSystemID: s.SolarSystemID,
		UpgradeLevel: s.UpgradeLevel, LastUpdate: last}
	seenPin := map[uint64]bool{}
	for _, rp := range *raw.Pins {
		p, err := convertPin(rp)
		if err != nil {
			return domain.Layout{}, err
		}
		if seenPin[p.PinID] {
			return domain.Layout{}, protocol("a pin appears twice")
		}
		seenPin[p.PinID] = true
		l.Pins = append(l.Pins, p)
	}
	seenRoute := map[uint64]bool{}
	for _, r := range *raw.Routes {
		if !fits(r.RouteID, r.Source, r.Destination, r.Quantity) {
			return domain.Layout{}, protocol("route value out of range")
		}
		if seenRoute[r.RouteID] {
			return domain.Layout{}, protocol("a route appears twice")
		}
		seenRoute[r.RouteID] = true
		l.Routes = append(l.Routes, domain.Route{RouteID: r.RouteID, Source: r.Source, Destination: r.Destination,
			ContentType: id.Type(r.ContentType), Quantity: r.Quantity})
	}
	return l, nil
}

// CharacterColonies implements application.API: every colony of ch with its layout, or an error.
func (a *API) CharacterColonies(ctx context.Context, ch id.Character, token secret.Secret) (application.Fetched, error) {
	listPath := fmt.Sprintf("/characters/%d/planets/", ch.Get())
	list, err := a.c.GetAuthed(ctx, listPath, planetsGroup, token)
	if err != nil {
		return application.Fetched{}, err
	}
	var summaries []rawSummary
	if err := json.Unmarshal(list.Body, &summaries); err != nil {
		return application.Fetched{}, protocol("not a list of colonies")
	}
	if len(summaries) > MaxPlanets {
		return application.Fetched{}, protocol("unexpected number of colonies")
	}
	out := make([]domain.Layout, 0, len(summaries))
	seen := map[uint64]bool{}
	for _, s := range summaries {
		if s.PlanetID == 0 || !fits(s.PlanetID, s.SolarSystemID) || s.UpgradeLevel > maxUpgrade || seen[s.PlanetID] {
			return application.Fetched{}, protocol("a colony summary is not valid")
		}
		seen[s.PlanetID] = true
		if _, err := isoTime(s.LastUpdate); err != nil {
			return application.Fetched{}, err
		}
		resp, err := a.c.GetAuthed(ctx, fmt.Sprintf("%s%d/", listPath, s.PlanetID), planetsGroup, token)
		if err != nil {
			return application.Fetched{}, err
		}
		var raw rawLayout
		if err := json.Unmarshal(resp.Body, &raw); err != nil {
			return application.Fetched{}, protocol("not a colony layout")
		}
		l, err := convertLayout(ch, s, raw)
		if err != nil {
			return application.Fetched{}, err
		}
		out = append(out, l)
	}
	fetched := application.Fetched{Layouts: out}
	if list.Expires != 0 {
		at := list.Expires
		fetched.Expires = &at
	}
	return fetched, nil
}
