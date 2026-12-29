package application_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
)

// ---- in-memory notification store with the rules of the PostgreSQL one

type nrow struct {
	crossing application.Crossing
	alert    application.Alert
	state    string
	attempts uint32
	lastErr  string
	updated  clock.Millis
	due      *clock.Millis
	pause    bool
	erased   bool
}

type queued struct {
	event   int64
	attempt uint32
	due     clock.Millis
}

type memNotifs struct {
	mu     sync.Mutex
	rows   map[int64]*nrow
	queued []queued
}

func (m *memNotifs) Load(_ context.Context, eventID int64, attempt uint32, now, staleBefore clock.Millis) (*application.PendingNotification, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rows[eventID]
	if r == nil {
		return nil, nil
	}
	due := r.due == nil || *r.due <= now
	if r.state == "blocking" || (r.state == "pending" && r.attempts+1 == attempt && due) {
		return &application.PendingNotification{Crossing: r.crossing, Alert: r.alert, State: r.state, LastError: r.lastErr, UpdatedAt: r.updated}, nil
	}
	if r.state == "sending" && r.updated <= staleBefore {
		r.state, r.lastErr = "failed", "unconfirmed"
	}
	return nil, nil
}

func (m *memNotifs) Claim(_ context.Context, eventID int64, attempt uint32, now clock.Millis, state string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rows[eventID]
	if r == nil || r.state != "pending" || r.attempts+1 != attempt {
		return false, nil
	}
	r.state, r.updated, r.due = state, now, nil
	if state == "sending" {
		r.attempts++
	}
	return true, nil
}

func (m *memNotifs) Finish(_ context.Context, f application.Finish) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rows[f.EventID]
	if r == nil || r.erased {
		return "", false, nil
	}
	if r.state != "sending" || r.attempts != f.Attempt {
		return "", true, errors.New("notification result not saved")
	}
	state := f.State
	if state == "pending" && !r.pause {
		state = "cancelled"
	}
	r.state, r.lastErr, r.updated, r.due = state, f.Code, f.StartedAt, f.Due
	if state == "pending" && f.Due != nil {
		m.queued = append(m.queued, queued{f.EventID, f.Attempt + 1, *f.Due})
	}
	return state, true, nil
}

func (m *memNotifs) FinishBlock(_ context.Context, eventID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.rows[eventID]; r != nil && r.state == "blocking" {
		r.state = "failed"
	}
	return nil
}

type sink struct {
	mu      sync.Mutex
	results []error
	sent    []notify.DirectMessage
	before  func()
}

func (s *sink) SendDirect(ctx context.Context, _ id.DiscordUser, msg notify.DirectMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, msg)
	if s.before != nil {
		s.before()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(s.results) == 0 {
		return nil
	}
	err := s.results[0]
	s.results = s.results[1:]
	return err
}

type dr struct {
	n      *memNotifs
	sink   *sink
	policy *policy
	clk    *clock.Manual
	d      *application.Delivery
}

func newDelivery(t *testing.T) *dr {
	t.Helper()
	spec := spec(1000, true)
	a := application.Alert{ID: 42, Owner: alice, Spec: spec, Status: application.Active}
	c := application.Crossing{Alert: 42, Owner: alice, Triggered: true, Price: price(150_000_000), ObservedAt: t0 - 5000, Delivery: application.DeliveryPending, CreatedAt: t0}
	r := &dr{n: &memNotifs{rows: map[int64]*nrow{7: {crossing: c, alert: a, state: "pending", pause: true}}}, sink: &sink{},
		policy: &policy{perms: map[id.DiscordUser]application.Permission{}}, clk: clock.NewManual(t0)}
	r.d = application.NewDelivery(application.DeliveryDeps{Store: r.n, Catalog: catalog{}, Policy: r.policy, Sink: r.sink, Clock: r.clk, SendTimeout: 20 * time.Second})
	return r
}

func (r *dr) run(attempt uint32) error {
	return r.d.Run(context.Background(), "corr", application.SendJob{EventID: 7, Attempt: attempt})
}

func (r *dr) row() *nrow { return r.n.rows[7] }

func TestASuccessfulSendRendersTheOriginalCrossingWithAStableNonce(t *testing.T) {
	r := newDelivery(t)
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if r.row().state != "sent" || r.row().attempts != 1 || len(r.sink.sent) != 1 {
		t.Fatalf("row %+v sends %d", r.row(), len(r.sink.sent))
	}
	m := r.sink.sent[0]
	if m.Nonce != "eve:7" || m.Title != "Market alert — Tritanium" ||
		!strings.Contains(m.Body, "Alert #42 · all orders in The Forge") || !strings.Contains(m.Body, "Observed sell price: **1,500,000.00 ISK**") ||
		!strings.Contains(m.Body, "sell price at or above 10.00 ISK") {
		t.Fatalf("message = %+v", m)
	}
	// The buttons carry the event, never the owner.
	if len(m.Actions) < 2 || m.Actions[len(m.Actions)-1].ID != "market:info:7" || m.Actions[len(m.Actions)-2].ID != "market:manage:7" {
		t.Fatalf("actions = %+v", m.Actions)
	}
}

func TestADuplicateJobSendsNothingTheSecondTime(t *testing.T) {
	r := newDelivery(t)
	for i := 0; i < 3; i++ {
		if err := r.run(1); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.sink.sent) != 1 {
		t.Fatalf("sends = %d, want 1", len(r.sink.sent))
	}
}

func TestWithoutConsentOrWhileBlockedNothingIsSentAndTheRowSaysWhy(t *testing.T) {
	for perm, want := range map[application.Permission]string{application.NoConsent: "suppressed_no_consent", application.Blocked: "suppressed_blocked"} {
		r := newDelivery(t)
		r.policy.perms[alice] = perm
		if err := r.run(1); err != nil || r.row().state != want || len(r.sink.sent) != 0 || r.row().attempts != 0 {
			t.Fatalf("%v: err %v row %+v sends %d", perm, err, r.row(), len(r.sink.sent))
		}
	}
}

func TestPermanentRefusalsBlockTheRecipientAndAreNeverRetried(t *testing.T) {
	for name, tc := range map[string]struct {
		failure *notify.Failure
		reason  application.BlockReason
		code    string
	}{
		"50007": {notify.Blocked(), application.BlockedByUser, "50007"},
		"50278": {notify.AppUninstalled(), application.AppUninstalled, "50278"},
	} {
		r := newDelivery(t)
		r.sink.results = []error{tc.failure}
		if err := r.run(1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.row().state != "failed" || r.row().lastErr != tc.code || len(r.n.queued) != 0 || len(r.sink.sent) != 1 {
			t.Fatalf("%s: row %+v queued %v sends %d", name, r.row(), r.n.queued, len(r.sink.sent))
		}
		if len(r.policy.blocks) != 1 || r.policy.blocks[0] != tc.reason || r.policy.at[0] != t0 {
			t.Fatalf("%s: blocks %v at %v", name, r.policy.blocks, r.policy.at)
		}
		if err := r.run(2); err != nil || len(r.sink.sent) != 1 {
			t.Fatalf("%s: a later attempt sent again: %v", name, err)
		}
	}
}

func TestAReplayAfterTheRefusalWasSavedOnlyRepairsTheAccountState(t *testing.T) {
	r := newDelivery(t)
	r.row().state, r.row().lastErr, r.row().attempts, r.row().updated = "blocking", "50007", 1, t0-1000
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if len(r.sink.sent) != 0 || r.row().state != "failed" || len(r.policy.blocks) != 1 || r.policy.at[0] != t0-1000 {
		t.Fatalf("row %+v sends %d blocks %v at %v", r.row(), len(r.sink.sent), r.policy.blocks, r.policy.at)
	}
}

func TestATransientFailureQueuesTheNextAttemptWithAtLeastTheBackoff(t *testing.T) {
	r := newDelivery(t)
	r.sink.results = []error{notify.Transient("connection reset")}
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if r.row().state != "pending" || r.row().lastErr != "temporary" || len(r.n.queued) != 1 {
		t.Fatalf("row %+v queued %v", r.row(), r.n.queued)
	}
	if q := r.n.queued[0]; q.attempt != 2 || q.due != t0+2000 {
		t.Fatalf("queued = %+v, want attempt 2 in 2 s", q)
	}
	// Not due yet: the replayed job does nothing.
	if err := r.run(2); err != nil || len(r.sink.sent) != 1 {
		t.Fatalf("early replay: %v sends %d", err, len(r.sink.sent))
	}
	r.clk.Advance(2 * time.Second)
	if err := r.run(2); err != nil || r.row().state != "sent" || len(r.sink.sent) != 2 || r.sink.sent[1].Nonce != "eve:7" {
		t.Fatalf("retry: %v row %+v", err, r.row())
	}
}

func TestARateLimitWaitsAtLeastAsLongAsDiscordAsked(t *testing.T) {
	r := newDelivery(t)
	r.sink.results = []error{notify.RateLimited(30 * time.Second)}
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if q := r.n.queued[0]; q.due != t0+30_000 || r.row().lastErr != "rate_limited" {
		t.Fatalf("queued %+v row %+v", q, r.row())
	}
}

func TestTheLastAttemptFailsForGoodInsteadOfRetrying(t *testing.T) {
	r := newDelivery(t)
	r.row().attempts = 3
	r.sink.results = []error{notify.Transient("again")}
	if err := r.run(4); err != nil {
		t.Fatal(err)
	}
	if r.row().state != "failed" || len(r.n.queued) != 0 {
		t.Fatalf("row %+v queued %v", r.row(), r.n.queued)
	}
}

func TestAnAnswerThatWasLostIsRetriedWithTheSameNonceNeverAsANewMessage(t *testing.T) {
	r := newDelivery(t)
	r.sink.results = []error{notify.Unconfirmed("timeout reading the response")}
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if r.row().state != "pending" || len(r.n.queued) != 1 {
		t.Fatalf("row %+v queued %v", r.row(), r.n.queued)
	}
	r.clk.Advance(5 * time.Second)
	if err := r.run(2); err != nil {
		t.Fatal(err)
	}
	if len(r.sink.sent) != 2 || r.sink.sent[0].Nonce != r.sink.sent[1].Nonce {
		t.Fatalf("sent %+v", r.sink.sent)
	}
}

func TestACrashAfterTheClaimIsNeverResentAndIsSettledAsUnconfirmed(t *testing.T) {
	r := newDelivery(t)
	// The process died after it claimed the row and before it saved a result.
	r.row().state, r.row().attempts, r.row().updated = "sending", 1, t0
	if err := r.run(1); err != nil || r.row().state != "sending" {
		t.Fatalf("a recent claim must be left alone: %v %+v", err, r.row())
	}
	r.clk.Advance(46 * time.Second)
	for _, attempt := range []uint32{1, 2} {
		if err := r.run(attempt); err != nil {
			t.Fatal(err)
		}
	}
	if r.row().state != "failed" || r.row().lastErr != "unconfirmed" || len(r.sink.sent) != 0 {
		t.Fatalf("row %+v sends %d", r.row(), len(r.sink.sent))
	}
}

func TestASlowSendTimesOutAndIsRetried(t *testing.T) {
	r := newDelivery(t)
	r.d = application.NewDelivery(application.DeliveryDeps{Store: r.n, Catalog: catalog{}, Policy: r.policy, Sink: r.sink, Clock: r.clk, SendTimeout: time.Nanosecond})
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if r.row().state != "pending" || r.row().lastErr != "timeout" || len(r.n.queued) != 1 {
		t.Fatalf("row %+v queued %v", r.row(), r.n.queued)
	}
}

func TestAnAlertPausedWhileTheMessageWasInFlightCancelsTheRetry(t *testing.T) {
	r := newDelivery(t)
	r.sink.results = []error{notify.Transient("x")}
	r.sink.before = func() { r.row().pause = false } // the owner paused the alert
	if err := r.run(1); err != nil {
		t.Fatal(err)
	}
	if r.row().state != "cancelled" || len(r.n.queued) != 0 {
		t.Fatalf("row %+v queued %v", r.row(), r.n.queued)
	}
}

func TestAnOwnerErasedWhileTheMessageWasInFlightIsNotAnError(t *testing.T) {
	r := newDelivery(t)
	r.sink.before = func() { r.row().erased = true }
	if err := r.run(1); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestAnInvalidJobIsRefusedBeforeAnythingIsRead(t *testing.T) {
	r := newDelivery(t)
	for _, j := range []application.SendJob{{EventID: 0, Attempt: 1}, {EventID: -4, Attempt: 1}, {EventID: 7, Attempt: 0}, {EventID: 7, Attempt: 5}} {
		if err := r.d.Run(context.Background(), "c", j); fault.CategoryOf(err) != fault.Validation {
			t.Fatalf("%+v: %v", j, err)
		}
	}
	if len(r.sink.sent) != 0 {
		t.Fatal("an invalid job sent a message")
	}
}

func TestAUserEraserRemovesTheRowsAndReleasesEveryHold(t *testing.T) {
	st := &eraseStore{keys: []string{"k1", "k2"}, removed: 9}
	d := newDemand()
	d.held["market-alerts:k1"], d.held["market-alerts:k2"], d.held["market-alerts:other"] = forge, forge, forge
	e := application.NewEraser(st, d, clock.NewManual(t0))
	n, err := e.EraseUser(context.Background(), alice)
	if err != nil || n != 9 || len(d.held) != 1 || e.Module() != "market-alerts" {
		t.Fatalf("n %d err %v held %v", n, err, d.held)
	}
	if st.order != "mark,delete" {
		t.Fatalf("order = %q: the rows must be marked before the holds go and deleted last", st.order)
	}
	// A failed release leaves the rows, so a retry finds the holders again.
	st2 := &eraseStore{keys: []string{"k1"}}
	d2 := newDemand()
	d2.releaseErr = fault.New(fault.TransientInfra, "down")
	if _, err := application.NewEraser(st2, d2, clock.NewManual(t0)).EraseUser(context.Background(), alice); err == nil || strings.Contains(st2.order, "delete") {
		t.Fatalf("err %v order %q", err, st2.order)
	}
}

type eraseStore struct {
	keys    []string
	removed uint64
	order   string
}

func (e *eraseStore) MarkOwnerDeleted(context.Context, id.DiscordUser, clock.Millis) ([]string, error) {
	e.order += "mark"
	return e.keys, nil
}
func (e *eraseStore) DeleteOwner(context.Context, id.DiscordUser) (uint64, error) {
	e.order += ",delete"
	return e.removed, nil
}
