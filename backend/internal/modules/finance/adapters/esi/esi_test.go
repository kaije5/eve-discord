package esi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/adapters/esi"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	lm        = "Tue, 15 Dec 2026 14:34:22 GMT"
	lmLater   = "Tue, 15 Dec 2026 14:39:22 GMT"
	character = 2_112_625_428
	tokenText = "tok-secret-123"

	// 2026-12-15T05:58:09Z and the Last-Modified above, in Unix milliseconds.
	entryAt    = clock.Millis(1_797_314_289_000)
	observedAt = clock.Millis(1_797_345_262_000)
)

var (
	pilot = id.NewCharacter(character)
	token = secret.New(tokenText)
)

type rig struct {
	src  *esi.Source
	mu   sync.Mutex
	seen []*http.Request
}

func newRig(t *testing.T, h http.HandlerFunc) *rig {
	t.Helper()
	r := &rig{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.seen = append(r.seen, req.Clone(req.Context()))
		r.mu.Unlock()
		h(w, req)
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	c, err := platform.New(platform.Config{BaseURL: base, UserAgent: "eve-companion-test/0.1", CompatibilityDate: "2026-12-01",
		Timeout: 5 * time.Second, MaxBodyBytes: 1 << 20}, clock.NewManual(1_800_000_000_000))
	if err != nil {
		t.Fatal(err)
	}
	r.src = esi.New(c)
	return r
}

func entry(journalID int, refType, amount string) string {
	return fmt.Sprintf(`{"id":%d,"ref_type":%q,"amount":%s,"balance":1.0,"context_id":777,"context_id_type":"market_transaction_id","date":"2026-12-15T05:58:09Z","first_party_id":1,"second_party_id":2,"description":"d"}`,
		journalID, refType, amount)
}

// journalPages serves the pages of one journal snapshot; lastModified may vary by page.
func journalPages(rows map[int][]string, lastModified func(page int) string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		w.Header().Set("X-Pages", strconv.Itoa(len(rows)))
		w.Header().Set("Last-Modified", lastModified(page))
		_, _ = w.Write([]byte("[" + strings.Join(rows[page], ",") + "]"))
	}
}

func constant(v string) func(int) string { return func(int) string { return v } }

func TestJournalReadsEveryPageWithTheBearerAndExactSignedISK(t *testing.T) {
	r := newRig(t, journalPages(map[int][]string{
		1: {entry(1, "transaction_tax", "-1500.55")},
		2: {entry(2, "market_transaction", "250000")},
	}, constant(lm)))
	got, err := r.src.Journal(context.Background(), pilot, token)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 2 || got.SkippedInvalid != 0 {
		t.Fatalf("entries = %d, skipped = %d", len(got.Entries), got.SkippedInvalid)
	}
	first, second := got.Entries[0], got.Entries[1]
	if first.ID != 1 || first.RefType != "transaction_tax" || first.Amount != -150_055 {
		t.Errorf("first = %+v", first)
	}
	if first.ContextID == nil || *first.ContextID != 777 || first.ContextIDType == nil || *first.ContextIDType != "market_transaction_id" {
		t.Errorf("context = %v %v", first.ContextID, first.ContextIDType)
	}
	if second.Amount != 25_000_000 {
		t.Errorf("second amount = %d", second.Amount)
	}
	if first.Date != entryAt {
		t.Errorf("date = %d, want %d", first.Date, entryAt)
	}
	if got.ObservedAt == nil || *got.ObservedAt != observedAt {
		t.Errorf("observed = %v", got.ObservedAt)
	}
	if len(r.seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(r.seen))
	}
	for i, req := range r.seen {
		if req.URL.Path != fmt.Sprintf("/characters/%d/wallet/journal", character) || req.URL.Query().Get("page") != strconv.Itoa(i+1) {
			t.Errorf("request %d = %s", i, req.URL)
		}
		if req.Header.Get("Authorization") != "Bearer "+tokenText {
			t.Errorf("request %d lacks the bearer", i)
		}
	}
}

func TestAJournalThatChangesBetweenPagesIsAnErrorNotAPartialRead(t *testing.T) {
	r := newRig(t, journalPages(map[int][]string{
		1: {entry(1, "transaction_tax", "-1")},
		2: {entry(2, "brokers_fee", "-1")},
	}, func(page int) string {
		if page == 1 {
			return lm
		}
		return lmLater
	}))
	_, err := r.src.Journal(context.Background(), pilot, token)
	if err == nil || fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("err = %v (category %v), want a transient failure", err, fault.CategoryOf(err))
	}
}

func TestJournalRowsThatCannotBeReadAreCountedNotGuessed(t *testing.T) {
	r := newRig(t, journalPages(map[int][]string{1: {
		entry(1, "brokers_fee", "-5"),
		`{"id":2,"ref_type":"brokers_fee"}`,
		entry(3, "brokers_fee", "1e3"),
		entry(4, "brokers_fee", `"12"`),
		entry(5, "brokers_fee", "0.001"),
		`{"id":-6,"ref_type":"brokers_fee","amount":-1,"date":"2026-12-15T05:58:09Z"}`,
		`{"id":7,"ref_type":"brokers_fee","amount":-1,"date":"yesterday"}`,
	}}, constant(lm)))
	got, err := r.src.Journal(context.Background(), pilot, token)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Entries) != 1 || got.SkippedInvalid != 6 {
		t.Errorf("entries = %d, skipped = %d, want 1 and 6", len(got.Entries), got.SkippedInvalid)
	}
}

func TestAJournalRowWithoutContextIsKept(t *testing.T) {
	r := newRig(t, journalPages(map[int][]string{1: {
		`{"id":9,"ref_type":"player_donation","amount":10.5,"date":"2026-12-15T05:58:09Z"}`,
	}}, constant(lm)))
	got, err := r.src.Journal(context.Background(), pilot, token)
	if err != nil || len(got.Entries) != 1 {
		t.Fatalf("entries = %v, err = %v", got.Entries, err)
	}
	if e := got.Entries[0]; e.ContextID != nil || e.ContextIDType != nil || e.Amount != 1050 {
		t.Errorf("entry = %+v", e)
	}
}

func transactionJSON(tx int, price string, qty int, buy bool) string {
	return fmt.Sprintf(`{"transaction_id":%d,"journal_ref_id":5,"type_id":34,"quantity":%d,"unit_price":%s,"is_buy":%t,"location_id":60003760,"client_id":9,"date":"2026-12-15T05:58:09Z"}`,
		tx, qty, price, buy)
}

func TestTransactionsAreReadWithExactPriceAndBadRowsAreCounted(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified", lm)
		_, _ = w.Write([]byte("[" + strings.Join([]string{
			transactionJSON(777, "5.25", 40, false),
			`{"transaction_id":"x"}`,
			transactionJSON(778, "5", 0, true),
			transactionJSON(779, "-5", 1, true),
			transactionJSON(780, "1e3", 1, true),
		}, ",") + "]"))
	})
	got, err := r.src.Transactions(context.Background(), pilot, token)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Transactions) != 1 || got.SkippedInvalid != 4 {
		t.Fatalf("transactions = %d, skipped = %d, want 1 and 4", len(got.Transactions), got.SkippedInvalid)
	}
	want := application.WalletTransaction{TransactionID: 777, JournalRefID: 5, TypeID: 34, Quantity: 40, UnitPrice: 525,
		IsBuy: false, LocationID: 60_003_760, Date: entryAt}
	if tx := got.Transactions[0]; tx != want {
		t.Errorf("transaction = %+v, want %+v", tx, want)
	}
	if got.ObservedAt == nil || *got.ObservedAt != observedAt {
		t.Errorf("observed = %v", got.ObservedAt)
	}
	if len(r.seen) != 1 || r.seen[0].URL.Path != fmt.Sprintf("/characters/%d/wallet/transactions", character) {
		t.Errorf("requests = %v", r.seen)
	}
}

func TestARefusedTokenIsAnAuthenticationFailureThatNeverShowsTheToken(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	for name, call := range map[string]func() error{
		"transactions": func() error { _, err := r.src.Transactions(context.Background(), pilot, token); return err },
		"journal":      func() error { _, err := r.src.Journal(context.Background(), pilot, token); return err },
	} {
		err := call()
		if err == nil || fault.CategoryOf(err) != fault.Authentication {
			t.Errorf("%s: err = %v (category %v), want an authentication failure", name, err, fault.CategoryOf(err))
			continue
		}
		if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, errors.Unwrap(err)), tokenText) {
			t.Errorf("%s: the token is in the error", name)
		}
	}
}

func TestAnAnswerThatIsNotAnArrayIsAProtocolError(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified", lm)
		_, _ = w.Write([]byte(`{"error":"nope"}`))
	})
	if _, err := r.src.Transactions(context.Background(), pilot, token); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Errorf("transactions: err = %v", err)
	}
	if _, err := r.src.Journal(context.Background(), pilot, token); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Errorf("journal: err = %v", err)
	}
}

func TestAnAnswerWithoutALastModifiedHasNoObservationTime(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	got, err := r.src.Transactions(context.Background(), pilot, token)
	if err != nil || got.ObservedAt != nil || len(got.Transactions) != 0 {
		t.Errorf("got = %+v, err = %v", got, err)
	}
}
