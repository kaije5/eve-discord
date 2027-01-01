package application_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
)

// flakyFinish fails its first failures saves of a result, then behaves like the wrapped store.
type flakyFinish struct {
	*memNotifs
	failures int
	calls    int
}

func (f *flakyFinish) Finish(ctx context.Context, fin application.Finish) (string, bool, error) {
	f.calls++
	if f.calls <= f.failures {
		return "", true, errors.New("busy")
	}
	return f.memNotifs.Finish(ctx, fin)
}

func withFlakyFinish(t *testing.T, failures int) (*dr, *flakyFinish) {
	t.Helper()
	r := newDelivery(t)
	f := &flakyFinish{memNotifs: r.n, failures: failures}
	r.d = application.NewDelivery(application.DeliveryDeps{Store: f, Catalog: catalog{}, Policy: r.policy, Sink: r.sink, Clock: r.clk, SendTimeout: 20 * time.Second})
	return r, f
}

// The result of a send is saved again when the save fails, so one busy moment does not lose it.
func TestTheResultOfASendIsSavedAgainWhenTheSaveFails(t *testing.T) {
	r, f := withFlakyFinish(t, 2)
	if err := r.run(1); err != nil {
		t.Fatalf("run: %v", err)
	}
	if f.calls != 3 || r.row().state != "sent" || len(r.sink.sent) != 1 {
		t.Fatalf("saves %d state %q sends %d, want 3 saves, sent and one message", f.calls, r.row().state, len(r.sink.sent))
	}
}

// When the result cannot be saved at all, the job fails so it is reported, it gives up after three
// tries, and the message is never sent a second time: the row stays claimed until it is settled as
// unconfirmed.
func TestAResultThatCannotBeSavedIsAnErrorAndTheMessageIsNeverResent(t *testing.T) {
	r, f := withFlakyFinish(t, 100)
	if err := r.run(1); err == nil {
		t.Fatal("an unsaved result must fail the job")
	}
	if f.calls != 3 {
		t.Fatalf("save tries = %d, want 3", f.calls)
	}
	if err := r.run(1); err != nil || len(r.sink.sent) != 1 {
		t.Fatalf("replay: %v sends %d, want the one original send", err, len(r.sink.sent))
	}
	r.clk.Advance(2 * time.Minute)
	if err := r.run(1); err != nil || len(r.sink.sent) != 1 || r.row().state != "failed" || r.row().lastErr != "unconfirmed" {
		t.Fatalf("after the timeout: %v sends %d row %+v", err, len(r.sink.sent), r.row())
	}
}

// A permanent refusal is recorded with the time the request started, not the time the answer came
// back: an older stored block is never replaced by a slow answer, and a newer one is not overwritten.
func TestABlockIsStampedWithTheStartOfTheRequestNotItsCompletion(t *testing.T) {
	r := newDelivery(t)
	r.sink.results = []error{notify.Blocked()}
	r.sink.before = func() { r.clk.Advance(45 * time.Second) }
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if len(r.policy.at) != 1 || r.policy.at[0] != t0 {
		t.Fatalf("block stamped %v, want the request start %v", r.policy.at, t0)
	}
}
