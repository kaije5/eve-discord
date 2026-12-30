// Package esi reads a character's wallet from ESI for finance (scope
// esi-wallet.read_character_wallet.v1): the journal, which is paged, and the market transactions.
// A read is complete or it is an error: every page, one Last-Modified, one X-Pages, never a
// partial book. ISK is parsed from the JSON number text, never through a float. The bearer token
// travels as a secret and never appears in an error.
package esi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	journalGroup      = "character-wallet-journal"
	transactionsGroup = "character-wallet-transactions"
)

// Client is the part of the shared ESI client this adapter uses.
type Client interface {
	GetAllPages(ctx context.Context, pathFor func(page int) string, group string, token secret.Secret) (platform.Paged, error)
	GetAuthed(ctx context.Context, pathAndQuery, group string, token secret.Secret) (platform.Response, error)
}

// Source implements application.WalletAPI over ESI.
type Source struct{ c Client }

// New returns a source reading through c.
func New(c Client) *Source { return &Source{c: c} }

var _ application.WalletAPI = (*Source)(nil)

func protocol(msg string) error {
	return fault.New(fault.UpstreamProtocol, "ESI wallet response is not usable: "+msg)
}

// elements splits a JSON array into its elements; anything else is a protocol error.
func elements(body []byte) ([]json.RawMessage, error) {
	var out []json.RawMessage
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, protocol("not a JSON array")
	}
	return out, nil
}

// signedISK reads a JSON number of at most two decimals as exact hundredths. A string, null, an
// exponent or a third decimal is not a figure this adapter will guess at.
func signedISK(raw json.RawMessage) (int64, bool) {
	text := string(bytes.TrimSpace(raw))
	if text == "" || (text[0] != '-' && (text[0] < '0' || text[0] > '9')) {
		return 0, false
	}
	a, err := money.ParseAmount(text)
	if err != nil {
		return 0, false
	}
	return a.Hundredths(), true
}

// parseISO reads 2026-12-15T05:58:09Z and nothing looser.
func parseISO(text string) (clock.Millis, bool) {
	if len(text) != len("2006-01-02T15:04:05Z") {
		return 0, false
	}
	t, err := time.Parse("2006-01-02T15:04:05Z", text)
	if err != nil || t.Year() < 1970 {
		return 0, false
	}
	return clock.FromTime(t), true
}

// observed turns a Last-Modified into the instant ESI generated the list; nil when absent or unreadable.
func observed(lastModified string) *clock.Millis {
	if lastModified == "" {
		return nil
	}
	t, err := http.ParseTime(lastModified)
	if err != nil {
		return nil
	}
	v := clock.FromTime(t)
	return &v
}

// expires is the cache expiry of a response, nil when ESI sent none.
func expires(e clock.Millis) *clock.Millis {
	if e == 0 {
		return nil
	}
	return &e
}

type rawEntry struct {
	ID            *uint64         `json:"id"`
	RefType       *string         `json:"ref_type"`
	Amount        json.RawMessage `json:"amount"`
	ContextID     *uint64         `json:"context_id"`
	ContextIDType *string         `json:"context_id_type"`
	Date          *string         `json:"date"`
}

func parseEntry(el json.RawMessage) (application.JournalEntry, bool) {
	var r rawEntry
	if err := json.Unmarshal(el, &r); err != nil || r.ID == nil || r.RefType == nil || r.Date == nil {
		return application.JournalEntry{}, false
	}
	amount, ok := signedISK(r.Amount)
	if !ok {
		return application.JournalEntry{}, false
	}
	date, ok := parseISO(*r.Date)
	if !ok {
		return application.JournalEntry{}, false
	}
	return application.JournalEntry{ID: *r.ID, RefType: *r.RefType, Amount: amount, ContextID: r.ContextID,
		ContextIDType: r.ContextIDType, Date: date}, true
}

// Journal implements application.WalletAPI: the journal of one character, every page.
func (s *Source) Journal(ctx context.Context, ch id.Character, token secret.Secret) (application.JournalRead, error) {
	path := func(page int) string {
		return fmt.Sprintf("/characters/%d/wallet/journal?page=%d", ch.Get(), page)
	}
	paged, err := s.c.GetAllPages(ctx, path, journalGroup, token)
	if err != nil {
		return application.JournalRead{}, err
	}
	res := application.JournalRead{ObservedAt: observed(paged.LastModified), Expires: expires(paged.Expires)}
	for _, body := range paged.Pages {
		els, err := elements(body)
		if err != nil {
			return application.JournalRead{}, err
		}
		for _, el := range els {
			if e, ok := parseEntry(el); ok {
				res.Entries = append(res.Entries, e)
			} else {
				res.SkippedInvalid++
			}
		}
	}
	return res, nil
}

type rawTransaction struct {
	TransactionID *uint64         `json:"transaction_id"`
	JournalRefID  *uint64         `json:"journal_ref_id"`
	TypeID        *uint32         `json:"type_id"`
	Quantity      *uint64         `json:"quantity"`
	UnitPrice     json.RawMessage `json:"unit_price"`
	IsBuy         *bool           `json:"is_buy"`
	LocationID    *uint64         `json:"location_id"`
	Date          *string         `json:"date"`
}

func parseTransaction(el json.RawMessage) (application.WalletTransaction, bool) {
	var r rawTransaction
	if err := json.Unmarshal(el, &r); err != nil || r.TransactionID == nil || r.JournalRefID == nil || r.TypeID == nil ||
		r.Quantity == nil || r.IsBuy == nil || r.LocationID == nil || r.Date == nil || *r.Quantity == 0 {
		return application.WalletTransaction{}, false
	}
	price, ok := signedISK(r.UnitPrice)
	if !ok || price < 0 {
		return application.WalletTransaction{}, false
	}
	date, ok := parseISO(*r.Date)
	if !ok {
		return application.WalletTransaction{}, false
	}
	return application.WalletTransaction{TransactionID: *r.TransactionID, JournalRefID: *r.JournalRefID, TypeID: *r.TypeID,
		Quantity: *r.Quantity, UnitPrice: price, IsBuy: *r.IsBuy, LocationID: *r.LocationID, Date: date}, true
}

// Transactions implements application.WalletAPI: the recent market transactions of one character
// (one response; ESI does not page it).
func (s *Source) Transactions(ctx context.Context, ch id.Character, token secret.Secret) (application.TransactionsRead, error) {
	resp, err := s.c.GetAuthed(ctx, fmt.Sprintf("/characters/%d/wallet/transactions", ch.Get()), transactionsGroup, token)
	if err != nil {
		return application.TransactionsRead{}, err
	}
	els, err := elements(resp.Body)
	if err != nil {
		return application.TransactionsRead{}, err
	}
	res := application.TransactionsRead{ObservedAt: observed(resp.LastModified), Expires: expires(resp.Expires)}
	for _, el := range els {
		if t, ok := parseTransaction(el); ok {
			res.Transactions = append(res.Transactions, t)
		} else {
			res.SkippedInvalid++
		}
	}
	return res, nil
}
