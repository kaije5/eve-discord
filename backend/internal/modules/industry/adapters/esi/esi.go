// Package esi reads what industry needs from ESI (L01, ADR 0038): a character's blueprints, live
// industry jobs, skills and standings (each behind its own scope) and two public lists, system
// cost indices and adjusted prices. A list is complete or it is an error; a row that cannot be read
// is counted, and the caller refuses the list. The bearer token never appears in an error or a
// result.
package esi

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	blueprintsGroup = "character-blueprints"
	jobsGroup       = "character-industry-jobs"
	skillsGroup     = "character-skills"
	standingsGroup  = "character-standings"
	systemsGroup    = "industry-systems"
	pricesGroup     = "market-prices"
	// maxIndexPPB is the largest cost index kept: 100 % in parts per billion. A real index is a few
	// percent.
	maxIndexPPB = 1_000_000_000
	// maxStandingMilli: standings run from -10 to 10.
	maxStandingMilli = 10_000
)

// Client is the part of the shared ESI client this adapter uses.
type Client interface {
	Get(ctx context.Context, pathAndQuery, group, ifNoneMatch string) (platform.Response, error)
	GetAuthed(ctx context.Context, pathAndQuery, group string, token secret.Secret) (platform.Response, error)
	GetAllPages(ctx context.Context, pathFor func(page int) string, group string, token secret.Secret) (platform.Paged, error)
}

// API implements application.IndustryAPI, SkillsAPI and CostFeed over ESI, so the rate budget is
// shared with everything else.
type API struct{ c Client }

// New returns the adapter.
func New(c Client) *API { return &API{c: c} }

var (
	_ application.IndustryAPI = (*API)(nil)
	_ application.SkillsAPI   = (*API)(nil)
	_ application.CostFeed    = (*API)(nil)
)

func protocol(what string) error {
	return fault.New(fault.UpstreamProtocol, "ESI industry response is not usable: "+what)
}

var (
	u128Limit = new(big.Int).Lsh(big.NewInt(1), 128) // values at or above this do not fit a u128
	ten       = big.NewInt(10)
)

// scaled reads a JSON number exactly, as a multiple of 10^-scale, rounded half up (away from
// zero). Exponents are accepted (ESI may print 1.2e-05). ok is false for anything that is not a
// finite plain number or does not fit: more than 30 significant digits, an exponent past 60, or a
// result past 128 bits (the limits of the Rust reference, so both reject the same inputs).
func scaled(raw json.RawMessage, scale int) (negative bool, value *big.Int, ok bool) {
	text := strings.TrimSpace(string(raw))
	if rest, found := strings.CutPrefix(text, "-"); found {
		negative, text = true, rest
	}
	mantissa, exponent := text, 0
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		n, err := strconv.ParseInt(strings.TrimPrefix(text[i+1:], "+"), 10, 32)
		if err != nil {
			return false, nil, false
		}
		mantissa, exponent = text[:i], int(n)
	}
	if exponent > 60 || exponent < -60 {
		return false, nil, false
	}
	whole, frac, _ := strings.Cut(mantissa, ".")
	if whole == "" || !digits(whole) || !digits(frac) {
		return false, nil, false
	}
	all := strings.TrimLeft(whole+frac, "0")
	if len(all) > 30 {
		return false, nil, false
	}
	v := new(big.Int)
	if all != "" {
		v.SetString(all, 10)
	}
	shift := scale - (len(frac) - exponent)
	if shift >= 0 {
		if shift > 38 {
			return false, nil, false
		}
		v.Mul(v, new(big.Int).Exp(ten, big.NewInt(int64(shift)), nil))
	} else {
		if -shift > 38 {
			return false, nil, false
		}
		div := new(big.Int).Exp(ten, big.NewInt(int64(-shift)), nil)
		q, r := new(big.Int).QuoRem(v, div, new(big.Int))
		if r.Lsh(r, 1).Cmp(div) >= 0 {
			q.Add(q, big.NewInt(1))
		}
		v = q
	}
	if v.Cmp(u128Limit) >= 0 {
		return false, nil, false
	}
	return negative && v.Sign() != 0, v, true
}

func digits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func elements(body []byte) ([]json.RawMessage, error) {
	var out []json.RawMessage
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, protocol("response is not a JSON array")
	}
	return out, nil
}

// parseAll reads every element, counting those that do not parse.
func parseAll[T any](bodies [][]byte, parse func(json.RawMessage) (T, bool)) ([]T, int, error) {
	var rows []T
	skipped := 0
	for _, body := range bodies {
		list, err := elements(body)
		if err != nil {
			return nil, 0, err
		}
		for _, el := range list {
			if row, ok := parse(el); ok {
				rows = append(rows, row)
			} else {
				skipped++
			}
		}
	}
	return rows, skipped, nil
}

func observed(lastModified string) *clock.Millis {
	t, err := http.ParseTime(lastModified)
	if err != nil {
		return nil
	}
	v := clock.FromTime(t)
	return &v
}

func expiry(e clock.Millis) *clock.Millis {
	if e == 0 {
		return nil
	}
	return &e
}

func fetched[T any](rows []T, skipped int, lastModified string, expires clock.Millis) application.Fetched[T] {
	return application.Fetched[T]{Rows: rows, ObservedAt: observed(lastModified), Expires: expiry(expires), SkippedInvalid: skipped}
}

type rawBlueprint struct {
	ItemID       *uint64 `json:"item_id"`
	TypeID       *uint32 `json:"type_id"`
	LocationID   *uint64 `json:"location_id"`
	LocationFlag *string `json:"location_flag"`
	Quantity     *int64  `json:"quantity"`
	Runs         *int64  `json:"runs"`
	ME           *uint8  `json:"material_efficiency"`
	TE           *uint8  `json:"time_efficiency"`
}

func parseBlueprint(raw json.RawMessage) (application.BlueprintObs, bool) {
	var r rawBlueprint
	if json.Unmarshal(raw, &r) != nil || r.ItemID == nil || r.TypeID == nil || r.LocationID == nil || r.LocationFlag == nil ||
		r.Quantity == nil || r.Runs == nil || r.ME == nil || r.TE == nil {
		return application.BlueprintObs{}, false
	}
	return application.BlueprintObs{ItemID: *r.ItemID, Type: id.Type(*r.TypeID), LocationID: *r.LocationID, LocationFlag: *r.LocationFlag,
		Quantity: *r.Quantity, Runs: *r.Runs, ME: *r.ME, TE: *r.TE}, true
}

// Blueprints implements application.IndustryAPI: every blueprint of ch, or an error unless every
// page was read consistently.
func (a *API) Blueprints(ctx context.Context, ch id.Character, token secret.Secret) (application.Fetched[application.BlueprintObs], error) {
	paged, err := a.c.GetAllPages(ctx, func(page int) string {
		return fmt.Sprintf("/characters/%d/blueprints?page=%d", ch.Get(), page)
	}, blueprintsGroup, token)
	if err != nil {
		return application.Fetched[application.BlueprintObs]{}, err
	}
	rows, skipped, err := parseAll(paged.Pages, parseBlueprint)
	if err != nil {
		return application.Fetched[application.BlueprintObs]{}, err
	}
	return fetched(rows, skipped, paged.LastModified, paged.Expires), nil
}

type rawJob struct {
	JobID         *uint64 `json:"job_id"`
	ActivityID    *uint32 `json:"activity_id"`
	BlueprintID   *uint64 `json:"blueprint_id"`
	BlueprintType *uint32 `json:"blueprint_type_id"`
	ProductType   *uint32 `json:"product_type_id"`
	Runs          *uint64 `json:"runs"`
	FacilityID    *uint64 `json:"facility_id"`
	Status        *string `json:"status"`
	Start         *string `json:"start_date"`
	End           *string `json:"end_date"`
}

func isoTime(text *string) (clock.Millis, bool) {
	if text == nil {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339, *text)
	if err != nil {
		return 0, false
	}
	return clock.FromTime(t), true
}

func parseJob(raw json.RawMessage) (application.JobObs, bool) {
	var r rawJob
	if json.Unmarshal(raw, &r) != nil || r.JobID == nil || r.ActivityID == nil || r.BlueprintID == nil || r.BlueprintType == nil ||
		r.Runs == nil || r.FacilityID == nil || r.Status == nil {
		return application.JobObs{}, false
	}
	start, ok1 := isoTime(r.Start)
	end, ok2 := isoTime(r.End)
	if !ok1 || !ok2 {
		return application.JobObs{}, false
	}
	j := application.JobObs{JobID: *r.JobID, ActivityID: *r.ActivityID, BlueprintItemID: *r.BlueprintID, BlueprintType: id.Type(*r.BlueprintType),
		Runs: *r.Runs, FacilityID: *r.FacilityID, Status: *r.Status, Start: start, End: end}
	if r.ProductType != nil {
		p := id.Type(*r.ProductType)
		j.ProductType = &p
	}
	return j, true
}

// Jobs implements application.IndustryAPI: the live (not completed) industry jobs of ch.
func (a *API) Jobs(ctx context.Context, ch id.Character, token secret.Secret) (application.Fetched[application.JobObs], error) {
	resp, err := a.c.GetAuthed(ctx, fmt.Sprintf("/characters/%d/industry/jobs?include_completed=false", ch.Get()), jobsGroup, token)
	if err != nil {
		return application.Fetched[application.JobObs]{}, err
	}
	rows, skipped, err := parseAll([][]byte{resp.Body}, parseJob)
	if err != nil {
		return application.Fetched[application.JobObs]{}, err
	}
	return fetched(rows, skipped, resp.LastModified, resp.Expires), nil
}

type rawSkills struct {
	Skills *[]json.RawMessage `json:"skills"`
}

type rawSkill struct {
	ID    *uint32 `json:"skill_id"`
	Level *uint8  `json:"active_skill_level"`
}

// Skills implements application.SkillsAPI: the trained skills of ch with the level in effect.
func (a *API) Skills(ctx context.Context, ch id.Character, token secret.Secret) (application.Fetched[application.SkillObs], error) {
	resp, err := a.c.GetAuthed(ctx, fmt.Sprintf("/characters/%d/skills", ch.Get()), skillsGroup, token)
	if err != nil {
		return application.Fetched[application.SkillObs]{}, err
	}
	var raw rawSkills
	if json.Unmarshal(resp.Body, &raw) != nil || raw.Skills == nil {
		return application.Fetched[application.SkillObs]{}, protocol("response is not a skills object")
	}
	var rows []application.SkillObs
	skipped := 0
	for _, el := range *raw.Skills {
		var s rawSkill
		if json.Unmarshal(el, &s) != nil || s.ID == nil || s.Level == nil {
			skipped++
			continue
		}
		rows = append(rows, application.SkillObs{ID: *s.ID, Level: *s.Level})
	}
	return fetched(rows, skipped, resp.LastModified, resp.Expires), nil
}

type rawStanding struct {
	FromID   *uint64         `json:"from_id"`
	FromType *string         `json:"from_type"`
	Standing json.RawMessage `json:"standing"`
}

func parseStanding(raw json.RawMessage) (application.StandingObs, bool) {
	var r rawStanding
	if json.Unmarshal(raw, &r) != nil || r.FromID == nil || r.FromType == nil || r.Standing == nil {
		return application.StandingObs{}, false
	}
	negative, milli, ok := scaled(r.Standing, 3)
	if !ok || !milli.IsInt64() || milli.Int64() > maxStandingMilli {
		return application.StandingObs{}, false
	}
	m := int32(milli.Int64())
	if negative {
		m = -m
	}
	return application.StandingObs{FromID: *r.FromID, FromType: *r.FromType, StandingMilli: m}, true
}

// Standings implements application.SkillsAPI: the standings of ch toward factions, NPC
// corporations and agents, in thousandths.
func (a *API) Standings(ctx context.Context, ch id.Character, token secret.Secret) (application.Fetched[application.StandingObs], error) {
	resp, err := a.c.GetAuthed(ctx, fmt.Sprintf("/characters/%d/standings", ch.Get()), standingsGroup, token)
	if err != nil {
		return application.Fetched[application.StandingObs]{}, err
	}
	rows, skipped, err := parseAll([][]byte{resp.Body}, parseStanding)
	if err != nil {
		return application.Fetched[application.StandingObs]{}, err
	}
	return fetched(rows, skipped, resp.LastModified, resp.Expires), nil
}

type rawSystem struct {
	SystemID *uint32 `json:"solar_system_id"`
	Indices  *[]struct {
		Activity *string         `json:"activity"`
		Index    json.RawMessage `json:"cost_index"`
	} `json:"cost_indices"`
}

// systemRow is a parsed system. absent marks a system with no manufacturing index at all, which
// is simply not listed (not a skipped row).
type systemRow struct {
	index  application.CostIndex
	absent bool
}

func parseSystem(raw json.RawMessage) (systemRow, bool) {
	var r rawSystem
	if json.Unmarshal(raw, &r) != nil || r.SystemID == nil || r.Indices == nil {
		return systemRow{}, false
	}
	for _, e := range *r.Indices {
		if e.Activity == nil || e.Index == nil {
			return systemRow{}, false
		}
	}
	for _, e := range *r.Indices {
		if *e.Activity != "manufacturing" {
			continue
		}
		negative, ppb, ok := scaled(e.Index, 9)
		if !ok || negative || !ppb.IsUint64() || ppb.Uint64() > maxIndexPPB {
			return systemRow{}, false
		}
		return systemRow{index: application.CostIndex{SystemID: *r.SystemID, ManufacturingPPB: ppb.Uint64()}}, true
	}
	return systemRow{absent: true}, true
}

// Systems implements application.CostFeed: every system's manufacturing cost index (public, one
// request for everyone). A system with no manufacturing index is absent; an impossible index is
// skipped.
func (a *API) Systems(ctx context.Context) (application.Fetched[application.CostIndex], error) {
	resp, err := a.c.Get(ctx, "/industry/systems", systemsGroup, "")
	if err != nil {
		return application.Fetched[application.CostIndex]{}, err
	}
	rows, skipped, err := parseAll([][]byte{resp.Body}, parseSystem)
	if err != nil {
		return application.Fetched[application.CostIndex]{}, err
	}
	var out []application.CostIndex
	for _, r := range rows {
		if !r.absent {
			out = append(out, r.index)
		}
	}
	return fetched(out, skipped, resp.LastModified, resp.Expires), nil
}

type rawPrice struct {
	TypeID   *uint32         `json:"type_id"`
	Adjusted json.RawMessage `json:"adjusted_price"`
}

func parsePrice(raw json.RawMessage) (application.Price, bool) {
	var r rawPrice
	if json.Unmarshal(raw, &r) != nil || r.TypeID == nil {
		return application.Price{}, false
	}
	p := application.Price{Type: id.Type(*r.TypeID)}
	// A missing price is unknown, not zero; an explicit null is the same as missing.
	if r.Adjusted == nil || strings.TrimSpace(string(r.Adjusted)) == "null" {
		return p, true
	}
	negative, hundredths, ok := scaled(r.Adjusted, 2)
	if !ok || negative || !hundredths.IsUint64() {
		return application.Price{}, false
	}
	v := hundredths.Uint64()
	p.Adjusted = &v
	return p, true
}

// Prices implements application.CostFeed: CCP's adjusted price of every type (public, one request
// for everyone). A type ESI lists without a price stays unknown.
func (a *API) Prices(ctx context.Context) (application.Fetched[application.Price], error) {
	resp, err := a.c.Get(ctx, "/markets/prices", pricesGroup, "")
	if err != nil {
		return application.Fetched[application.Price]{}, err
	}
	rows, skipped, err := parseAll([][]byte{resp.Body}, parsePrice)
	if err != nil {
		return application.Fetched[application.Price]{}, err
	}
	return fetched(rows, skipped, resp.LastModified, resp.Expires), nil
}
