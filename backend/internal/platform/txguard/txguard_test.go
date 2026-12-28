package txguard_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/txguard"
)

func TestAContextIsOutsideATransactionUntilMarked(t *testing.T) {
	ctx := context.Background()
	if txguard.In(ctx) {
		t.Fatal("a plain context is inside a transaction")
	}
	marked := txguard.Mark(ctx)
	if !txguard.In(marked) {
		t.Fatal("a marked context is not inside a transaction")
	}
	if txguard.In(ctx) {
		t.Fatal("marking changed the parent")
	}
}

func TestMarkSurvivesDerivedContexts(t *testing.T) {
	ctx, cancel := context.WithCancel(txguard.Mark(context.Background()))
	defer cancel()
	child := context.WithValue(ctx, struct{}{}, 1)
	if !txguard.In(child) {
		t.Fatal("a derived context lost the mark")
	}
}

func TestRefuseNamesTheOperationAndOnlyFailsInsideATransaction(t *testing.T) {
	if err := txguard.Refuse(context.Background(), "redis command"); err != nil {
		t.Fatalf("refused outside a transaction: %v", err)
	}
	err := txguard.Refuse(txguard.Mark(context.Background()), "redis command")
	if !errors.Is(err, txguard.ErrInTransaction) {
		t.Fatalf("err = %v", err)
	}
	if got := err.Error(); got == txguard.ErrInTransaction.Error() {
		t.Fatalf("the error does not name the operation: %q", got)
	}
}

// Work after the commit may call the network: Unmark gives a context that is outside again.
func TestUnmarkForgetsTheMarkForWorkAfterCommit(t *testing.T) {
	inside := txguard.Mark(context.Background())
	after := txguard.Unmark(inside)
	if txguard.In(after) {
		t.Fatal("still marked")
	}
	if !txguard.In(inside) {
		t.Fatal("unmarking changed the original")
	}
}
