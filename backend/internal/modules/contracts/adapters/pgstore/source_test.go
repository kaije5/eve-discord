package pgstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	ksecret "github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

// fakeAPI is ESI as the source sees it: a contract list and a table of item lists.
type fakeAPI struct {
	mu        sync.Mutex
	list      application.Fetched
	listErr   error
	items     map[uint64]itemAnswer
	itemCalls []uint64
	tokens    []string
}

type itemAnswer struct {
	items []application.RawItem
	found bool
	err   error
}

func (a *fakeAPI) Contracts(_ context.Context, _ id.Character, token ksecret.Secret) (application.Fetched, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = append(a.tokens, token.Reveal())
	return a.list, a.listErr
}

func (a *fakeAPI) Items(_ context.Context, _ id.Character, contractID uint64, _ ksecret.Secret) ([]application.RawItem, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.itemCalls = append(a.itemCalls, contractID)
	r, ok := a.items[contractID]
	if !ok {
		return nil, true, errors.New("no answer prepared for this contract")
	}
	return r.items, r.found, r.err
}

func (a *fakeAPI) answer(contractID uint64, items []application.RawItem, found bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.items == nil {
		a.items = map[uint64]itemAnswer{}
	}
	a.items[contractID] = itemAnswer{items, found, err}
}

func (a *fakeAPI) calls() []uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]uint64(nil), a.itemCalls...)
}

func (a *fakeAPI) resetCalls() { a.mu.Lock(); a.itemCalls = nil; a.mu.Unlock() }

type fakeGuard struct {
	mu        sync.Mutex
	connected bool
	err       error
}

func (g *fakeGuard) Connected(context.Context, id.Workspace, id.Character) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.connected, g.err
}

func (g *fakeGuard) set(connected bool, err error) {
	g.mu.Lock()
	g.connected, g.err = connected, err
	g.mu.Unlock()
}

// rawContract is an open item exchange the character issued, for 5 000 ISK with a 1 200 reward.
func rawContract(contractID uint64, kind, status string) application.RawContract {
	return application.RawContract{ContractID: contractID, Kind: kind, Status: status, IssuerID: char,
		StartLocationID: ptr(uint64(jita)), EndLocationID: ptr(uint64(amarr)), Price: isk(500_000), Reward: isk(120_000),
		VolumeMicroM3: ptr(uint64(1_000_000)), DaysToComplete: ptr(uint32(3)), Title: "t", IssuedAt: at(-day), ExpiresAt: at(10 * day)}
}

func rawItem(t uint32, qty uint64, included bool) application.RawItem {
	return application.RawItem{Type: id.Type(t), Quantity: qty, Included: included}
}

type sourceRig struct {
	*world
	api    *fakeAPI
	guard  *fakeGuard
	source *application.Source
}

func newSourceRig(t *testing.T, contracts ...application.RawContract) *sourceRig {
	t.Helper()
	w := newWorld(t)
	api := &fakeAPI{list: application.Fetched{Contracts: contracts, SkippedInvalid: 1}}
	guard := &fakeGuard{connected: true}
	return &sourceRig{world: w, api: api, guard: guard,
		source: application.NewSource(api, w.store, guard, w.clk, w.publisher)}
}

func (s *sourceRig) sync() error {
	_, err := s.source.Sync(context.Background(), actorOf(wsA), id.NewCharacter(char), ksecret.New("access-token-canary"))
	return err
}

func (s *sourceRig) mustSync() {
	s.t.Helper()
	if err := s.sync(); err != nil {
		s.t.Fatal(err)
	}
}

func (s *sourceRig) sides(o application.Obligation) []string {
	var out []string
	for _, i := range o.Items {
		out = append(out, i.Side.String())
	}
	return out
}

func TestTheSourceAsksOnlyForTheContractsScope(t *testing.T) {
	s := application.NewSource(nil, nil, nil, nil, nil)
	if s.Feature() != "contracts" || s.Name() != "contracts" || application.Scope != "esi-contracts.read_character_contracts.v1" {
		t.Fatalf("%s %s %s", s.Feature(), s.Name(), application.Scope)
	}
	if s.Interval() <= 0 {
		t.Fatal("no interval")
	}
}

func TestTheIssuerReceivesThePriceAndPaysTheReward(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "item_exchange", "outstanding"))
	r.api.answer(1, []application.RawItem{rawItem(34, 100, true), rawItem(35, 7, false)}, true, nil)
	r.mustSync()
	o := r.list()[0]
	if o.Role == nil || *o.Role != domain.Issuer || o.IskIn.Hundredths() != 500_000 || o.IskOut.Hundredths() != 120_000 {
		t.Fatalf("%+v", o)
	}
	if got := r.sides(o); len(got) != 2 || got[0] != "give" || got[1] != "receive" || o.Items[0].Type != 34 || o.Items[1].Type != 35 {
		t.Fatalf("%+v", o.Items)
	}
}

func TestAnAcceptorPaysThePriceAndGetsTheIncludedItems(t *testing.T) {
	c := rawContract(1, "item_exchange", "in_progress")
	c.IssuerID, c.AssigneeID, c.AcceptorID = otherChar, char, char
	c.AcceptedAt = ptr(at(-1_000))
	r := newSourceRig(t, c)
	r.api.answer(1, []application.RawItem{rawItem(34, 100, true)}, true, nil)
	r.mustSync()
	o := r.list()[0]
	if o.Role == nil || *o.Role != domain.Acceptor {
		t.Fatalf("%+v", o)
	}
	// The same ESI terms, seen from the other side.
	if o.IskIn.Hundredths() != 120_000 || o.IskOut.Hundredths() != 500_000 || o.Items[0].Side != domain.Receive {
		t.Fatalf("%+v", o)
	}
	if len(o.Evidence) != 1 || o.Evidence[0].Kind != domain.Accepted || o.Evidence[0].Actor != char {
		t.Fatalf("%+v", o.Evidence)
	}
}

func TestAnOfferNotYetAcceptedIsAnAssigneeObligation(t *testing.T) {
	c := rawContract(1, "item_exchange", "outstanding")
	c.IssuerID, c.AssigneeID = otherChar, char
	r := newSourceRig(t, c)
	r.api.answer(1, []application.RawItem{rawItem(34, 100, true)}, true, nil)
	r.mustSync()
	if o := r.list()[0]; o.Role == nil || *o.Role != domain.Assignee {
		t.Fatalf("%+v", o)
	}
}

func TestContractsThatDoNotConcernTheCharacterAreLeftOutAndCounted(t *testing.T) {
	corp := rawContract(1, "item_exchange", "outstanding")
	corp.ForCorporation = true
	stranger := rawContract(2, "item_exchange", "outstanding")
	stranger.IssuerID, stranger.AssigneeID = otherChar, otherChar+1
	corpAssignee := rawContract(3, "courier", "outstanding")
	corpAssignee.IssuerID, corpAssignee.AssigneeID = otherChar, 98_000_001
	oddStatus := rawContract(6, "courier", "teleported")
	r := newSourceRig(t, corp, stranger, corpAssignee, rawContract(4, "auction", "outstanding"), rawContract(5, "loan", "outstanding"), oddStatus)
	r.mustSync()
	if len(r.list()) != 0 {
		t.Fatalf("%+v", r.list())
	}
	infos, err := r.store.Sources(context.Background(), workspace(wsA))
	if err != nil || len(infos) != 1 {
		t.Fatalf("%v %v", infos, err)
	}
	// One malformed row reported by ESI, plus the contract with a status nobody knows; five rows
	// that are not this character's obligations.
	if infos[0].SkippedInvalid != 2 || infos[0].SkippedOther != 5 {
		t.Fatalf("%+v", infos[0])
	}
	if len(r.api.calls()) != 0 {
		t.Fatal("items were read for contracts that are not the character's")
	}
}

func TestACourierIsSealedWithItsVolumeAndItsItemsAreNeverRead(t *testing.T) {
	c := rawContract(8, "courier", "outstanding")
	c.AssigneeID, c.IssuerID = char, otherChar
	c.Collateral = isk(100_000_000)
	c.VolumeMicroM3 = ptr(uint64(12_500_000_000))
	r := newSourceRig(t, c)
	r.mustSync()
	o := r.list()[0]
	if o.ItemsState != domain.ItemsSealed || o.VolumeMicroM3 == nil || *o.VolumeMicroM3 != 12_500_000_000 ||
		o.Collateral.Hundredths() != 100_000_000 || len(o.Items) != 0 {
		t.Fatalf("%+v", o)
	}
	if len(r.api.calls()) != 0 {
		t.Fatal("a sealed courier's items were read")
	}
}

func TestItemsESIWillNotGiveAreHiddenNotGuessed(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "item_exchange", "outstanding"), rawContract(2, "item_exchange", "outstanding"))
	r.api.answer(1, nil, false, nil)
	r.api.answer(2, nil, true, nil)
	r.mustSync()
	for _, o := range r.list() {
		if o.ItemsState != domain.ItemsHidden || len(o.Items) != 0 {
			t.Fatalf("%+v", o)
		}
	}
}

func TestBlueprintCopiesAndSingletonsKeepTheirKind(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "item_exchange", "outstanding"))
	bpc := rawItem(999, 1, true)
	bpc.Singleton, bpc.RawQuantity = true, ptr(int64(-2))
	ship := rawItem(587, 1, true)
	ship.Singleton, ship.RawQuantity = true, ptr(int64(-1))
	r.api.answer(1, []application.RawItem{bpc, ship, rawItem(34, 5, true), rawItem(35, 0, true)}, true, nil)
	r.mustSync()
	var kinds []domain.ItemKind
	for _, i := range r.list()[0].Items {
		kinds = append(kinds, i.Kind)
	}
	want := []domain.ItemKind{domain.BlueprintCopy, domain.Singleton, domain.Stack}
	if len(kinds) != 3 || kinds[0] != want[0] || kinds[1] != want[1] || kinds[2] != want[2] {
		t.Fatalf("%v", kinds)
	}
}

func TestItemsAreReadOnceAndABacklogIsSpreadOverRuns(t *testing.T) {
	var contracts []application.RawContract
	for i := uint64(1); i <= 30; i++ {
		contracts = append(contracts, rawContract(i, "item_exchange", "outstanding"))
	}
	r := newSourceRig(t, contracts...)
	for i := uint64(1); i <= 30; i++ {
		r.api.answer(i, []application.RawItem{rawItem(34, 1, true)}, true, nil)
	}
	r.mustSync()
	if got := len(r.api.calls()); got != application.MaxItemFetches {
		t.Fatalf("%d reads", got)
	}
	count := func(state domain.ItemsState) int {
		n := 0
		for _, o := range r.list() {
			if o.ItemsState == state {
				n++
			}
		}
		return n
	}
	if count(domain.ItemsPending) != 5 {
		t.Fatalf("%d pending", count(domain.ItemsPending))
	}
	// The next run reads only the five that are still pending.
	r.api.resetCalls()
	r.mustSync()
	if got := len(r.api.calls()); got != 5 || count(domain.ItemsKnown) != 30 {
		t.Fatalf("%d reads, %d known", got, count(domain.ItemsKnown))
	}
	// And a third reads nothing.
	r.api.resetCalls()
	r.mustSync()
	if got := len(r.api.calls()); got != 0 {
		t.Fatalf("%d reads", got)
	}
}

func TestOpenContractsAreReadBeforeFinishedOnesWhenTheBudgetRunsOut(t *testing.T) {
	var contracts []application.RawContract
	for i := uint64(1); i <= 25; i++ {
		done := rawContract(i, "item_exchange", "finished")
		done.IssuedAt = at(-10 * day)
		contracts = append(contracts, done)
	}
	contracts = append(contracts, rawContract(100, "item_exchange", "outstanding"))
	r := newSourceRig(t, contracts...)
	for _, c := range contracts {
		r.api.answer(c.ContractID, []application.RawItem{rawItem(34, 1, true)}, true, nil)
	}
	r.mustSync()
	read := false
	for _, id := range r.api.calls() {
		read = read || id == 100
	}
	if !read {
		t.Fatalf("the open contract waited behind finished ones: %v", r.api.calls())
	}
}

func TestACommittedSyncPublishesTheMarketsOfItsOpenExchanges(t *testing.T) {
	r := newSourceRig(t, rawContract(2, "item_exchange", "outstanding"))
	r.api.answer(2, []application.RawItem{rawItem(34, 100, true)}, true, nil)
	r.mustSync()
	prefix := application.HoldPrefix(workspace(wsA))
	holds, ok := r.demand.of(prefix)
	if !ok || len(holds) != 1 || holds[0].Market.Type != 34 || holds[0].Market.Region != forge {
		t.Fatalf("%+v", holds)
	}
	eraser := application.NewEraser(r.store, r.publisher)
	r.demand.setUnavailable(true)
	if err := eraser.Purge(context.Background(), workspace(wsA), id.NewCharacter(char), []string{"contracts"}); err == nil {
		t.Fatal("a failed hold release reported success")
	}
	if len(r.list()) != 0 {
		t.Fatal("the purge was undone by the failed release")
	}
	r.demand.setUnavailable(false)
	if err := eraser.Purge(context.Background(), workspace(wsA), id.NewCharacter(char), []string{"contracts"}); err != nil {
		t.Fatal(err)
	}
	if holds, _ := r.demand.of(prefix); len(holds) != 0 {
		t.Fatalf("%+v", holds)
	}
}

func TestAFailedDemandPublicationDoesNotFailTheSync(t *testing.T) {
	r := newSourceRig(t, rawContract(2, "item_exchange", "outstanding"))
	r.api.answer(2, []application.RawItem{rawItem(34, 100, true)}, true, nil)
	r.demand.setUnavailable(true)
	r.mustSync()
	if len(r.list()) != 1 {
		t.Fatal("the import was lost")
	}
}

func TestRefreshingTwiceAddsNoRowsVersionsEvidenceOrItems(t *testing.T) {
	accepted := rawContract(1, "courier", "in_progress")
	accepted.IssuerID, accepted.AssigneeID, accepted.AcceptorID = otherChar, char, char
	accepted.AcceptedAt = ptr(at(-1_000))
	r := newSourceRig(t, rawContract(2, "item_exchange", "outstanding"), accepted)
	r.api.answer(2, []application.RawItem{rawItem(34, 100, true)}, true, nil)
	r.mustSync()
	first := r.list()
	r.mustSync()
	second := r.list()
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("%d %d", len(first), len(second))
	}
	for i := range first {
		a, b := first[i], second[i]
		if a.ID != b.ID || a.Version != b.Version || len(a.Items) != len(b.Items) || len(a.Evidence) != len(b.Evidence) || b.Origin != domain.FromESI {
			t.Fatalf("%+v %+v", a, b)
		}
	}
}

func TestAnExpiredOutstandingContractIsStillOutstandingInStorage(t *testing.T) {
	stale := rawContract(1, "courier", "outstanding")
	stale.ExpiresAt = at(-day)
	r := newSourceRig(t, stale)
	r.mustSync()
	o := r.list()[0]
	// ESI's word is stored; the clock is applied when it is shown.
	if o.Status != domain.Outstanding || o.DeadlineAt == nil || *o.DeadlineAt != at(-day) {
		t.Fatalf("%+v", o)
	}
}

func TestAFailedListKeepsThePreviousData(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "courier", "outstanding"))
	r.mustSync()
	r.api.listErr = fault.New(fault.TransientInfra, "page 2 failed")
	err := r.sync()
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
	if len(r.list()) != 1 {
		t.Fatal("the failed read removed data")
	}
}

func TestAFailedItemReadFailsTheRunAndCommitsNothing(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "item_exchange", "outstanding"))
	r.api.answer(1, nil, false, fault.New(fault.Authorization, "token rejected"))
	err := r.sync()
	if fault.CategoryOf(err) != fault.Authorization {
		t.Fatalf("%v", err)
	}
	if len(r.list()) != 0 {
		t.Fatal("a partial read was committed")
	}
}

func TestARevokedGrantBringsNoDataBack(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "courier", "outstanding"))
	r.guard.set(false, nil)
	err := r.sync()
	if fault.CategoryOf(err) != fault.Authorization {
		t.Fatalf("%v", err)
	}
	r.guard.set(false, errors.New("db down"))
	if fault.CategoryOf(r.sync()) != fault.TransientInfra {
		t.Fatal("a failed grant check must be a transient fault")
	}
	if len(r.list()) != 0 {
		t.Fatal("data was committed for a revoked grant")
	}
}

func TestAWorkspaceDeletedMeanwhileIsMissingDataNotATransientFault(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "courier", "outstanding"))
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	if cat := fault.CategoryOf(r.sync()); cat != fault.MissingData {
		t.Fatalf("%v", cat)
	}
}

func TestTheTokenIsPassedToESIAndNeverStored(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "courier", "outstanding"))
	r.mustSync()
	if len(r.api.tokens) != 1 || r.api.tokens[0] != "access-token-canary" {
		t.Fatalf("%v", r.api.tokens)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_obligations WHERE title LIKE '%canary%'`); n != 0 {
		t.Fatal("token text reached storage")
	}
}

func TestPurgeRemovesTheCharactersImports(t *testing.T) {
	r := newSourceRig(t, rawContract(1, "courier", "outstanding"))
	r.mustSync()
	eraser := application.NewEraser(r.store, nil)
	// A purge for a feature this module does not own changes nothing.
	if err := eraser.Purge(context.Background(), workspace(wsA), id.NewCharacter(char), []string{"assets"}); err != nil || len(r.list()) != 1 {
		t.Fatalf("%v %d", err, len(r.list()))
	}
	if err := eraser.Purge(context.Background(), workspace(wsA), id.NewCharacter(char), []string{"assets", "contracts"}); err != nil {
		t.Fatal(err)
	}
	if len(r.list()) != 0 {
		t.Fatal("imports remain")
	}
	r.mustSync()
	if err := eraser.CharacterRemoved(context.Background(), workspace(wsA), id.NewCharacter(char)); err != nil || len(r.list()) != 0 {
		t.Fatalf("%v %d", err, len(r.list()))
	}
	if eraser.Module() != "contracts" || eraser.Name() != "contracts" {
		t.Fatal("names")
	}
}

// Mirrors the Rust source test: the report carries the contract list's cache expiry.
func TestTheReportCarriesTheListsCacheExpiry(t *testing.T) {
	s := newSourceRig(t, rawContract(1, "courier", "outstanding"))
	exp := s.world.clk.Now().Plus(5 * time.Minute)
	s.api.list.Expires = &exp
	report, err := s.source.Sync(context.Background(), actorOf(wsA), id.NewCharacter(char), ksecret.New("t"))
	if err != nil || report.NextEligibleIn != 5*time.Minute {
		t.Fatalf("%v %v", report, err)
	}
}
