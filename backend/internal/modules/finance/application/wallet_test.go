package application_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/finance/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

type fakeAPI struct {
	journal application.JournalRead
	trans   application.TransactionsRead
	err     error
	tokens  []secret.Secret
}

func (f *fakeAPI) Journal(_ context.Context, _ id.Character, tok secret.Secret) (application.JournalRead, error) {
	f.tokens = append(f.tokens, tok)
	return f.journal, f.err
}
func (f *fakeAPI) Transactions(_ context.Context, _ id.Character, tok secret.Secret) (application.TransactionsRead, error) {
	f.tokens = append(f.tokens, tok)
	return f.trans, f.err
}

type recordingStore struct {
	application.Store
	commits []application.WalletCommit
	err     error
	purged  []id.Character
}

func (s *recordingStore) CommitWallet(_ context.Context, c application.WalletCommit) (application.CommitReport, error) {
	s.commits = append(s.commits, c)
	return application.CommitReport{}, s.err
}
func (s *recordingStore) PurgeCharacter(_ context.Context, _ id.Workspace, c id.Character) (uint64, error) {
	s.purged = append(s.purged, c)
	return 0, s.err
}

func wsActor(t *testing.T) actor.Actor { return actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") }

func TestTheWalletIsRegisteredAsTheFinanceFeature(t *testing.T) {
	src := application.NewWalletSync(&fakeAPI{}, &recordingStore{}, clock.NewManual(now))
	if src.Name() != "wallet" || src.Feature() != "finance" || src.Scope() != "esi-wallet.read_character_wallet.v1" || src.Interval().Minutes() != 30 {
		t.Fatalf("got %s %s %s %v", src.Name(), src.Feature(), src.Scope(), src.Interval())
	}
}

func TestASyncKeepsTransactionsAndFeeRowsAndCountsTheRest(t *testing.T) {
	ctx0, ctx1 := uint64(777), uint64(0)
	typ := "market_transaction_id"
	obs := clock.Millis(5)
	api := &fakeAPI{
		journal: application.JournalRead{SkippedInvalid: 1, ObservedAt: &obs, Entries: []application.JournalEntry{
			{ID: 5, RefType: "market_transaction", Amount: 32_000, ContextID: &ctx0, ContextIDType: &typ, Date: 10},
			{ID: 7, RefType: "transaction_tax", Amount: -800, ContextID: &ctx0, ContextIDType: &typ, Date: 10},
			{ID: 9, RefType: "player_donation", Amount: 5_000_000, ContextID: &ctx1, Date: 10},
		}},
		trans: application.TransactionsRead{SkippedInvalid: 2, Transactions: []application.WalletTransaction{
			{TransactionID: 777, JournalRefID: 5, TypeID: 34, Quantity: 40, UnitPrice: 800, Date: 10},
			{TransactionID: 778, JournalRefID: 6, TypeID: 34, Quantity: 40, UnitPrice: 800, IsBuy: true, Date: 10},
		}},
	}
	store := &recordingStore{}
	src := application.NewWalletSync(api, store, clock.NewManual(now))
	if _, err := src.Sync(context.Background(), wsActor(t), id.NewCharacter(2112625428), secret.New("tok")); err != nil {
		t.Fatal(err)
	}
	if len(store.commits) != 1 {
		t.Fatalf("%d commits", len(store.commits))
	}
	c := store.commits[0]
	if len(c.Journal) != 2 || len(c.Transactions) != 2 || c.SkippedInvalid != 3 || c.SkippedOther != 1 || c.Now != now || c.ObservedAt == nil || *c.ObservedAt != 5 {
		t.Fatalf("commit %+v", c)
	}
	if c.Journal[0].Kind != domain.MarketTransaction || c.Journal[1].Kind != domain.TransactionTax {
		t.Fatalf("journal %+v", c.Journal)
	}
}

func TestARefusedTokenStagesNothing(t *testing.T) {
	refused := fault.New(fault.Authentication, "ESI refused the access token")
	store := &recordingStore{}
	src := application.NewWalletSync(&fakeAPI{err: refused}, store, clock.NewManual(now))
	_, err := src.Sync(context.Background(), wsActor(t), id.NewCharacter(1), secret.New("tok-secret-123"))
	if !errors.Is(err, refused) || len(store.commits) != 0 {
		t.Fatalf("err %v commits %d", err, len(store.commits))
	}
	if err != nil && (len(err.Error()) == 0 || containsToken(err.Error())) {
		t.Fatalf("the error shows the token: %v", err)
	}
}

func containsToken(s string) bool {
	for i := 0; i+14 <= len(s); i++ {
		if s[i:i+14] == "tok-secret-123" {
			return true
		}
	}
	return false
}

func TestCommitFailuresAreClassifiedForTheJobSystem(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want fault.Category
	}{
		"the workspace is gone": {application.ErrNotFound, fault.PermanentInfra},
		"over the record limit": {application.Invalid("the wallet import would pass the record limit; nothing was imported"), fault.PermanentInfra},
		"storage failure":       {errors.New("connection reset"), fault.TransientInfra},
	} {
		src := application.NewWalletSync(&fakeAPI{}, &recordingStore{err: tc.err}, clock.NewManual(now))
		_, err := src.Sync(context.Background(), wsActor(t), id.NewCharacter(1), secret.New("t"))
		if got := fault.CategoryOf(err); got != tc.want {
			t.Errorf("%s: category %v, want %v (%v)", name, got, tc.want, err)
		}
	}
}

func TestPurgeRunsOnlyForTheFinanceFeatureAndWorksWithImportsOff(t *testing.T) {
	store := &recordingStore{}
	src := application.NewWalletSync(&fakeAPI{}, store, clock.NewManual(now))
	ws := wsActor(t).Workspace()
	if err := src.Purge(context.Background(), ws, id.NewCharacter(1), []string{"assets"}); err != nil || len(store.purged) != 0 {
		t.Fatalf("a grant without finance purged: %v %v", err, store.purged)
	}
	if err := src.Purge(context.Background(), ws, id.NewCharacter(1), []string{"assets", "finance"}); err != nil || len(store.purged) != 1 {
		t.Fatalf("purge: %v %v", err, store.purged)
	}
}

func TestTheEraserRemovesAWorkspaceAndPurgesARemovedCharacter(t *testing.T) {
	store := &recordingStore{}
	er := application.NewEraser(store)
	if er.Module() != "finance" {
		t.Fatal(er.Module())
	}
	ws := wsActor(t).Workspace()
	if err := er.CharacterRemoved(context.Background(), ws, id.NewCharacter(9)); err != nil || len(store.purged) != 1 {
		t.Fatalf("%v %v", err, store.purged)
	}
}

// Mirrors the Rust source test: the slower of the journal and transaction caches decides.
func TestTheReportWaitsForTheSlowerOfTheTwoCaches(t *testing.T) {
	slow, fast := clock.Millis(now).Plus(time.Hour), clock.Millis(now).Plus(30*time.Minute)
	api := &fakeAPI{journal: application.JournalRead{Expires: &fast}, trans: application.TransactionsRead{Expires: &slow}}
	report, err := application.NewWalletSync(api, &recordingStore{}, clock.NewManual(now)).Sync(context.Background(), wsActor(t), id.NewCharacter(1), secret.New("t"))
	if err != nil || report.NextEligibleIn != time.Hour {
		t.Fatalf("%v %v", report, err)
	}
	api = &fakeAPI{journal: application.JournalRead{Expires: &fast}}
	report, _ = application.NewWalletSync(api, &recordingStore{}, clock.NewManual(now)).Sync(context.Background(), wsActor(t), id.NewCharacter(1), secret.New("t"))
	if report.NextEligibleIn != 30*time.Minute {
		t.Fatalf("one known cache: %v", report)
	}
}
