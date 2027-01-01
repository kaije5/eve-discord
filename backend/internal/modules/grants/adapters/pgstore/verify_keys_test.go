package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
)

// A process that has lost the key a stored credential was sealed with must say so at start, by
// the key's id and never by anything secret, instead of failing closed one request at a time.
func TestStartupFailsWhenAStoredCredentialWasSealedWithAKeyThisProcessLacks(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	gids := r.consentMany(ws, 2)
	ctx := context.Background()
	m := r.maintenance(r.vault, nil, 0)
	if err := m.VerifyKeys(ctx); err != nil {
		t.Fatalf("all rows sealed with the current key: %v", err)
	}
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET key_id = 'g1-0badc0de' WHERE grant_id = $1`, gids[1].String()); err != nil {
		t.Fatal(err)
	}
	err := m.VerifyKeys(ctx)
	var unknown *application.UnknownKeyError
	if !errors.As(err, &unknown) || unknown.KeyID != "g1-0badc0de" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "refresh") || strings.Contains(err.Error(), gids[1].String()) {
		t.Fatalf("the message names more than the key id: %v", err)
	}
}

func TestStartupPassesWithNoGrantsWithThePreviousKeyAndWithCredentialsTheRustBackendSealed(t *testing.T) {
	r := newRig(t)
	ws := newWorkspace(t)
	ctx := context.Background()
	if err := r.maintenance(r.vault, nil, 0).VerifyKeys(ctx); err != nil {
		t.Fatalf("no grants: %v", err)
	}
	gids := r.consentMany(ws, 2)
	// After a key change the old key is still held, so its rows open.
	if err := r.maintenance(rotated(t), nil, 0).VerifyKeys(ctx); err != nil {
		t.Fatalf("previous key: %v", err)
	}
	// A row the Rust backend sealed is not this process's to open; the player connects again.
	if _, err := r.raw.Exec(ctx, `UPDATE grants_grants SET key_id = 'deadbeef' WHERE grant_id = $1`, gids[0].String()); err != nil {
		t.Fatal(err)
	}
	if err := r.maintenance(r.vault, nil, 0).VerifyKeys(ctx); err != nil {
		t.Fatalf("a Rust-sealed row must not stop startup: %v", err)
	}
}
