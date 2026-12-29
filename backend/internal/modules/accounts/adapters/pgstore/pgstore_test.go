package pgstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const t0 = clock.Millis(1_800_000_000_000)

// raw is a plain connection for assertions on table contents; the statements under test all go
// through the store.
type raw struct {
	t    *testing.T
	conn *pgx.Conn
}

func (r raw) count(table string) int {
	r.t.Helper()
	var n int
	if err := r.conn.QueryRow(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func setup(t *testing.T) (*pgstore.Store, raw) {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 16, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pgstore.New(pool, id.Random{}), raw{t: t, conn: pgtest.Connect(t, db)}
}

func user(n uint64) id.DiscordUser { return id.NewDiscordUser(n) }
func char(n uint64) id.Character   { return id.NewCharacter(n) }
func claim(c uint64, name, owner string) domain.IdentityClaim {
	return domain.IdentityClaim{Character: char(c), Name: name, OwnerHash: owner}
}

func mustLink(t *testing.T, s *pgstore.Store, u uint64, c domain.IdentityClaim) domain.LinkResult {
	t.Helper()
	r, err := s.LinkCharacter(context.Background(), user(u), c, t0)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	return r
}

func TestFirstLinkCreatesWorkspaceAndPrimaryCharacterAndSecondIsNotPrimary(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if r := mustLink(t, s, 1, claim(100, "Alpha", "h1")); r != domain.Linked {
		t.Fatalf("result %v", r)
	}
	if r := mustLink(t, s, 1, claim(101, "Beta", "h2")); r != domain.Linked {
		t.Fatalf("result %v", r)
	}
	if r := mustLink(t, s, 1, claim(100, "Alpha Renamed", "h1")); r != domain.AlreadyLinked {
		t.Fatalf("relink result %v", r)
	}
	chars, err := s.Characters(ctx, user(1))
	if err != nil || len(chars) != 2 {
		t.Fatalf("characters %v %v", chars, err)
	}
	if !chars[0].Primary || chars[1].Primary || chars[0].Name != "Alpha Renamed" {
		t.Fatalf("primary/rename wrong: %+v", chars)
	}
}

func TestTwoWorkspacesNeverSeeEachOthersCharacters(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(100, "A1", "h100"))
	mustLink(t, s, 1, claim(101, "A2", "h101"))
	mustLink(t, s, 2, claim(200, "B1", "h200"))
	wa, ok, _ := s.DiscordWorkspace(ctx, user(1))
	wb, ok2, _ := s.DiscordWorkspace(ctx, user(2))
	if !ok || !ok2 || wa == wb {
		t.Fatalf("workspaces %v %v", wa, wb)
	}
	got, _ := s.WorkspaceCharacters(ctx, wa)
	if len(got) != 2 {
		t.Fatalf("A sees %d", len(got))
	}
	if _, found, _ := s.CharacterOwner(ctx, wb, char(100)); found {
		t.Fatal("character of workspace A visible through workspace B")
	}
	if owner, found, _ := s.CharacterOwner(ctx, wa, char(100)); !found || owner != "h100" {
		t.Fatalf("owner %q %v", owner, found)
	}
}

func TestLinkRefusalsAndSoldCharacterMove(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(100, "A", "h100"))
	// Another user with the same owner hash: refused, the character belongs to a user.
	_, err := s.LinkCharacter(ctx, user(2), claim(100, "A", "h100"), t0)
	if !errors.Is(err, domain.ErrCharacterOwnedByAnotherUser) {
		t.Fatalf("want owned-by-another, got %v", err)
	}
	// A user with a workspace cannot take over a web-only workspace.
	web, err := s.WebSignIn(ctx, claim(300, "W", "h300"), t0)
	if err != nil || web.Outcome != domain.NewWorkspace {
		t.Fatalf("web sign-in %+v %v", web, err)
	}
	if _, err := s.LinkCharacter(ctx, user(1), claim(300, "W", "h300"), t0); !errors.Is(err, domain.ErrWorkspaceMergeRefused) {
		t.Fatalf("want merge refused, got %v", err)
	}
	// A user without a workspace attaches to the web workspace and keeps its characters.
	if r, err := s.LinkCharacter(ctx, user(3), claim(300, "W", "h300"), t0); err != nil || r != domain.Linked {
		t.Fatalf("attach %v %v", r, err)
	}
	if ws, ok, _ := s.DiscordWorkspace(ctx, user(3)); !ok || ws != web.Workspace {
		t.Fatal("discord user not attached to the web workspace")
	}
	// A new owner hash means the character was sold: it moves to the new owner's workspace.
	if _, err := s.LinkCharacter(ctx, user(2), claim(100, "A", "newowner"), t0); err != nil {
		t.Fatalf("sold move: %v", err)
	}
	if chars, _ := s.Characters(ctx, user(1)); len(chars) != 0 {
		t.Fatalf("seller keeps %d characters", len(chars))
	}
	if chars, _ := s.Characters(ctx, user(2)); len(chars) != 1 {
		t.Fatalf("buyer has %d characters", len(chars))
	}
	rem, _ := s.PendingRemovals(ctx)
	if len(rem) != 1 || rem[0].Character != char(100) {
		t.Fatalf("removal not recorded: %+v", rem)
	}
}

func TestWebSignInOutcomesAndOwnerTransfer(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if _, err := s.WebSignIn(ctx, claim(100, "A", ""), t0); !errors.Is(err, domain.ErrOwnerMissing) {
		t.Fatalf("missing owner: %v", err)
	}
	first, err := s.WebSignIn(ctx, claim(100, "A", "h1"), t0)
	if err != nil || first.Outcome != domain.NewWorkspace {
		t.Fatalf("first %+v %v", first, err)
	}
	again, err := s.WebSignIn(ctx, claim(100, "A2", "h1"), t0)
	if err != nil || again.Outcome != domain.Existing || again.Workspace != first.Workspace {
		t.Fatalf("again %+v %v", again, err)
	}
	moved, err := s.WebSignIn(ctx, claim(100, "A", "h2"), t0)
	if err != nil || moved.Outcome != domain.Transferred || moved.Workspace == first.Workspace || moved.Previous == nil || *moved.Previous != first.Workspace {
		t.Fatalf("moved %+v %v", moved, err)
	}
	if old, _ := s.WorkspaceCharacters(ctx, first.Workspace); len(old) != 0 {
		t.Fatalf("old workspace still has %d characters", len(old))
	}
	rem, _ := s.PendingRemovals(ctx)
	if len(rem) != 1 || rem[0].Workspace != first.Workspace || rem[0].Character != char(100) {
		t.Fatalf("removals %+v", rem)
	}
	if err := s.ClearRemoval(ctx, rem[0]); err != nil {
		t.Fatal(err)
	}
	if rem, _ := s.PendingRemovals(ctx); len(rem) != 0 {
		t.Fatalf("removal not cleared: %+v", rem)
	}
}

func TestWebSignInOfOwnerlessCharacterNeedsDiscordFirst(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(100, "A", ""))
	if _, err := s.WebSignIn(ctx, claim(100, "A", "h1"), t0); !errors.Is(err, domain.ErrNeedsDiscordConfirmation) {
		t.Fatalf("got %v", err)
	}
	if n := db.count("accounts_characters"); n != 1 {
		t.Fatalf("characters %d", n)
	}
	// A Discord login that proves the owner fills it in; the web can then sign in.
	mustLink(t, s, 1, claim(100, "A", "h1"))
	if r, err := s.WebSignIn(ctx, claim(100, "A", "h1"), t0); err != nil || r.Outcome != domain.Existing {
		t.Fatalf("after confirm %+v %v", r, err)
	}
	// A later token without an owner never erases the stored one.
	mustLink(t, s, 1, claim(100, "A", ""))
	if o, _, _ := s.CharacterOwner(ctx, mustWorkspace(t, s, 1), char(100)); o != "h1" {
		t.Fatalf("owner erased: %q", o)
	}
}

func mustWorkspace(t *testing.T, s *pgstore.Store, u uint64) id.Workspace {
	t.Helper()
	ws, ok, err := s.DiscordWorkspace(context.Background(), user(u))
	if err != nil || !ok {
		t.Fatalf("workspace of %d: %v %v", u, ok, err)
	}
	return ws
}

func TestUnlinkAllRecordsRemovalsAndKeepsTheWorkspace(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(100, "A", "h1"))
	mustLink(t, s, 1, claim(101, "B", "h2"))
	mustLink(t, s, 2, claim(200, "C", "h3"))
	n, err := s.UnlinkAll(ctx, user(1))
	if err != nil || n != 2 {
		t.Fatalf("unlinked %d %v", n, err)
	}
	if chars, _ := s.Characters(ctx, user(2)); len(chars) != 1 {
		t.Fatal("other workspace affected")
	}
	if rem, _ := s.PendingRemovals(ctx); len(rem) != 2 {
		t.Fatalf("removals %d", len(rem))
	}
	if n := db.count("accounts_users"); n != 2 {
		t.Fatalf("users %d", n)
	}
	if n, err := s.UnlinkAll(ctx, user(99)); err != nil || n != 0 {
		t.Fatalf("unknown user %d %v", n, err)
	}
}

func TestDeleteUserRemovesEverythingOfOneWorkspaceOnly(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(100, "A", "h1"))
	mustLink(t, s, 1, claim(101, "B", "h2"))
	mustLink(t, s, 2, claim(200, "C", "h3"))
	ws := mustWorkspace(t, s, 1)
	removed, err := s.DeleteUser(ctx, user(1))
	if err != nil || removed != 3 {
		t.Fatalf("removed %d %v", removed, err)
	}
	if rec, _ := s.Workspace(ctx, ws); rec != nil {
		t.Fatal("workspace survived")
	}
	if rec, _ := s.User(ctx, user(1)); rec != nil {
		t.Fatal("user survived")
	}
	if n := db.count("accounts_workspaces"); n != 1 {
		t.Fatalf("workspaces %d", n)
	}
	if chars, _ := s.Characters(ctx, user(2)); len(chars) != 1 {
		t.Fatal("other user lost data")
	}
	if n, err := s.DeleteUser(ctx, user(1)); err != nil || n != 0 {
		t.Fatalf("second delete %d %v", n, err)
	}
	// The erased user can start over.
	if r := mustLink(t, s, 1, claim(100, "A", "h1")); r != domain.Linked {
		t.Fatalf("relink %v", r)
	}
}

func TestEnsureDiscordWorkspaceIsStableUnderConcurrency(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	const n = 12
	got := make([]id.Workspace, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], errs[i] = s.EnsureDiscordWorkspace(ctx, user(7), t0)
		}(i)
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i] != got[0] {
			t.Fatalf("call %d: %v %v vs %v", i, got[i], errs[i], got[0])
		}
	}
	if c := db.count("accounts_workspaces"); c != 1 {
		t.Fatalf("workspaces %d", c)
	}
}

func TestConcurrentFirstWebSignInsCreateOneWorkspace(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	const n = 10
	outs := make([]domain.WebSignIn, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outs[i], errs[i] = s.WebSignIn(ctx, claim(100, "A", "h1"), t0)
		}(i)
	}
	wg.Wait()
	created := 0
	for i := range outs {
		if errs[i] != nil || outs[i].Workspace != outs[0].Workspace {
			t.Fatalf("call %d: %+v %v", i, outs[i], errs[i])
		}
		if outs[i].Outcome == domain.NewWorkspace {
			created++
		}
	}
	if created != 1 || db.count("accounts_workspaces") != 1 || db.count("accounts_characters") != 1 {
		t.Fatalf("created %d, rows differ", created)
	}
}

func TestDeleteRacingWebSignInNeverLeavesAnOrphanCharacter(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	for round := 0; round < 8; round++ {
		mustLink(t, s, 1, claim(100, "A", "h1"))
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = s.DeleteUser(ctx, user(1)) }()
		go func() { defer wg.Done(); _, _ = s.WebSignIn(ctx, claim(100, "A", "h1"), t0) }()
		wg.Wait()
		var orphans int
		if err := db.conn.QueryRow(ctx, `SELECT COUNT(*) FROM accounts_characters c
LEFT JOIN accounts_workspaces w USING (workspace_id) WHERE w.workspace_id IS NULL`).Scan(&orphans); err != nil || orphans != 0 {
			t.Fatalf("round %d: orphans %d %v", round, orphans, err)
		}
		_, _ = s.DeleteUser(ctx, user(1))
		if _, err := db.conn.Exec(ctx, `DELETE FROM accounts_characters`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.conn.Exec(ctx, `DELETE FROM accounts_workspaces`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConsentIsKeptOnceAndDeliveryRecordsIgnoreOlderChecks(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if err := s.RecordConsent(ctx, user(1), t0); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordConsent(ctx, user(1), t0+5000); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.User(ctx, user(1))
	if rec == nil || rec.ConsentAt == nil || *rec.ConsentAt != t0 {
		t.Fatalf("consent %+v", rec)
	}
	if !rec.Delivery.IsBlocked() && rec.Delivery.IsOK() {
		t.Fatal("fresh user must be unknown")
	}
	if err := s.RecordDelivery(ctx, user(1), domain.NeedsAttention(domain.CodeBlocked), t0+2000); err != nil {
		t.Fatal(err)
	}
	// An older check that arrives late does not override.
	if err := s.RecordDelivery(ctx, user(1), domain.DeliveryOK(), t0+1000); err != nil {
		t.Fatal(err)
	}
	rec, _ = s.User(ctx, user(1))
	if c, ok := rec.Delivery.Code(); !ok || c != domain.CodeBlocked {
		t.Fatalf("older check overrode newer: %+v", rec.Delivery)
	}
	if err := s.RecordDelivery(ctx, user(1), domain.DeliveryOK(), t0+3000); err != nil {
		t.Fatal(err)
	}
	rec, _ = s.User(ctx, user(1))
	if !rec.Delivery.IsOK() {
		t.Fatalf("newer check ignored: %+v", rec.Delivery)
	}
}

func TestTestSlotAllowsOneClaimPerCooldownEvenUnderConcurrency(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	const n = 8
	claimed := make([]bool, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok, _, err := s.ClaimTestSlot(ctx, user(1), t0, time.Minute)
			if err != nil {
				t.Error(err)
			}
			claimed[i] = ok
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, c := range claimed {
		if c {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d concurrent claims won", wins)
	}
	ok, retry, err := s.ClaimTestSlot(ctx, user(1), t0+20_000, time.Minute)
	if err != nil || ok || retry != 40*time.Second {
		t.Fatalf("within cooldown: %v %v %v", ok, retry, err)
	}
	ok, _, err = s.ClaimTestSlot(ctx, user(1), t0+60_000, time.Minute)
	if err != nil || !ok {
		t.Fatalf("after cooldown: %v %v", ok, err)
	}
}

func TestWorkspaceLookupOfUnknownIdsIsEmptyNotAnError(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if _, ok, err := s.DiscordWorkspace(ctx, user(5)); ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}
	ws, _ := id.ParseWorkspace("00000000000000000000000000000001")
	if rec, err := s.Workspace(ctx, ws); rec != nil || err != nil {
		t.Fatalf("%v %v", rec, err)
	}
	mustLink(t, s, 1, claim(100, "A", "h"))
	rec, _ := s.Workspace(ctx, mustWorkspace(t, s, 1))
	if rec == nil || rec.Discord == nil || *rec.Discord != user(1) {
		t.Fatalf("workspace record %+v", rec)
	}
}

func TestPrimaryMovesToEarliestRemainingWhenPrimaryIsSold(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(100, "A", "h1"))
	if _, err := s.LinkCharacter(ctx, user(1), claim(101, "B", "h2"), t0+10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkCharacter(ctx, user(1), claim(102, "C", "h3"), t0+20); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LinkCharacter(ctx, user(2), claim(100, "A", "bought"), t0+30); err != nil {
		t.Fatal(err)
	}
	chars, _ := s.Characters(ctx, user(1))
	if len(chars) != 2 || !chars[0].Primary || chars[0].Character != char(101) || chars[1].Primary {
		t.Fatalf("primary after sale: %+v", chars)
	}
}
