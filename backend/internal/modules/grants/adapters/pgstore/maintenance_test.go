package pgstore_test

// Key rotation and the purge sweep of the grants module (G06.7B, ported from
// modules/grants/src/rotation.rs and purge.rs). The sweep and the rotation run here as the
// Maintenance use case, which needs no grants service, so they work with grants or imports switched
// off. Every race the module has to survive is played at its exact point with a hook.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/vault"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

// rotated is the ring after a key change: key 2 current, key 1 kept to open.
func rotated(t *testing.T) *vault.Ring {
	t.Helper()
	ring, err := vault.New(key(2), key(1))
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func (r *rig) maintenance(v application.Vault, store application.MaintenanceStore, batch int) *application.Maintenance {
	if store == nil {
		store = r.store
	}
	return application.NewMaintenance(application.MaintenanceDeps{Store: store, Vault: v, Purgers: []application.Purger{r.purger}, Clock: r.clk, Batch: batch})
}

// stored is the key id and ciphertext of a grant row.
func (r *rig) stored(g id.Grant) (keyID string, ct []byte, gen int64) {
	r.t.Helper()
	if err := r.raw.QueryRow(context.Background(), `SELECT key_id, refresh_ciphertext, generation FROM grants_grants WHERE grant_id = $1`, g.String()).Scan(&keyID, &ct, &gen); err != nil {
		r.t.Fatal(err)
	}
	return
}

// refreshToken opens the stored credential of a grant with the ring.
func (r *rig) refreshToken(v application.Vault, g id.Grant) string {
	r.t.Helper()
	c, err := r.store.Credential(context.Background(), g)
	if err != nil || c == nil {
		r.t.Fatalf("credential: %v %v", c, err)
	}
	plain, err := v.Open(c.Sealed, application.Binding{Grant: c.Grant.ID, Workspace: c.Grant.Workspace, Character: c.Grant.Character})
	if err != nil {
		r.t.Fatalf("open: %v", err)
	}
	return plain.Reveal()
}

// consentMany links and consents characters 100.. one minute apart, so their order is fixed.
func (r *rig) consentMany(ws id.Workspace, n int) []id.Grant {
	r.t.Helper()
	var out []id.Grant
	for i := 0; i < n; i++ {
		ch := uint64(100 + i)
		r.link(ws, ch, "owner")
		if err := r.consent(ws, ch, "owner", "inventory"); err != nil {
			r.t.Fatal(err)
		}
		r.clk.Advance(time.Minute)
	}
	gs, err := r.svc.List(context.Background(), as(ws))
	if err != nil {
		r.t.Fatal(err)
	}
	for _, g := range gs {
		out = append(out, g.ID)
	}
	return out
}

func TestRotationReSealsEveryOldRowKeepingGenerationStatusAndTheToken(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	gids := r.consentMany(ws, 2)
	if _, err := r.raw.Exec(context.Background(), `UPDATE grants_grants SET status = 'needs_reauth' WHERE grant_id = $1`, gids[1].String()); err != nil {
		t.Fatal(err)
	}
	before := []string{r.refreshToken(r.vault, gids[0]), r.refreshToken(r.vault, gids[1])}
	ring := rotated(t)
	m := r.maintenance(ring, nil, 0)

	rep, err := m.RotateKeys(context.Background())
	if err != nil || rep != (application.RotationReport{Rewritten: 2}) {
		t.Fatalf("%+v %v", rep, err)
	}
	for i, g := range gids {
		kid, _, gen := r.stored(g)
		if kid != ring.CurrentKeyID() || gen != 1 {
			t.Fatalf("grant %d: key %s generation %d", i, kid, gen)
		}
		if got := r.refreshToken(ring, g); got != before[i] {
			t.Fatalf("grant %d: the credential changed", i)
		}
	}
	if r.status(gids[1]) != "needs_reauth" {
		t.Fatal("rotation changed a status")
	}
	if rep, err = m.RotateKeys(context.Background()); err != nil || rep != (application.RotationReport{}) {
		t.Fatalf("a second run found work: %+v %v", rep, err)
	}
}

func TestRotationReadsOnlyABatchAndAnUnreadableRowNeverBlocksTheOthers(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	gids := r.consentMany(ws, 5)
	ctx := context.Background()
	// Oldest first: a key this process does not have, a Rust row, a tampered value, then two good rows.
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET key_id = 'g1-0badc0de' WHERE grant_id = $1`, gids[0].String()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET key_id = 'deadbeef' WHERE grant_id = $1`, gids[1].String()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET refresh_ciphertext = '\x0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20' WHERE grant_id = $1`, gids[2].String()); err != nil {
		t.Fatal(err)
	}
	untouched := map[id.Grant][]byte{}
	for _, g := range gids[:3] {
		_, ct, _ := r.stored(g)
		untouched[g] = ct
	}
	ring := rotated(t)
	m := r.maintenance(ring, nil, 1)

	rep, err := m.RotateKeys(ctx)
	if err != nil || rep.Rewritten != 1 {
		t.Fatalf("one batch must reach past the unreadable rows: %+v %v", rep, err)
	}
	if rep.Unreadable != 2 {
		t.Fatalf("the unknown-key and tampered rows are counted, the Rust row is not looked at: %+v", rep)
	}
	if kid, _, _ := r.stored(gids[3]); kid != ring.CurrentKeyID() {
		t.Fatal("the first readable row was not re-sealed")
	}
	if kid, _, _ := r.stored(gids[4]); kid == ring.CurrentKeyID() {
		t.Fatal("a batch of one re-sealed two rows")
	}
	for g, ct := range untouched {
		if _, now, _ := r.stored(g); !bytes.Equal(now, ct) {
			t.Fatal("an unreadable row was changed")
		}
	}
	// The next run finishes the rest and still does not touch the unreadable rows.
	if rep, err = m.RotateKeys(ctx); err != nil || rep.Rewritten != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
}

// racing wraps the store so a test can act at the exact moment between two of its steps.
type racing struct {
	application.MaintenanceStore
	beforeReplace func()
	afterPending  func()
	beforePurge   func()
}

func (s racing) ReplaceCiphertext(ctx context.Context, g id.Grant, gen int64, expected, sealed application.Sealed, now clock.Millis) (bool, error) {
	if s.beforeReplace != nil {
		s.beforeReplace()
	}
	return s.MaintenanceStore.ReplaceCiphertext(ctx, g, gen, expected, sealed, now)
}

func (s racing) PendingPurges(ctx context.Context) ([]application.Purge, error) {
	p, err := s.MaintenanceStore.PendingPurges(ctx)
	if s.afterPending != nil {
		s.afterPending()
	}
	return p, err
}

func (s racing) PurgeOwed(ctx context.Context, p application.Purge, purge func(context.Context, []string) error) error {
	if s.beforePurge != nil {
		s.beforePurge()
	}
	return s.MaintenanceStore.PurgeOwed(ctx, p, purge)
}

func TestRotationNeverReplacesARefreshTokenStoredAfterItsRowWasRead(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	gid := r.consentMany(ws, 1)[0]
	ctx := context.Background()
	m := r.maintenance(rotated(t), racing{MaintenanceStore: r.store, beforeReplace: func() {
		// A refresh happens now: EVE rotates the token and the service stores the new one. The
		// generation does not change, so only the ciphertext comparison can catch it.
		expire(r)
		if _, _, err := r.svc.AccessToken(ctx, as(ws), char(100)); err != nil {
			t.Errorf("refresh: %v", err)
		}
	}}, 0)

	rep, err := m.RotateKeys(ctx)
	if err != nil || rep != (application.RotationReport{Skipped: 1}) {
		t.Fatalf("%+v %v", rep, err)
	}
	if got, want := r.refreshToken(r.vault, gid), r.srv.CurrentRefresh(100); got != want {
		t.Fatalf("the newer refresh token was overwritten by the older one")
	}
}

func TestRotationNeitherRestoresARemovedGrantNorTouchesAReplacement(t *testing.T) {
	ctx := context.Background()
	t.Run("disconnected meanwhile", func(t *testing.T) {
		r := newRig(t)
		ws := newWorkspace(t)
		r.consentMany(ws, 1)
		m := r.maintenance(rotated(t), racing{MaintenanceStore: r.store, beforeReplace: func() {
			if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
				t.Errorf("disconnect: %v", err)
			}
		}}, 0)
		rep, err := m.RotateKeys(ctx)
		if err != nil || rep != (application.RotationReport{Skipped: 1}) || r.count("grants_grants") != 0 {
			t.Fatalf("%+v %v, %d rows", rep, err, r.count("grants_grants"))
		}
	})
	t.Run("reconnected meanwhile", func(t *testing.T) {
		r := newRig(t)
		ws := newWorkspace(t)
		old := r.consentMany(ws, 1)[0]
		ring := rotated(t)
		var fresh id.Grant
		var once sync.Once
		m := r.maintenance(ring, racing{MaintenanceStore: r.store, beforeReplace: func() {
			once.Do(func() {
				if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
					t.Errorf("reconnect: %v", err)
				}
				gs, _ := r.svc.List(ctx, as(ws))
				fresh = gs[0].ID
			})
		}}, 0)
		rep, err := m.RotateKeys(ctx)
		// The old grant's rewrite is refused. The new grant was written with the old key too, so the
		// same run seals it afresh from what is stored now, never from what the old row held.
		if err != nil || rep != (application.RotationReport{Rewritten: 1, Skipped: 1}) {
			t.Fatalf("%+v %v", rep, err)
		}
		if fresh == old {
			t.Fatal("the grant was not replaced")
		}
		kid, _, gen := r.stored(fresh)
		if gen != 2 || kid != ring.CurrentKeyID() {
			t.Fatalf("generation %d, key %s", gen, kid)
		}
		if got, want := r.refreshToken(ring, fresh), r.srv.CurrentRefresh(100); got != want {
			t.Fatal("the new credential is not the one EVE issued")
		}
		if r.count("grants_grants") != 1 {
			t.Fatal("the replaced grant came back")
		}
	})
}

func TestRotationLogsAndErrorsCarryNoKeyCredentialOrKeyId(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	gids := r.consentMany(ws, 2)
	if _, err := r.raw.Exec(context.Background(), `UPDATE grants_grants SET refresh_ciphertext = '\x0102' WHERE grant_id = $1`, gids[0].String()); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	ring := rotated(t)
	if _, err := r.maintenance(ring, nil, 0).RotateKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if out == "" {
		t.Fatal("a run that found an unreadable row says nothing")
	}
	for _, secret := range []string{r.srv.CurrentRefresh(100), r.srv.CurrentRefresh(101), ring.CurrentKeyID(), r.vault.CurrentKeyID(), gids[0].String(), gids[1].String(), "owner"} {
		if secret != "" && strings.Contains(out, secret) {
			t.Fatalf("the log contains %q:\n%s", secret, out)
		}
	}
	if strings.Contains(ring.String(), "key") && strings.Contains(ring.String(), string(key(2))) {
		t.Fatal("the ring prints key material")
	}
}

func TestTheSweepRetriesAFailedPurgeWithoutAGrantsService(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.consentMany(ws, 1)
	ctx := context.Background()
	r.purger.fail = true
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatal(err)
	}
	m := r.maintenance(r.vault, nil, 0)
	if err := m.SweepPurges(ctx); !errors.Is(err, domain.ErrUnavailable) || r.count("grants_pending_purges") != 1 {
		t.Fatalf("a failed purge must stay owed and be reported: %v", err)
	}
	r.purger.fail = false
	if err := m.SweepPurges(ctx); err != nil || r.count("grants_pending_purges") != 0 {
		t.Fatalf("%v, %d owed", err, r.count("grants_pending_purges"))
	}
	if len(r.purger.calls) != 1 || !strings.HasSuffix(r.purger.calls[0], "/inventory") {
		t.Fatalf("%v", r.purger.calls)
	}
	// Nothing owed: the sweep does nothing and the run reports no failure.
	if err := m.SweepPurges(ctx); err != nil || len(r.purger.calls) != 1 {
		t.Fatalf("%v %v", err, r.purger.calls)
	}
}

func TestARunDoesBothAndOneFailureDoesNotSkipTheOther(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	gid := r.consentMany(ws, 1)[0]
	r.link(ws, 200, "owner")
	if err := r.consent(ws, 200, "owner", "inventory"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r.purger.fail = true
	if err := r.svc.Disconnect(ctx, as(ws), char(200)); err != nil {
		t.Fatal(err)
	}
	ring := rotated(t)
	_, err := r.maintenance(ring, nil, 0).Run(ctx)
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("the failed sweep is the run's error: %v", err)
	}
	if kid, _, _ := r.stored(gid); kid != ring.CurrentKeyID() {
		t.Fatal("a failing sweep stopped the rotation")
	}
}

func TestAReconnectAfterAFailedPurgeKeepsItsDataAndOnlyWhatIsNotLiveIsPurged(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		reconnect []string
		purged    string // the features the sweep purges; empty: none
	}{
		"same features":   {[]string{"inventory", "wallet"}, ""},
		"fewer features":  {[]string{"inventory"}, "wallet"},
		"another feature": {[]string{"wallet"}, "inventory"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			ws := newWorkspace(t)
			r.link(ws, 100, "owner")
			if err := r.consent(ws, 100, "owner", "inventory", "wallet"); err != nil {
				t.Fatal(err)
			}
			r.purger.fail = true
			if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
				t.Fatal(err)
			}
			r.purger.fail = false
			if err := r.consent(ws, 100, "owner", tc.reconnect...); err != nil {
				t.Fatal(err)
			}
			if err := r.maintenance(r.vault, nil, 0).SweepPurges(ctx); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range r.purger.calls {
				got = append(got, c[strings.LastIndex(c, "/")+1:])
			}
			switch {
			case tc.purged == "" && len(got) != 0, tc.purged != "" && (len(got) != 1 || got[0] != tc.purged):
				t.Fatalf("purged %v, want %q", got, tc.purged)
			}
			if r.count("grants_pending_purges") != 0 {
				t.Fatal("the owed purge was not settled")
			}
		})
	}
}

func TestAReconnectBetweenTheSweepReadingAndPurgingErasesNothing(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = true
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = false
	m := r.maintenance(r.vault, racing{MaintenanceStore: r.store, afterPending: func() {
		if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
			t.Errorf("reconnect: %v", err)
		}
	}}, 0)
	if err := m.SweepPurges(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.purger.calls) != 0 {
		t.Fatalf("the sweep purged what the reconnect owns: %v", r.purger.calls)
	}
	if r.count("grants_grants") != 1 || r.count("grants_pending_purges") != 0 {
		t.Fatal("state after the race")
	}
}

func TestAPurgeHoldsAReconnectBackUntilItHasFinished(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = true
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = false

	var (
		done      = make(chan error, 1)
		finished  = make(chan struct{})
		reconnect sync.Once
		early     bool
	)
	r.purger.onPurge = func() {
		reconnect.Do(func() {
			go func() {
				// The new consent for the same character arrives while the purge runs.
				done <- r.consent(ws, 100, "owner", "inventory")
			}()
			select {
			case <-done:
				early = true
			case <-time.After(300 * time.Millisecond):
			}
			close(finished)
		})
	}
	// The grant is already gone, so what the sweep purges is owed and no reconnect has happened yet.
	if err := r.maintenance(r.vault, nil, 0).SweepPurges(ctx); err != nil {
		t.Fatal(err)
	}
	<-finished
	if early {
		t.Fatal("a reconnect committed while the purge was still running")
	}
	if err := <-done; err != nil {
		t.Fatalf("the reconnect after the purge: %v", err)
	}
	if len(r.purger.calls) != 1 || r.count("grants_grants") != 1 || r.count("grants_pending_purges") != 0 {
		t.Fatalf("%v, %d grants, %d owed", r.purger.calls, r.count("grants_grants"), r.count("grants_pending_purges"))
	}
}

func TestAPurgeThatKeepsFailingNeverClearsTheOwedRowOrErasesAReconnect(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner", "inventory", "wallet"); err != nil {
		t.Fatal(err)
	}
	r.purger.fail = true
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatal(err)
	}
	m := r.maintenance(r.vault, nil, 0)
	for i := 0; i < 3; i++ {
		if err := m.SweepPurges(ctx); !errors.Is(err, domain.ErrUnavailable) {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if r.count("grants_pending_purges") != 1 {
		t.Fatal("a failing purge was forgotten")
	}
	// A narrower reconnect: the wallet is still owed, the inventory is the new grant's.
	if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
		t.Fatal(err)
	}
	var feats string
	if err := r.raw.QueryRow(ctx, `SELECT features FROM grants_pending_purges`).Scan(&feats); err != nil || feats != "wallet" {
		t.Fatalf("owed %q %v", feats, err)
	}
	r.purger.fail = false
	if err := m.SweepPurges(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.purger.calls) != 1 || !strings.HasSuffix(r.purger.calls[0], "/wallet") {
		t.Fatalf("%v", r.purger.calls)
	}
}

func TestALateSyncWriteAfterADisconnectIsPurgedAgainAndOwedWhenThatFails(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	gid := gs[0].ID
	r.src.onSync = func() {
		// The player disconnects while the source is fetching: the disconnect purges before the
		// source commits, then the source commits what it fetched.
		if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
			t.Errorf("disconnect: %v", err)
		}
		r.purger.fail = true // the purge that follows the late commit fails
	}
	if err := r.svc.SyncGrant(ctx, as(ws), gid, "inventory-sync", 1); err == nil {
		t.Fatal("the failed purge after the sync is not reported")
	}
	if r.count("grants_pending_purges") != 1 {
		t.Fatal("the data a late sync wrote is not owed to a purge")
	}
	r.src.onSync = nil
	r.purger.fail = false
	if err := r.maintenance(r.vault, nil, 0).SweepPurges(ctx); err != nil || r.count("grants_pending_purges") != 0 {
		t.Fatalf("%v", err)
	}
	if n := len(r.purger.calls); n != 2 || !strings.HasSuffix(r.purger.calls[n-1], "/inventory") {
		t.Fatalf("%v", r.purger.calls)
	}
}

func TestALateSyncOfAReplacedGrantNeverPurgesTheNewGrantsData(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	r.src.onSync = func() {
		if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
			t.Errorf("reconnect: %v", err)
		}
	}
	if err := r.svc.SyncGrant(ctx, as(ws), gs[0].ID, "inventory-sync", 1); !errors.Is(err, domain.ErrStale) {
		t.Fatalf("%v", err)
	}
	if len(r.purger.calls) != 0 || r.count("grants_pending_purges") != 0 {
		t.Fatalf("the old generation's late write was purged although a grant covers the feature: %v", r.purger.calls)
	}
}

func TestANarrowerReconnectPurgesTheFeaturesItDroppedAndKeepsTheOnesItHas(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner", "inventory", "wallet"); err != nil {
		t.Fatal(err)
	}
	// The grants service settles what the replaced grant leaves behind right away; a purger that is
	// down leaves it owed, and only the dropped feature is owed.
	r.purger.fail = true
	if err := r.consent(ws, 100, "owner", "inventory"); err != nil {
		t.Fatal(err)
	}
	var feats string
	if err := r.raw.QueryRow(ctx, `SELECT features FROM grants_pending_purges`).Scan(&feats); err != nil || feats != "wallet" {
		t.Fatalf("owed %q %v", feats, err)
	}
	r.purger.fail = false
	if err := r.maintenance(r.vault, nil, 0).SweepPurges(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.purger.calls) != 1 || !strings.HasSuffix(r.purger.calls[0], "/wallet") || r.count("grants_pending_purges") != 0 {
		t.Fatalf("%v", r.purger.calls)
	}
	// A reconnect with the same features owes nothing.
	if err := r.consent(ws, 100, "owner", "inventory"); err != nil || r.count("grants_pending_purges") != 0 || len(r.purger.calls) != 1 {
		t.Fatalf("%v %v", err, r.purger.calls)
	}
}

func TestAnOwedPurgeForAFeatureAGrantNowCoversIsClearedWithoutRunning(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner")
	ctx := context.Background()
	if err := r.consent(ws, 100, "owner", "inventory", "wallet"); err != nil {
		t.Fatal(err)
	}
	// What a late sync of an older grant records after the player has already connected again.
	if err := r.store.OwePurge(ctx, ws, char(100), []string{"inventory", "other"}); err != nil {
		t.Fatal(err)
	}
	if err := r.maintenance(r.vault, nil, 0).SweepPurges(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.purger.calls) != 1 || !strings.HasSuffix(r.purger.calls[0], "/other") || r.count("grants_pending_purges") != 0 {
		t.Fatalf("only the feature no grant covers is purged: %v", r.purger.calls)
	}
}

func TestTheMaintenanceScheduleIsNeededOnlyWhileAPurgeIsOwed(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	r.consentMany(ws, 1)
	ctx := context.Background()
	m := r.maintenance(r.vault, nil, 0)
	// A credential alone does not need the schedule: with grants off nothing writes one.
	if need, err := m.NeedsSchedule(ctx); err != nil || need {
		t.Fatalf("%v %v", need, err)
	}
	r.purger.fail = true
	if err := r.svc.Disconnect(ctx, as(ws), char(100)); err != nil {
		t.Fatal(err)
	}
	if need, err := m.NeedsSchedule(ctx); err != nil || !need {
		t.Fatalf("%v %v", need, err)
	}
}
