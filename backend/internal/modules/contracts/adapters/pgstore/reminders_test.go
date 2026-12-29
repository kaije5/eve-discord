package pgstore_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
)

const hour = int64(3_600_000)

type sentMessage struct {
	user id.DiscordUser
	msg  notify.DirectMessage
}

type fakeSink struct {
	mu   sync.Mutex
	sent []sentMessage
	fail error
}

func (s *fakeSink) SendDirect(_ context.Context, u id.DiscordUser, m notify.DirectMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.sent = append(s.sent, sentMessage{u, m})
	return nil
}

func (s *fakeSink) setFail(err error) { s.mu.Lock(); s.fail = err; s.mu.Unlock() }
func (s *fakeSink) count() int        { s.mu.Lock(); defer s.mu.Unlock(); return len(s.sent) }

type fakePolicy struct {
	mu         sync.Mutex
	permission application.Permission
	blocked    []application.BlockReason
}

func (p *fakePolicy) Permission(context.Context, id.DiscordUser) (application.Permission, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.permission, nil
}

func (p *fakePolicy) Block(_ context.Context, _ id.DiscordUser, r application.BlockReason, _ clock.Millis) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = append(p.blocked, r)
	return nil
}

type fakeDirectory struct {
	mu   sync.Mutex
	user *id.DiscordUser
	down bool
}

func (d *fakeDirectory) DiscordUser(context.Context, id.Workspace) (*id.DiscordUser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.down {
		return nil, errors.New("directory down")
	}
	return d.user, nil
}

type reminderRig struct {
	*rig
	clk    *clock.Manual
	sink   *fakeSink
	policy *fakePolicy
	dir    *fakeDirectory
	runner *application.ReminderRunner
}

func newReminderRig(t *testing.T, enabled bool) *reminderRig {
	r := setup(t)
	u := id.NewDiscordUser(42)
	rr := &reminderRig{rig: r, clk: clock.NewManual(now), sink: &fakeSink{}, policy: &fakePolicy{permission: application.Allowed},
		dir: &fakeDirectory{user: &u}}
	rr.runner = application.NewReminderRunner(r.store, rr.clk, rr.sink, rr.policy, rr.dir, enabled)
	return rr
}

func (r *reminderRig) manualDueIn(offset int64) string {
	r.t.Helper()
	m := manualCourier()
	m.ExpiresAt = ptr(at(offset))
	oid, err := r.store.InsertManual(context.Background(), workspace(wsA), m, "t", now)
	if err != nil {
		r.t.Fatal(err)
	}
	return oid
}

func (r *reminderRig) run() application.ReminderReport {
	r.t.Helper()
	rep, err := r.runner.RunOnce(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func TestNothingIsSentWhileTheDeadlineIsFarAway(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(3 * 24 * hour)
	if rep := r.run(); rep != (application.ReminderReport{}) || r.sink.count() != 0 {
		t.Fatalf("%+v", rep)
	}
}

func TestOneReminderPerThresholdHoweverOftenItRuns(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	if rep := r.run(); rep.Sent != 1 || rep.Skipped != 0 {
		t.Fatalf("%+v", rep)
	}
	for i := 0; i < 3; i++ {
		if rep := r.run(); rep != (application.ReminderReport{}) {
			t.Fatalf("%+v", rep)
		}
	}
	if r.sink.count() != 1 {
		t.Fatalf("%d sent", r.sink.count())
	}
	first := r.sink.sent[0]
	if first.user != id.NewDiscordUser(42) || first.msg.Title != "Contract deadline" {
		t.Fatalf("%+v", first)
	}
	if len(first.msg.Nonce) > 25 || first.msg.Nonce == "" {
		t.Fatalf("Discord rejects nonces above 25 characters: %q", first.msg.Nonce)
	}
	// The tighter threshold gives one more, once.
	r.clk.Set(at(19 * hour))
	if rep := r.run(); rep.Sent != 1 {
		t.Fatalf("%+v", rep)
	}
	if rep := r.run(); rep.Sent != 0 {
		t.Fatalf("%+v", rep)
	}
	if r.sink.count() != 2 || r.sink.sent[1].msg.Nonce == first.msg.Nonce {
		t.Fatalf("%d sent, nonces %q %q", r.sink.count(), first.msg.Nonce, r.sink.sent[1].msg.Nonce)
	}
}

func TestAnObligationInsideBothWindowsGetsOnlyTheTightestReminder(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(hour)
	if rep := r.run(); rep.Sent != 1 || r.sink.count() != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestANewDeadlineIsANewReminder(t *testing.T) {
	r := newReminderRig(t, true)
	e := exchange(5)
	e.ExpiresAt = at(20 * hour)
	r.commit(commitOf(now, e))
	if rep := r.run(); rep.Sent != 1 {
		t.Fatalf("%+v", rep)
	}
	r.commit(commitOf(at(1), e))
	if rep := r.run(); rep.Sent != 0 {
		t.Fatalf("the same list again: %+v", rep)
	}
	e.ExpiresAt = at(22 * hour)
	r.commit(commitOf(at(2), e))
	if rep := r.run(); rep.Sent != 1 || r.sink.count() != 2 {
		t.Fatalf("%+v", rep)
	}
}

func TestSettledClosedAndExpiredObligationsAreNotReminded(t *testing.T) {
	r := newReminderRig(t, true)
	done, closed, past := exchange(1), exchange(2), exchange(3)
	done.Status, done.ExpiresAt = domain.Finished, at(20*hour)
	closed.Status, closed.ExpiresAt = domain.Closed, at(20*hour)
	past.ExpiresAt = at(-hour)
	r.commit(commitOf(now, done, closed, past))
	oid := r.manualDueIn(20 * hour)
	if err := r.store.SetManualStatus(context.Background(), workspace(wsA), oid, domain.Closed, 1, now); err != nil {
		t.Fatal(err)
	}
	if rep := r.run(); rep != (application.ReminderReport{}) || r.sink.count() != 0 {
		t.Fatalf("%+v", rep)
	}
}

func TestAnOfferNotYetAcceptedIsNotReminded(t *testing.T) {
	r := newReminderRig(t, true)
	offer := courier(9)
	offer.ExpiresAt = at(20 * hour)
	r.commit(commitOf(now, offer))
	if rep := r.run(); rep != (application.ReminderReport{}) {
		t.Fatalf("%+v", rep)
	}
}

func TestNoDiscordUserOrNoConsentSkipsTheReminderForGood(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.dir.user = nil
	if rep := r.run(); rep.Sent != 0 || rep.Skipped != 1 {
		t.Fatalf("%+v", rep)
	}
	// Linking Discord later does not replay the old reminder.
	u := id.NewDiscordUser(42)
	r.dir.user = &u
	if rep := r.run(); rep != (application.ReminderReport{}) {
		t.Fatalf("%+v", rep)
	}

	r = newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.policy.permission = application.NoConsent
	if rep := r.run(); rep.Skipped != 1 || r.sink.count() != 0 {
		t.Fatalf("%+v", rep)
	}
}

func TestAPermanentDiscordFailureBlocksTheUserAndIsNotRetried(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.sink.setFail(&notify.Failure{Kind: notify.KindBlocked})
	if rep := r.run(); rep.Sent != 0 || rep.Skipped != 1 {
		t.Fatalf("%+v", rep)
	}
	if len(r.policy.blocked) != 1 || r.policy.blocked[0] != application.BlockedByUser {
		t.Fatalf("%v", r.policy.blocked)
	}
	r.sink.setFail(nil)
	if rep := r.run(); rep != (application.ReminderReport{}) || r.sink.count() != 0 {
		t.Fatalf("%+v", rep)
	}
}

func TestAnUninstalledAppIsRecordedAndNotRetried(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.sink.setFail(&notify.Failure{Kind: notify.KindAppUninstalled})
	if rep := r.run(); rep.Skipped != 1 {
		t.Fatalf("%+v", rep)
	}
	if len(r.policy.blocked) != 1 || r.policy.blocked[0] != application.AppUninstalled {
		t.Fatalf("%v", r.policy.blocked)
	}
}

func TestATransientFailureIsRetriedByALaterRun(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.sink.setFail(&notify.Failure{Kind: notify.KindTransient})
	if rep := r.run(); rep.Sent != 0 || rep.Skipped != 0 || rep.Deferred != 1 {
		t.Fatalf("%+v", rep)
	}
	r.sink.setFail(nil)
	if rep := r.run(); rep.Sent != 1 {
		t.Fatalf("%+v", rep)
	}
	if rep := r.run(); rep != (application.ReminderReport{}) {
		t.Fatalf("%+v", rep)
	}
}

func TestARateLimitStopsTheRunAndKeepsEveryReminderPending(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.manualDueIn(21 * hour)
	r.sink.setFail(&notify.Failure{Kind: notify.KindRateLimited, RetryAfter: time.Minute})
	if rep := r.run(); rep.Deferred != 1 || rep.Sent != 0 {
		t.Fatalf("the run stops at the first limited send: %+v", rep)
	}
	r.sink.setFail(nil)
	if rep := r.run(); rep.Sent != 2 {
		t.Fatalf("%+v", rep)
	}
}

func TestAReminderThatBecameLateIsDroppedNotSent(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.sink.setFail(&notify.Failure{Kind: notify.KindTransient})
	r.run()
	r.sink.setFail(nil)
	r.clk.Set(at(21 * hour))
	if rep := r.run(); rep.Sent != 0 || rep.Skipped != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestAPendingReminderIsDroppedWhenTheContractVanishes(t *testing.T) {
	r := newReminderRig(t, true)
	e := exchange(5)
	e.ExpiresAt = at(20 * hour)
	r.commit(commitOf(now, e))
	r.sink.setFail(&notify.Failure{Kind: notify.KindTransient})
	if rep := r.run(); rep.Deferred != 1 {
		t.Fatalf("%+v", rep)
	}
	r.commit(commitOf(at(1)))
	r.sink.setFail(nil)
	if rep := r.run(); rep.Sent != 0 || rep.Skipped != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestWithRemindersSwitchedOffNothingIsCreatedOrSent(t *testing.T) {
	r := newReminderRig(t, false)
	r.manualDueIn(20 * hour)
	if rep := r.run(); rep != (application.ReminderReport{}) || r.sink.count() != 0 {
		t.Fatalf("%+v", rep)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_reminders`); n != 0 {
		t.Fatalf("%d reminders", n)
	}
}

func TestTheTighterWindowReplacesADeferredEarlyReminder(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	r.sink.setFail(&notify.Failure{Kind: notify.KindTransient})
	if rep := r.run(); rep.Deferred != 1 {
		t.Fatalf("%+v", rep)
	}
	r.clk.Set(at(19 * hour))
	r.sink.setFail(nil)
	if rep := r.run(); rep.Sent != 1 || rep.Skipped != 1 {
		t.Fatalf("%+v", rep)
	}
	got := r.sink.sent[0].msg.Body
	for _, want := range []string{"less than 2 hours", "hand-off", "<t:"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q lacks %q", got, want)
		}
	}
}

func TestRunnersThatClaimAtOnceNeverTakeTheSameReminder(t *testing.T) {
	r := newReminderRig(t, true)
	for i := 0; i < 12; i++ {
		m := manualCourier()
		m.Title = string(rune('a' + i))
		m.ExpiresAt = ptr(at(20 * hour))
		if _, err := r.store.InsertManual(context.Background(), workspace(wsA), m, "t", now); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := r.store.Enqueue(ctx, now); err != nil {
		t.Fatal(err)
	}
	other := r.another()
	var wg sync.WaitGroup
	var got [2][]application.PendingReminder
	var errs [2]error
	for i, s := range []*pgstore.Store{r.store, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = s.Claim(ctx, 12, now)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("%v %v", errs[0], errs[1])
	}
	var ids []string
	for _, g := range got {
		for _, p := range g {
			ids = append(ids, p.ID)
		}
	}
	if len(ids) != 12 {
		t.Fatalf("every reminder is claimed exactly once, got %d", len(ids))
	}
	sort.Strings(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			t.Fatal("a reminder was claimed twice")
		}
	}
}

func TestAClaimExpiresAndAReleaseGivesTheReminderBack(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	ctx := context.Background()
	if n, err := r.store.Enqueue(ctx, now); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if n, err := r.store.Enqueue(ctx, now); err != nil || n != 0 {
		t.Fatalf("repeating the call creates nothing new: %d %v", n, err)
	}
	claim := func(offset int64) []application.PendingReminder {
		got, err := r.store.Claim(ctx, 10, at(offset))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if first := claim(0); len(first) != 1 || first[0].Threshold != 86_400 || first[0].Title != "hand-off" ||
		first[0].CurrentDeadline == nil || *first[0].CurrentDeadline != first[0].Deadline {
		t.Fatalf("%+v", first)
	}
	if held := claim(60_000); len(held) != 0 {
		t.Fatalf("still leased a minute later: %+v", held)
	}
	later := claim(11 * 60_000)
	if len(later) != 1 {
		t.Fatalf("free again once the lease ran out: %+v", later)
	}
	if err := r.store.Release(ctx, later[0].ID); err != nil {
		t.Fatal(err)
	}
	again := claim(11 * 60_000)
	if len(again) != 1 {
		t.Fatalf("%+v", again)
	}
	// A closed reminder is never claimed again, and closing twice changes nothing.
	if err := r.store.Resolve(ctx, again[0].ID, true, now); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Resolve(ctx, again[0].ID, false, now); err != nil {
		t.Fatal(err)
	}
	if none := claim(99 * 60_000); len(none) != 0 {
		t.Fatalf("%+v", none)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_reminders WHERE state = 'sent'`); n != 1 {
		t.Fatalf("a closed reminder stays as it was: %d sent", n)
	}
}

func TestTwoRunnersSendOneMessagePerReminder(t *testing.T) {
	r := newReminderRig(t, true)
	r.manualDueIn(20 * hour)
	second := application.NewReminderRunner(r.another(), r.clk, r.sink, r.policy, r.dir, true)
	var wg sync.WaitGroup
	var reps [2]application.ReminderReport
	var errs [2]error
	for i, run := range []*application.ReminderRunner{r.runner, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reps[i], errs[i] = run.RunOnce(context.Background())
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("%v %v", errs[0], errs[1])
	}
	if reps[0].Sent+reps[1].Sent != 1 || r.sink.count() != 1 {
		t.Fatalf("%+v %+v, %d sent", reps[0], reps[1], r.sink.count())
	}
}

func TestAnErrorMidBatchReleasesEveryUnfinishedClaim(t *testing.T) {
	r := newReminderRig(t, true)
	for i := 0; i < 3; i++ {
		r.manualDueIn(20*hour + int64(i))
	}
	r.dir.down = true
	if _, err := r.runner.RunOnce(context.Background()); err == nil {
		t.Fatal("the directory failure must fail the run")
	}
	// The next run does not wait for the lease to end.
	r.dir.down = false
	if rep := r.run(); rep.Sent != 3 {
		t.Fatalf("%+v", rep)
	}
}

func TestAcknowledgingASettledContractRecordsTheVersionSeen(t *testing.T) {
	r := setup(t)
	done := exchange(7)
	done.Status = domain.Finished
	r.commit(commitOf(now, done))
	o := r.list()[0]
	if o.AcknowledgedVersion != nil {
		t.Fatalf("%v", o.AcknowledgedVersion)
	}
	if err := r.store.Acknowledge(context.Background(), workspace(wsA), o.ID, 1, "web", now); err != nil {
		t.Fatal(err)
	}
	if got := r.list()[0].AcknowledgedVersion; got == nil || *got != 1 {
		t.Fatalf("%v", got)
	}
	if err := r.store.Acknowledge(context.Background(), workspace(wsA), "ffffffffffffffffffffffffffffffff", 1, "web", now); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}
