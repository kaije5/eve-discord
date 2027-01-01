package pgstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
)

// These tests close G08 coverage rows for Rust store tests (modules/accounts/src/pg.rs) that
// pgstore_test.go does not pin: races between transactions that lock the same rows, idempotent
// relinking and ids that PostgreSQL cannot hold.

func both(a, b func() error) (error, error) {
	var wg sync.WaitGroup
	var ea, eb error
	wg.Add(2)
	go func() { defer wg.Done(); ea = a() }()
	go func() { defer wg.Done(); eb = b() }()
	wg.Wait()
	return ea, eb
}

func TestCharactersSwappingOwnersAtOnceDoNotDeadlock(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(10, "A", "A1"))
	mustLink(t, s, 2, claim(20, "B", "B1"))
	// Each user logs in with the other's character after it was sold to them: two transactions move
	// rows between the same two workspaces in opposite directions.
	ea, eb := both(
		func() error { _, err := s.LinkCharacter(ctx, user(1), claim(20, "B", "B2"), t0); return err },
		func() error { _, err := s.LinkCharacter(ctx, user(2), claim(10, "A", "A2"), t0); return err },
	)
	if ea != nil || eb != nil {
		t.Fatalf("a swap failed: %v / %v", ea, eb)
	}
	one, _ := s.Characters(ctx, user(1))
	two, _ := s.Characters(ctx, user(2))
	if len(one) != 1 || one[0].Name != "B" || len(two) != 1 || two[0].Name != "A" {
		t.Fatalf("after the swap: %+v / %+v", one, two)
	}
	var primaries int
	if err := db.conn.QueryRow(ctx, "SELECT COUNT(*) FROM accounts_characters WHERE is_primary = 1").Scan(&primaries); err != nil || primaries != 2 {
		t.Fatalf("primaries = %d %v", primaries, err)
	}
}

func TestTwoUsersLinkingOneNewCharacterAtOnceLeaveItWithExactlyOne(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	ea, eb := both(
		func() error { _, err := s.LinkCharacter(ctx, user(1), claim(5, "Pilot", "OWNER"), t0); return err },
		func() error { _, err := s.LinkCharacter(ctx, user(2), claim(5, "Pilot", "OWNER"), t0); return err },
	)
	linked, refused := 0, 0
	for _, err := range []error{ea, eb} {
		switch {
		case err == nil:
			linked++
		case errors.Is(err, domain.ErrCharacterOwnedByAnotherUser):
			refused++
		default:
			t.Fatalf("a raw error escaped: %v", err)
		}
	}
	if linked != 1 || refused != 1 || db.count("accounts_characters") != 1 {
		t.Fatalf("linked %d refused %d rows %d", linked, refused, db.count("accounts_characters"))
	}
}

func TestTwoDiscordUsersClaimingOneWebWorkspaceAttachOnlyOne(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	if _, err := s.WebSignIn(ctx, claim(7, "Web", "OWNER"), t0); err != nil {
		t.Fatal(err)
	}
	ea, eb := both(
		func() error { _, err := s.LinkCharacter(ctx, user(1), claim(7, "Web", "OWNER"), t0); return err },
		func() error { _, err := s.LinkCharacter(ctx, user(2), claim(7, "Web", "OWNER"), t0); return err },
	)
	ok, conflict := 0, 0
	for _, err := range []error{ea, eb} {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrCharacterOwnedByAnotherUser):
			conflict++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || conflict != 1 || db.count("accounts_users") != 1 {
		t.Fatalf("attached %d conflicts %d users %d", ok, conflict, db.count("accounts_users"))
	}
}

func TestRelinkingTheSameCharacterIsIdempotentAndKeepsTheFirstLinkTime(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if r := mustLink(t, s, 1, claim(9001, "Alice", "h")); r != domain.Linked {
		t.Fatalf("first link = %v", r)
	}
	later := t0 + 400
	r, err := s.LinkCharacter(ctx, user(1), claim(9001, "Alice Renamed", "h"), later)
	if err != nil || r != domain.AlreadyLinked {
		t.Fatalf("relink = %v %v", r, err)
	}
	chars, _ := s.Characters(ctx, user(1))
	if len(chars) != 1 || chars[0].Name != "Alice Renamed" || chars[0].LinkedAt != t0 {
		t.Fatalf("characters = %+v", chars)
	}
}

func TestADiscordIDAboveTheSignedRangeIsRejectedBeforeAnySQL(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	if _, err := s.LinkCharacter(ctx, user(1<<63), claim(1, "X", "h"), t0); err == nil {
		t.Fatal("an id above i64::MAX was accepted")
	}
	if db.count("accounts_users") != 0 {
		t.Fatal("a row was written for an id PostgreSQL cannot hold")
	}
	if _, err := s.User(ctx, user(1<<64-1)); err == nil {
		t.Fatal("a lookup of an id above i64::MAX did not fail")
	}
}

func TestDeletingAnAccountRacingNewLinksNeverErrorsOrOrphansRows(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	for round := uint64(0); round < 15; round++ {
		u := 200 + round
		mustLink(t, s, u, claim(2000+round*2, "A", "OA"))
		ea, eb := both(
			func() error { _, err := s.DeleteUser(ctx, user(u)); return err },
			func() error { _, err := s.LinkCharacter(ctx, user(u), claim(2001+round*2, "B", "OB"), t0); return err },
		)
		if ea != nil || eb != nil {
			t.Fatalf("round %d: delete %v link %v", round, ea, eb)
		}
		var orphanChars, orphanUsers int
		if err := db.conn.QueryRow(ctx, `SELECT COUNT(*) FROM accounts_characters c
WHERE NOT EXISTS (SELECT 1 FROM accounts_workspaces w WHERE w.workspace_id = c.workspace_id)`).Scan(&orphanChars); err != nil {
			t.Fatal(err)
		}
		if err := db.conn.QueryRow(ctx, `SELECT COUNT(*) FROM accounts_users u
WHERE NOT EXISTS (SELECT 1 FROM accounts_workspaces w WHERE w.workspace_id = u.workspace_id)`).Scan(&orphanUsers); err != nil {
			t.Fatal(err)
		}
		if orphanChars != 0 || orphanUsers != 0 {
			t.Fatalf("round %d: %d characters and %d users without a workspace", round, orphanChars, orphanUsers)
		}
	}
}

func TestAWebSignInThatWaitedForAnUnlinkDoesNotTrustTheOldLink(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(9, "Pilot", "OWNER"))
	var workspace string
	if err := db.conn.QueryRow(ctx, "SELECT workspace_id FROM accounts_characters").Scan(&workspace); err != nil {
		t.Fatal(err)
	}
	// An unlink has locked the workspace and deleted the character, but not committed.
	tx, err := db.conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT 1 FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE", workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM accounts_characters"); err != nil {
		t.Fatal(err)
	}
	type result struct {
		out domain.WebSignIn
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := s.WebSignIn(ctx, claim(9, "Pilot", "OWNER"), t0)
		done <- result{out, err}
	}()
	// Wait until the sign-in is blocked behind the unlink's row lock.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := db.conn.QueryRow(ctx, "SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND datname = current_database()").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sign-in never waited for the unlink")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil {
		t.Fatalf("sign-in: %v", res.err)
	}
	if res.out.Outcome != domain.NewWorkspace || res.out.Workspace.String() == workspace {
		t.Fatalf("the sign-in trusted the unlinked character: %+v (old workspace %s)", res.out, workspace)
	}
}

func TestACharacterLinkedBeforeOwnersWereKeptHasAnUnknownOwnerButStillBelongsToTheWorkspace(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	mustLink(t, s, 1, claim(5, "Five", "A"))
	mustLink(t, s, 2, claim(7, "Seven", "C"))
	mine, ok, err := s.DiscordWorkspace(ctx, user(1))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := db.conn.Exec(ctx, "UPDATE accounts_characters SET owner_hash = NULL WHERE character_id = 5"); err != nil {
		t.Fatal(err)
	}
	owner, found, err := s.CharacterOwner(ctx, mine, char(5))
	if err != nil || !found || owner != "" {
		t.Fatalf("a character without a stored owner: %q %v %v", owner, found, err)
	}
	for name, ch := range map[string]uint64{"another workspace": 7, "unknown": 999} {
		if _, found, err := s.CharacterOwner(ctx, mine, char(ch)); err != nil || found {
			t.Errorf("%s: found=%v err=%v", name, found, err)
		}
	}
}

func TestTwoFirstLinksOfOneUserMakeExactlyOnePrimary(t *testing.T) {
	s, db := setup(t)
	ctx := context.Background()
	ea, eb := both(
		func() error { _, err := s.LinkCharacter(ctx, user(1), claim(10, "A", "OA"), t0); return err },
		func() error { _, err := s.LinkCharacter(ctx, user(1), claim(11, "B", "OB"), t0); return err },
	)
	if ea != nil || eb != nil {
		t.Fatalf("a link failed: %v / %v", ea, eb)
	}
	var total, primaries int
	if err := db.conn.QueryRow(ctx, "SELECT COUNT(*), COUNT(*) FILTER (WHERE is_primary = 1) FROM accounts_characters").Scan(&total, &primaries); err != nil {
		t.Fatal(err)
	}
	if total != 2 || primaries != 1 {
		t.Fatalf("%d characters and %d primaries, want 2 and 1", total, primaries)
	}
}
