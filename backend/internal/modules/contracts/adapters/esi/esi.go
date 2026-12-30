// Package esi reads a character's contracts (scope esi-contracts.read_character_contracts.v1).
// A list is complete or an error: every page, one Last-Modified, one X-Pages. Items are read per
// contract. GET only. The bearer token never appears in an error.
package esi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	contractsGroup = "character-contracts"
	itemsGroup     = "character-contract-items"
	// maxVolumeM3 is the largest volume taken at face value, in cubic metres; anything beyond is a
	// bad value.
	maxVolumeM3 = 1.0e9
	timeLayout  = "2006-01-02T15:04:05Z"
)

// Client is the part of the shared ESI client this adapter uses.
type Client interface {
	GetAllPages(ctx context.Context, pathFor func(page int) string, group string, token secret.Secret) (platform.Paged, error)
	GetAuthed(ctx context.Context, pathAndQuery, group string, token secret.Secret) (platform.Response, error)
}

// API implements application.API over ESI, so the rate budget is shared with everything else.
type API struct{ c Client }

// New returns the adapter.
func New(c Client) *API { return &API{c: c} }

var _ application.API = (*API)(nil)

func protocol(what string) error {
	return fault.New(fault.UpstreamProtocol, "ESI contracts response is not usable: "+what)
}

// rawContract keeps the money fields raw so the exact decimal text is parsed, never a float.
type rawContract struct {
	ContractID      *uint64         `json:"contract_id"`
	Type            *string         `json:"type"`
	Status          *string         `json:"status"`
	IssuerID        *uint64         `json:"issuer_id"`
	AssigneeID      uint64          `json:"assignee_id"`
	AcceptorID      uint64          `json:"acceptor_id"`
	ForCorporation  bool            `json:"for_corporation"`
	StartLocationID *uint64         `json:"start_location_id"`
	EndLocationID   *uint64         `json:"end_location_id"`
	Price           json.RawMessage `json:"price"`
	Reward          json.RawMessage `json:"reward"`
	Collateral      json.RawMessage `json:"collateral"`
	Volume          *float64        `json:"volume"`
	DaysToComplete  *uint32         `json:"days_to_complete"`
	Title           string          `json:"title"`
	DateIssued      *string         `json:"date_issued"`
	DateExpired     *string         `json:"date_expired"`
	DateAccepted    *string         `json:"date_accepted"`
	DateCompleted   *string         `json:"date_completed"`
}

type rawItem struct {
	RecordID    *uint64 `json:"record_id"`
	TypeID      *uint32 `json:"type_id"`
	Quantity    *uint64 `json:"quantity"`
	IsIncluded  *bool   `json:"is_included"`
	IsSingleton bool    `json:"is_singleton"`
	RawQuantity *int64  `json:"raw_quantity"`
}

func parseTime(text string) (clock.Millis, bool) {
	t, err := time.Parse(timeLayout, text)
	if err != nil {
		return 0, false
	}
	return clock.FromTime(t), true
}

func optTime(text *string) (*clock.Millis, bool) {
	if text == nil {
		return nil, true
	}
	v, ok := parseTime(*text)
	if !ok {
		return nil, false
	}
	return &v, true
}

// iskOf reads an absent or null ISK field as zero and refuses a negative or malformed one.
func iskOf(raw json.RawMessage) (money.Price, bool) {
	text := string(bytes.TrimSpace(raw))
	if text == "" || text == "null" {
		return money.Price{}, true
	}
	p, err := money.ParsePrice(text)
	return p, err == nil
}

func parseContract(element json.RawMessage) (application.RawContract, bool) {
	var r rawContract
	if err := json.Unmarshal(element, &r); err != nil {
		return application.RawContract{}, false
	}
	if r.ContractID == nil || r.Type == nil || r.Status == nil || r.IssuerID == nil || r.DateIssued == nil || r.DateExpired == nil {
		return application.RawContract{}, false
	}
	var volume *uint64
	if r.Volume != nil {
		v := *r.Volume
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > maxVolumeM3 {
			return application.RawContract{}, false
		}
		micro := uint64(math.Round(v * 1_000_000))
		volume = &micro
	}
	price, ok1 := iskOf(r.Price)
	reward, ok2 := iskOf(r.Reward)
	collateral, ok3 := iskOf(r.Collateral)
	issued, ok4 := parseTime(*r.DateIssued)
	expired, ok5 := parseTime(*r.DateExpired)
	accepted, ok6 := optTime(r.DateAccepted)
	completed, ok7 := optTime(r.DateCompleted)
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7) {
		return application.RawContract{}, false
	}
	return application.RawContract{ContractID: *r.ContractID, Kind: *r.Type, Status: *r.Status, IssuerID: *r.IssuerID,
		AssigneeID: r.AssigneeID, AcceptorID: r.AcceptorID, ForCorporation: r.ForCorporation,
		StartLocationID: r.StartLocationID, EndLocationID: r.EndLocationID, Price: price, Reward: reward, Collateral: collateral,
		VolumeMicroM3: volume, DaysToComplete: r.DaysToComplete, Title: r.Title, IssuedAt: issued, ExpiresAt: expired,
		AcceptedAt: accepted, CompletedAt: completed}, true
}

// Contracts implements application.API: every contract of ch, or an error. Rows with a missing or
// malformed field are counted and dropped; a body that is not a JSON array is a protocol error.
func (a *API) Contracts(ctx context.Context, ch id.Character, token secret.Secret) (application.Fetched, error) {
	path := func(page int) string { return fmt.Sprintf("/characters/%d/contracts?page=%d", ch.Get(), page) }
	paged, err := a.c.GetAllPages(ctx, path, contractsGroup, token)
	if err != nil {
		return application.Fetched{}, err
	}
	out := application.Fetched{Contracts: []application.RawContract{}}
	for _, body := range paged.Pages {
		var elements []json.RawMessage
		if err := json.Unmarshal(body, &elements); err != nil {
			return application.Fetched{}, protocol("not a JSON array")
		}
		for _, e := range elements {
			c, ok := parseContract(e)
			if !ok {
				out.SkippedInvalid++
				continue
			}
			out.Contracts = append(out.Contracts, c)
		}
	}
	if paged.ObservedAt != 0 {
		at := paged.ObservedAt
		out.ObservedAt = &at
	}
	if paged.Expires != 0 {
		at := paged.Expires
		out.Expires = &at
	}
	return out, nil
}

// Items implements application.API. found is false when ESI answers 404: the items are not
// available to this character (a courier has none; some exchanges are hidden). One unreadable
// item makes the whole list unusable, because a partial list would misprice.
func (a *API) Items(ctx context.Context, ch id.Character, contractID uint64, token secret.Secret) ([]application.RawItem, bool, error) {
	resp, err := a.c.GetAuthed(ctx, fmt.Sprintf("/characters/%d/contracts/%d/items", ch.Get(), contractID), itemsGroup, token)
	if err != nil {
		var e *platform.Error
		if errors.As(err, &e) && e.Kind == platform.KindClient && e.Status == http.StatusNotFound {
			return nil, false, nil
		}
		return nil, false, err
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(resp.Body, &elements); err != nil {
		return nil, false, protocol("not a JSON array")
	}
	items := make([]application.RawItem, 0, len(elements))
	for _, e := range elements {
		var r rawItem
		if err := json.Unmarshal(e, &r); err != nil || r.RecordID == nil || r.TypeID == nil || r.Quantity == nil || r.IsIncluded == nil {
			return nil, false, protocol("a contract item is not readable")
		}
		items = append(items, application.RawItem{Type: id.Type(*r.TypeID), Quantity: *r.Quantity, Included: *r.IsIncluded,
			Singleton: r.IsSingleton, RawQuantity: r.RawQuantity})
	}
	return items, true, nil
}
