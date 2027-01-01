// Package esi reads the public market routes of ESI for market data. A fetch is complete or it is
// an error: every page, one Last-Modified, one X-Pages, never a partial book. Prices are parsed
// from the JSON number text, never through a float.
package esi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	// MaxOrderPages is the most pages one market may span; a larger X-Pages is a protocol error.
	MaxOrderPages = 50
	ordersGroup   = "market-order"
	historyGroup  = "market-history"
)

// Client is the part of the shared ESI client this adapter uses.
type Client interface {
	GetAllPagesPublic(ctx context.Context, pathFor func(page int) string, group string, ifNoneMatch []string, maxPages int) (platform.Paged, error)
	Get(ctx context.Context, pathAndQuery, group, ifNoneMatch string) (platform.Response, error)
}

// Source implements application.OrdersSource and application.HistorySource over ESI.
type Source struct{ c Client }

// New returns a source reading through c.
func New(c Client) *Source { return &Source{c: c} }

var (
	_ application.OrdersSource  = (*Source)(nil)
	_ application.HistorySource = (*Source)(nil)
)

func protocol(msg string) error {
	return fault.New(fault.UpstreamProtocol, "ESI market response is not usable: "+msg)
}

// elements splits a JSON array into its elements; anything else is a protocol error.
func elements(body []byte) ([]json.RawMessage, error) {
	var out []json.RawMessage
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, protocol("not a JSON array")
	}
	return out, nil
}

type rawOrder struct {
	OrderID      *uint64         `json:"order_id"`
	LocationID   *uint64         `json:"location_id"`
	IsBuyOrder   *bool           `json:"is_buy_order"`
	Price        json.RawMessage `json:"price"`
	VolumeRemain *uint32         `json:"volume_remain"`
	MinVolume    *uint32         `json:"min_volume"`
	Range        *string         `json:"range"`
}

// validRange reports whether text is a range ESI defines: station, solarsystem, region or a jump
// count that fits a byte.
func validRange(text string) bool {
	switch text {
	case "station", "solarsystem", "region":
		return true
	}
	_, err := strconv.ParseUint(text, 10, 8)
	return err == nil
}

// numberText returns the literal of a JSON number, and false for anything else (a string, null,
// an object).
func numberText(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	switch c := raw[0]; {
	case c == '-' || (c >= '0' && c <= '9'):
		return string(raw), true
	}
	return "", false
}

func parseOrder(el json.RawMessage) (domain.Order, bool) {
	var r rawOrder
	if err := json.Unmarshal(el, &r); err != nil {
		return domain.Order{}, false
	}
	if r.OrderID == nil || r.LocationID == nil || r.IsBuyOrder == nil || r.VolumeRemain == nil || r.MinVolume == nil || r.Range == nil || !validRange(*r.Range) {
		return domain.Order{}, false
	}
	text, ok := numberText(r.Price)
	if !ok {
		return domain.Order{}, false
	}
	p, err := money.ParsePrice(text)
	if err != nil || p.Hundredths() <= 0 {
		return domain.Order{}, false
	}
	return domain.Order{LocationID: *r.LocationID, IsBuy: *r.IsBuyOrder, Price: p, VolumeRemain: *r.VolumeRemain, MinVolume: *r.MinVolume}, true
}

// Orders implements application.OrdersSource: every order of one item in one region. pageETags are
// the stored validators of every page; every stored page is requested conditionally and the result
// is NotModified only when all of them answered 304 and the page count is unchanged.
func (s *Source) Orders(ctx context.Context, m market.Market, pageETags []string) (application.OrdersResult, error) {
	path := func(page int) string {
		return fmt.Sprintf("/markets/%d/orders?type_id=%d&order_type=all&page=%d", m.Region, m.Type, page)
	}
	paged, err := s.c.GetAllPagesPublic(ctx, path, ordersGroup, pageETags, MaxOrderPages)
	if err != nil {
		return application.OrdersResult{}, err
	}
	if paged.NotModified {
		return application.OrdersResult{NotModified: true, Expires: paged.Expires}, nil
	}
	if paged.LastModified == "" {
		return application.OrdersResult{}, protocol("orders response has no Last-Modified")
	}
	if paged.ObservedAt == 0 {
		return application.OrdersResult{}, protocol("Last-Modified is not a valid date")
	}
	res := application.OrdersResult{ObservedAt: paged.ObservedAt, ETag: paged.ETag, PageETags: paged.ETags, Expires: paged.Expires}
	for _, body := range paged.Pages {
		els, err := elements(body)
		if err != nil {
			return application.OrdersResult{}, err
		}
		for _, el := range els {
			if o, ok := parseOrder(el); ok {
				res.Orders = append(res.Orders, o)
			} else {
				res.SkippedInvalid++
			}
		}
	}
	return res, nil
}

type rawDay struct {
	Date       *string         `json:"date"`
	Average    json.RawMessage `json:"average"`
	Volume     *uint64         `json:"volume"`
	OrderCount *uint32         `json:"order_count"`
}

func parseDay(el json.RawMessage) (domain.HistoryDay, bool) {
	var r rawDay
	if err := json.Unmarshal(el, &r); err != nil || r.Date == nil || r.Volume == nil || r.OrderCount == nil {
		return domain.HistoryDay{}, false
	}
	d, err := time.Parse("2006-01-02", *r.Date) // strict: two-digit month and day, real calendar dates only
	if err != nil || d.Year() < 1970 {
		return domain.HistoryDay{}, false
	}
	text, ok := numberText(r.Average)
	if !ok {
		return domain.HistoryDay{}, false
	}
	avg, err := money.ParsePrice(text)
	if err != nil {
		return domain.HistoryDay{}, false
	}
	return domain.HistoryDay{Day: domain.UnixDay(d.Unix() / 86400), Average: avg, Volume: *r.Volume, OrderCount: *r.OrderCount}, true
}

// History implements application.HistorySource: the daily history of one item in one region.
func (s *Source) History(ctx context.Context, m market.Market, ifNoneMatch string) (application.HistoryResult, error) {
	resp, err := s.c.Get(ctx, fmt.Sprintf("/markets/%d/history?type_id=%d", m.Region, m.Type), historyGroup, ifNoneMatch)
	if err != nil {
		return application.HistoryResult{}, err
	}
	if resp.Status == http.StatusNotModified {
		return application.HistoryResult{NotModified: true, Expires: resp.Expires}, nil
	}
	els, err := elements(resp.Body)
	if err != nil {
		return application.HistoryResult{}, err
	}
	res := application.HistoryResult{ETag: resp.ETag, Expires: resp.Expires}
	for _, el := range els {
		if d, ok := parseDay(el); ok {
			res.Days = append(res.Days, d)
		}
	}
	return res, nil
}
