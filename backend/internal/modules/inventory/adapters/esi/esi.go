// Package esi reads a character's assets (scope esi-assets.read_assets.v1) through the shared ESI
// client, so the rate budget is shared with market data. A read is complete or it is an error: every
// page, one Last-Modified, one X-Pages, never a half-read list. The bearer token is passed to the
// client and never appears in an error.
package esi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

// assetsGroup is ESI's rate-limit group of the character asset routes.
const assetsGroup = "character-assets"

// Client is the part of the shared ESI client this adapter uses.
type Client interface {
	GetAllPages(ctx context.Context, pathFor func(page int) string, group string, token secret.Secret) (platform.Paged, error)
}

// Assets implements application.AssetsAPI over ESI.
type Assets struct{ c Client }

// NewAssets returns an assets reader on c.
func NewAssets(c Client) *Assets { return &Assets{c} }

var _ application.AssetsAPI = (*Assets)(nil)

// rawAsset has a pointer for every field, so a missing field is told apart from a zero value.
type rawAsset struct {
	ItemID       *uint64 `json:"item_id"`
	TypeID       *uint32 `json:"type_id"`
	Quantity     *uint64 `json:"quantity"`
	LocationID   *uint64 `json:"location_id"`
	LocationType *string `json:"location_type"`
	LocationFlag *string `json:"location_flag"`
	IsSingleton  *bool   `json:"is_singleton"`
}

func kindOf(s string) domain.LocationKind {
	switch s {
	case "station":
		return domain.LocationStation
	case "solar_system":
		return domain.LocationSolarSystem
	case "item":
		return domain.LocationItem
	}
	// A structure or anything else the character may not be able to name.
	return domain.LocationOther
}

func parse(raw json.RawMessage) (domain.AssetRow, bool) {
	var a rawAsset
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&a); err != nil {
		return domain.AssetRow{}, false
	}
	if a.ItemID == nil || a.TypeID == nil || a.Quantity == nil || a.LocationID == nil || a.LocationType == nil || a.LocationFlag == nil || a.IsSingleton == nil {
		return domain.AssetRow{}, false
	}
	return domain.AssetRow{ItemID: *a.ItemID, TypeID: id.Type(*a.TypeID), Quantity: *a.Quantity, LocationID: *a.LocationID,
		LocationKind: kindOf(*a.LocationType), Flag: *a.LocationFlag, Singleton: *a.IsSingleton}, true
}

// CharacterAssets implements application.AssetsAPI. Rows with a missing or malformed field are
// counted and dropped; a body that is not a JSON array is a protocol error.
func (a *Assets) CharacterAssets(ctx context.Context, ch id.Character, token secret.Secret) (application.Fetched, error) {
	path := func(page int) string { return fmt.Sprintf("/characters/%d/assets?page=%d", ch.Get(), page) }
	paged, err := a.c.GetAllPages(ctx, path, assetsGroup, token)
	if err != nil {
		return application.Fetched{}, err
	}
	out := application.Fetched{Rows: []domain.AssetRow{}}
	for _, body := range paged.Pages {
		var elements []json.RawMessage
		if err := json.Unmarshal(body, &elements); err != nil {
			return application.Fetched{}, fault.New(fault.UpstreamProtocol, "ESI asset response is not usable: not a JSON array")
		}
		for _, e := range elements {
			row, ok := parse(e)
			if !ok {
				out.SkippedInvalid++
				continue
			}
			out.Rows = append(out.Rows, row)
		}
	}
	if paged.ObservedAt != 0 {
		at := clock.Millis(paged.ObservedAt)
		out.ObservedAt = &at
	}
	if paged.Expires != 0 {
		at := clock.Millis(paged.Expires)
		out.Expires = &at
	}
	return out, nil
}
