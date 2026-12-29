package esi_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	contractsesi "github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/esi"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	character = 2_112_625_428
	bearer    = "tok-secret-123"
	lastMod   = "Tue, 15 Dec 2026 14:34:22 GMT"
)

type reply struct {
	status       int
	pages        string
	lastModified string
	body         string
}

type rig struct {
	api     *contractsesi.API
	mu      sync.Mutex
	auth    []string
	replies map[string]reply
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{replies: map[string]reply{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.auth = append(r.auth, req.Header.Get("Authorization"))
		rep, ok := r.replies[req.URL.Path+"?page="+req.URL.Query().Get("page")]
		if !ok {
			rep, ok = r.replies[req.URL.Path]
		}
		r.mu.Unlock()
		if !ok {
			rep = reply{status: 404}
		}
		if rep.pages != "" {
			w.Header().Set("X-Pages", rep.pages)
		}
		if rep.lastModified != "" {
			w.Header().Set("Last-Modified", rep.lastModified)
		}
		if rep.status == 0 {
			rep.status = 200
		}
		w.WriteHeader(rep.status)
		_, _ = w.Write([]byte(rep.body))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	c, err := esi.New(esi.Config{BaseURL: base, UserAgent: "eve-companion-test/0.1", CompatibilityDate: "2026-12-01",
		Timeout: 5 * time.Second, MaxBodyBytes: 1 << 20}, clock.NewManual(clock.Millis(1_000_000)))
	if err != nil {
		t.Fatal(err)
	}
	r.api = contractsesi.New(c)
	return r
}

func listPath() string { return fmt.Sprintf("/characters/%d/contracts", character) }

func itemsPath(contract int) string { return fmt.Sprintf("%s/%d/items", listPath(), contract) }

func contract(cid int, kind, status string) string {
	return fmt.Sprintf(`{"contract_id":%d,"type":"%s","status":"%s","issuer_id":%d,"issuer_corporation_id":9,"assignee_id":0,"acceptor_id":0,`+
		`"availability":"personal","for_corporation":false,"start_location_id":60003760,"end_location_id":60008494,"price":1500000.5,`+
		`"reward":250000,"collateral":0,"volume":12500.25,"days_to_complete":3,"title":"t","date_issued":"2026-12-15T05:58:09Z",`+
		`"date_expired":"2026-12-29T05:58:09Z","date_accepted":"2026-12-15T06:00:00Z"}`, cid, kind, status, character)
}

func (r *rig) page(n, pages int, body ...string) {
	r.replies[fmt.Sprintf("%s?page=%d", listPath(), n)] = reply{pages: fmt.Sprint(pages), lastModified: lastMod, body: "[" + strings.Join(body, ",") + "]"}
}

func (r *rig) fetch() (application.Fetched, error) {
	return r.api.Contracts(context.Background(), id.NewCharacter(character), secret.New(bearer))
}

func (r *rig) items(contractID uint64) ([]application.RawItem, bool, error) {
	return r.api.Items(context.Background(), id.NewCharacter(character), contractID, secret.New(bearer))
}

func TestReadsEveryPageWithBearerAndExactISK(t *testing.T) {
	r := newRig(t)
	r.page(1, 2, contract(1, "item_exchange", "outstanding"))
	r.page(2, 2, contract(2, "courier", "in_progress"))
	got, err := r.fetch()
	if err != nil || len(got.Contracts) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	first := got.Contracts[0]
	if first.Price.Hundredths() != 150_000_050 || first.Reward.Hundredths() != 25_000_000 || first.Collateral.Hundredths() != 0 {
		t.Fatalf("money %+v", first)
	}
	if first.VolumeMicroM3 == nil || *first.VolumeMicroM3 != 12_500_250_000 || first.StartLocationID == nil || *first.StartLocationID != 60_003_760 {
		t.Fatalf("%+v", first)
	}
	if first.DaysToComplete == nil || *first.DaysToComplete != 3 || first.AcceptedAt == nil || *first.AcceptedAt != 1_797_314_400_000 || first.CompletedAt != nil {
		t.Fatalf("%+v", first)
	}
	if first.Kind != "item_exchange" || first.Status != "outstanding" || first.IssuerID != character || first.IssuedAt != 1_797_314_289_000 {
		t.Fatalf("%+v", first)
	}
	if got.ObservedAt == nil || *got.ObservedAt == 0 {
		t.Fatal("no observation time")
	}
	for _, a := range r.auth {
		if a != "Bearer "+bearer {
			t.Fatalf("authorization %q", a)
		}
	}
}

func TestAPageSetThatChangesIsAnErrorAndKeepsNothing(t *testing.T) {
	r := newRig(t)
	r.page(1, 2, contract(1, "item_exchange", "outstanding"))
	r.replies[listPath()+"?page=2"] = reply{pages: "2", lastModified: "Tue, 15 Dec 2026 14:39:22 GMT", body: "[" + contract(2, "courier", "outstanding") + "]"}
	got, err := r.fetch()
	if err == nil || len(got.Contracts) != 0 || fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v %v", got, err)
	}
}

func TestInvalidRowsAreCountedNotGuessed(t *testing.T) {
	r := newRig(t)
	bad := map[string]string{
		"missing fields":     `{"contract_id":2,"type":"courier"}`,
		"negative price":     strings.Replace(contract(3, "courier", "outstanding"), `"price":1500000.5`, `"price":-1`, 1),
		"price as text":      strings.Replace(contract(4, "courier", "outstanding"), `"price":1500000.5`, `"price":"12"`, 1),
		"sub-cent price":     strings.Replace(contract(5, "courier", "outstanding"), `"price":1500000.5`, `"price":0.001`, 1),
		"huge volume":        strings.Replace(contract(6, "courier", "outstanding"), `"volume":12500.25`, `"volume":2e9`, 1),
		"negative volume":    strings.Replace(contract(7, "courier", "outstanding"), `"volume":12500.25`, `"volume":-1`, 1),
		"bad date":           strings.Replace(contract(8, "courier", "outstanding"), `2026-12-15T05:58:09Z`, `yesterday`, 1),
		"date with offset":   strings.Replace(contract(9, "courier", "outstanding"), `2026-12-15T05:58:09Z`, `2026-12-15T05:58:09+01:00`, 1),
		"id as text":         strings.Replace(contract(10, "courier", "outstanding"), `"contract_id":10`, `"contract_id":"10"`, 1),
		"negative issuer id": strings.Replace(contract(11, "courier", "outstanding"), fmt.Sprintf(`"issuer_id":%d`, character), `"issuer_id":-5`, 1),
	}
	rows := []string{contract(1, "item_exchange", "outstanding")}
	for _, b := range bad {
		rows = append(rows, b)
	}
	r.page(1, 1, rows...)
	got, err := r.fetch()
	if err != nil || len(got.Contracts) != 1 || int(got.SkippedInvalid) != len(bad) {
		t.Fatalf("%d contracts, %d skipped, want %d: %v", len(got.Contracts), got.SkippedInvalid, len(bad), err)
	}
}

func TestAbsentOrNullMoneyIsZeroAndAbsentVolumeIsUnknown(t *testing.T) {
	r := newRig(t)
	row := `{"contract_id":5,"type":"item_exchange","status":"outstanding","issuer_id":1,"price":null,"title":"x",` +
		`"date_issued":"2026-12-15T05:58:09Z","date_expired":"2026-12-29T05:58:09Z"}`
	r.page(1, 1, row)
	got, err := r.fetch()
	if err != nil || len(got.Contracts) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	c := got.Contracts[0]
	if c.Price.Hundredths() != 0 || c.Reward.Hundredths() != 0 || c.VolumeMicroM3 != nil || c.StartLocationID != nil {
		t.Fatalf("%+v", c)
	}
}

func TestAnEmptyListIsACompleteRead(t *testing.T) {
	r := newRig(t)
	r.page(1, 1)
	got, err := r.fetch()
	if err != nil || got.Contracts == nil || len(got.Contracts) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}

func TestTooManyPagesIsAProtocolError(t *testing.T) {
	r := newRig(t)
	r.page(1, 501)
	if _, err := r.fetch(); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("%v", err)
	}
}

func TestABodyThatIsNotAnArrayIsAProtocolError(t *testing.T) {
	r := newRig(t)
	r.replies[listPath()+"?page=1"] = reply{pages: "1", lastModified: lastMod, body: `{"error":"x"}`}
	if _, err := r.fetch(); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("%v", err)
	}
}

func TestARefusedTokenErrorNeverShowsTheToken(t *testing.T) {
	r := newRig(t)
	r.replies[listPath()+"?page=1"] = reply{status: 403}
	_, err := r.fetch()
	if fault.CategoryOf(err) != fault.Authentication {
		t.Fatalf("%v", err)
	}
	if strings.Contains(fmt.Sprintf("%v%+v", err, err), bearer) {
		t.Fatal("the token is in the error")
	}
}

func TestItemsAreParsedWithTheirFlags(t *testing.T) {
	r := newRig(t)
	r.replies[itemsPath(7)] = reply{body: `[{"record_id":1,"type_id":34,"quantity":500,"is_included":true,"is_singleton":false},` +
		`{"record_id":2,"type_id":999,"quantity":1,"raw_quantity":-2,"is_included":false,"is_singleton":true}]`}
	items, found, err := r.items(7)
	if err != nil || !found || len(items) != 2 {
		t.Fatalf("%v %v %v", items, found, err)
	}
	if !items[0].Included || items[0].Singleton || items[0].Quantity != 500 || items[0].Type != 34 || items[0].RawQuantity != nil {
		t.Fatalf("%+v", items[0])
	}
	if items[1].RawQuantity == nil || *items[1].RawQuantity != -2 || items[1].Included || !items[1].Singleton {
		t.Fatalf("%+v", items[1])
	}
}

func TestA404MeansItemsAreNotAvailable(t *testing.T) {
	r := newRig(t)
	r.replies[itemsPath(7)] = reply{status: 404}
	items, found, err := r.items(7)
	if err != nil || found || items != nil {
		t.Fatalf("%v %v %v", items, found, err)
	}
}

func TestOtherItemFailuresStayErrors(t *testing.T) {
	r := newRig(t)
	r.replies[itemsPath(7)] = reply{status: 503}
	if _, _, err := r.items(7); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
	r.replies[itemsPath(8)] = reply{status: 403}
	if _, _, err := r.items(8); fault.CategoryOf(err) != fault.Authentication {
		t.Fatalf("%v", err)
	}
}

func TestOneUnreadableItemMakesTheWholeListUnusable(t *testing.T) {
	r := newRig(t)
	r.replies[itemsPath(7)] = reply{body: `[{"record_id":1,"type_id":34,"quantity":500,"is_included":true},{"record_id":2,"type_id":"x"}]`}
	if _, found, err := r.items(7); fault.CategoryOf(err) != fault.UpstreamProtocol || found {
		t.Fatalf("%v %v", found, err)
	}
	r.replies[itemsPath(8)] = reply{body: `{}`}
	if _, _, err := r.items(8); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("%v", err)
	}
}
