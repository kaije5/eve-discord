package pgstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

// Two disconnects of one grant: one removes it and owes the purge, the other finds nothing.
func TestTwoDisconnectsOfOneGrantRemoveItOnceAndOweOnePurge(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = true
	res := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { res <- r.svc.Disconnect(ctx, as(ws), char(100)) }()
	}
	var ok, notFound int
	for i := 0; i < 2; i++ {
		switch err := <-res; {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrNotFound):
			notFound++
		default:
			t.Fatalf("err = %v", err)
		}
	}
	if ok != 1 || notFound != 1 {
		t.Fatalf("ok %d notFound %d", ok, notFound)
	}
	if r.count("grants_grants") != 0 || r.count("grants_pending_purges") != 1 || len(r.srv.Revoked) != 1 {
		t.Fatalf("grants %d owed %d revoked %d", r.count("grants_grants"), r.count("grants_pending_purges"), len(r.srv.Revoked))
	}
}

// Disconnects and reconnects of one character racing each other never deadlock and leave a state that
// agrees with itself: at most one grant, and a feature row for exactly the grants that exist.
func TestDisconnectsAndReconnectsRacingNeverDeadlockAndLeaveAConsistentState(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				if (w+i)%2 == 0 {
					sealed := application.Sealed{KeyID: "g1-00000000", Bytes: []byte{1}}
					gid, _ := id.ParseGrant(id.Random{}.Hex())
					if _, _, err := r.store.Connect(ctx, application.NewGrant{ID: gid, Workspace: ws, Character: char(100), OwnerHash: "owner-1",
						Scopes: []string{scopeA}, Features: []string{"inventory"}, Sealed: sealed, Now: t0}); err != nil {
						t.Errorf("connect: %v", err)
					}
				} else if _, err := r.store.Disconnect(ctx, ws, char(100)); err != nil {
					t.Errorf("disconnect: %v", err)
				}
			}
		}(w)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("deadlock: the racing connects and disconnects did not finish")
	}
	grants, features := r.count("grants_grants"), r.count("grants_features")
	if grants > 1 || features != grants {
		t.Fatalf("grants %d features %d", grants, features)
	}
}

// The ciphertext column keeps every byte value as it was written.
func TestTheCiphertextColumnRoundTripsEveryByteValue(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	all := make([]byte, 0, 512)
	for b := 0; b < 256; b++ {
		all = append(all, byte(b))
	}
	all = append(all, 0, 0, 255, 255)
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET refresh_ciphertext = $1`, all); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	cred, err := r.store.Credential(ctx, gs[0].ID)
	if err != nil || cred == nil || string(cred.Sealed.Bytes) != string(all) {
		t.Fatalf("read back %v, %v", cred, err)
	}
}
