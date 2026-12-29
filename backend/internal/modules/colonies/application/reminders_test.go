package application_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
)

const t0 = clock.Millis(1_800_000_000_000)

var (
	ws   = mustWS()
	user = id.NewDiscordUser(4242)
)

func mustWS() id.Workspace {
	w, err := id.ParseWorkspace(strings.Repeat("ab", 16))
	if err != nil {
		panic(err)
	}
	return w
}

// remStore is an in-memory reminder queue with the same claim semantics as the real one: a
// reminder is claimed until a time, closed once, released on request.
type remStore struct {
	rows    []*remRow
	current map[string]bool
	claims  int
}

type remRow struct {
	application.DueReminder
	state string // pending, sent, closed
	until clock.Millis
}

func (s *remStore) Claim(_ context.Context, now, until clock.Millis, limit int) ([]application.DueReminder, error) {
	var out []application.DueReminder
	for _, r := range s.rows {
		if r.state != "pending" || (r.until > now) || r.Expiry.Plus(-r.Lead) > now || len(out) >= limit {
			continue
		}
		r.until = until
		out = append(out, r.DueReminder)
		s.claims++
	}
	return out, nil
}

func (s *remStore) find(id string) *remRow {
	for _, r := range s.rows {
		if r.ID == id {
			return r
		}
	}
	return nil
}

func (s *remStore) StillCurrent(_ context.Context, id string) (bool, error) {
	r := s.find(id)
	return r != nil && r.state == "pending" && s.current[id], nil
}

func (s *remStore) Close(_ context.Context, id string, sent bool, _ clock.Millis) error {
	if r := s.find(id); r != nil && r.state == "pending" {
		r.state = "closed"
		if sent {
			r.state = "sent"
		}
		r.until = 0
	}
	return nil
}

func (s *remStore) Release(_ context.Context, id string) error {
	if r := s.find(id); r != nil && r.state == "pending" {
		r.until = 0
	}
	return nil
}

func (s *remStore) add(id string, expiry clock.Millis, lead time.Duration) {
	if s.current == nil {
		s.current = map[string]bool{}
	}
	s.current[id] = true
	s.rows = append(s.rows, &remRow{DueReminder: application.DueReminder{ID: id, Workspace: ws, Expiry: expiry, Lead: lead, PlanetType: "lava"}, state: "pending"})
}

type directory struct{ user *id.DiscordUser }

func (d directory) DiscordUser(context.Context, id.Workspace) (*id.DiscordUser, error) {
	return d.user, nil
}

type policy struct {
	perm    application.Permission
	blocked []application.BlockReason
}

func (p *policy) Permission(context.Context, id.DiscordUser) (application.Permission, error) {
	return p.perm, nil
}

func (p *policy) Block(_ context.Context, _ id.DiscordUser, r application.BlockReason, _ clock.Millis) error {
	p.blocked = append(p.blocked, r)
	return nil
}

type sink struct {
	sent []notify.DirectMessage
	// fail maps a send number (1-based) to its outcome.
	fail map[int]error
	// onSend runs before each send is decided.
	onSend func()
}

func (s *sink) SendDirect(_ context.Context, _ id.DiscordUser, m notify.DirectMessage) error {
	if s.onSend != nil {
		s.onSend()
	}
	s.sent = append(s.sent, m)
	return s.fail[len(s.sent)]
}

type rig struct {
	store  *remStore
	clk    *clock.Manual
	sink   *sink
	policy *policy
	runner *application.ReminderRunner
}

func newRig(t *testing.T, enabled bool) *rig {
	t.Helper()
	r := &rig{store: &remStore{}, clk: clock.NewManual(t0), sink: &sink{fail: map[int]error{}}, policy: &policy{perm: application.Allowed}}
	u := user
	r.runner = application.NewReminderRunner(r.store, r.clk, r.sink, r.policy, directory{&u}, enabled)
	return r
}

const (
	h2  = 2 * time.Hour
	h24 = 24 * time.Hour
)

func TestReminderIsSentOnceAndNeverAgain(t *testing.T) {
	r := newRig(t, true)
	r.store.add("a1", t0.Plus(time.Hour), h2)
	rep, err := r.runner.RunOnce(context.Background())
	if err != nil || rep.Sent != 1 || len(r.sink.sent) != 1 {
		t.Fatalf("first run: %+v %v sent=%d", rep, err, len(r.sink.sent))
	}
	m := r.sink.sent[0]
	if m.Title != "Extractor ending" || !strings.Contains(m.Body, "lava colony") || !strings.Contains(m.Body, "less than 2 hours left") {
		t.Fatalf("message: %+v", m)
	}
	if !strings.Contains(m.Body, "<t:1800003600:R>") {
		t.Fatalf("expiry stamp: %s", m.Body)
	}
	if m.Nonce != "pa1" {
		t.Fatalf("nonce %q", m.Nonce)
	}
	rep, _ = r.runner.RunOnce(context.Background())
	if rep.Sent != 0 || len(r.sink.sent) != 1 {
		t.Fatal("a recorded reminder is never sent again")
	}
}

func TestNonceIsTheFirst24CharactersOfTheReminderID(t *testing.T) {
	r := newRig(t, true)
	long := strings.Repeat("0123456789abcdef", 2)
	r.store.add(long, t0.Plus(time.Hour), h2)
	if _, err := r.runner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.sink.sent[0].Nonce; got != "p"+long[:24] || len(got) != 25 {
		t.Fatalf("nonce %q", got)
	}
}

func TestTwentyFourHourLeadSaysTwentyFourHours(t *testing.T) {
	r := newRig(t, true)
	r.store.add("a1", t0.Plus(20*time.Hour), h24)
	if _, err := r.runner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.sink.sent[0].Body, "less than 24 hours left") {
		t.Fatal(r.sink.sent[0].Body)
	}
}

func TestLapsedReminderIsClosedUnsent(t *testing.T) {
	r := newRig(t, true)
	// 24 h lead, but only one hour left: the 2 h reminder covers it.
	r.store.add("a1", t0.Plus(time.Hour), h24)
	r.store.add("a2", t0.Plus(-time.Minute), h2) // expired
	rep, _ := r.runner.RunOnce(context.Background())
	if rep.Sent != 0 || rep.Skipped != 2 || len(r.sink.sent) != 0 {
		t.Fatalf("%+v", rep)
	}
	if r.store.find("a1").state != "closed" || r.store.find("a2").state != "closed" {
		t.Fatal("both close unsent")
	}
}

func TestNoDiscordUserOrNoConsentClosesWithoutSending(t *testing.T) {
	r := newRig(t, true)
	r.runner = application.NewReminderRunner(r.store, r.clk, r.sink, r.policy, directory{nil}, true)
	r.store.add("a1", t0.Plus(time.Hour), h2)
	rep, _ := r.runner.RunOnce(context.Background())
	if rep.Skipped != 1 || len(r.sink.sent) != 0 || r.store.find("a1").state != "closed" {
		t.Fatalf("no user: %+v", rep)
	}
	for _, perm := range []application.Permission{application.NoConsent, application.Blocked} {
		r := newRig(t, true)
		r.policy.perm = perm
		r.store.add("a1", t0.Plus(time.Hour), h2)
		rep, _ := r.runner.RunOnce(context.Background())
		if rep.Skipped != 1 || len(r.sink.sent) != 0 {
			t.Fatalf("perm %d: %+v", perm, rep)
		}
	}
}

func TestDisabledRunnerDoesNothing(t *testing.T) {
	r := newRig(t, false)
	r.store.add("a1", t0.Plus(time.Hour), h2)
	rep, err := r.runner.RunOnce(context.Background())
	if err != nil || rep != (application.ReminderReport{}) || r.store.claims != 0 || r.store.find("a1").state != "pending" {
		t.Fatalf("%+v %v claims=%d", rep, err, r.store.claims)
	}
}

func TestReminderClosedDuringTheBatchIsNotSent(t *testing.T) {
	r := newRig(t, true)
	r.store.add("a1", t0.Plus(time.Hour), h2)
	r.store.current["a1"] = false // a sync restarted the extractor after the claim
	rep, _ := r.runner.RunOnce(context.Background())
	if rep.Sent != 0 || len(r.sink.sent) != 0 || rep.Skipped != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestFailuresAreHandledByKind(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		state string
		block []application.BlockReason
		def   uint32
		skip  uint32
	}{
		{"blocked", notify.Blocked(), "closed", []application.BlockReason{application.BlockedByUser}, 0, 1},
		{"uninstalled", notify.AppUninstalled(), "closed", []application.BlockReason{application.AppUninstalled}, 0, 1},
		{"permanent", notify.Permanent("x"), "closed", nil, 0, 1},
		{"transient", notify.Transient("x"), "pending", nil, 1, 0},
		{"unconfirmed", notify.Unconfirmed("x"), "pending", nil, 1, 0},
		{"rate limited", notify.RateLimited(time.Second), "pending", nil, 1, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, true)
			r.sink.fail[1] = c.err
			r.store.add("a1", t0.Plus(time.Hour), h2)
			rep, err := r.runner.RunOnce(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if rep.Deferred != c.def || rep.Skipped != c.skip || rep.Sent != 0 {
				t.Fatalf("%+v", rep)
			}
			if got := r.store.find("a1"); got.state != c.state || got.until != 0 {
				t.Fatalf("state %s until %d", got.state, got.until)
			}
			if len(r.policy.blocked) != len(c.block) || (len(c.block) > 0 && r.policy.blocked[0] != c.block[0]) {
				t.Fatalf("blocks %v", r.policy.blocked)
			}
		})
	}
}

func TestRateLimitStopsTheBatchAndReleasesTheRest(t *testing.T) {
	r := newRig(t, true)
	r.sink.fail[1] = notify.RateLimited(time.Second)
	for _, id := range []string{"a1", "a2", "a3"} {
		r.store.add(id, t0.Plus(time.Hour), h2)
	}
	rep, _ := r.runner.RunOnce(context.Background())
	if len(r.sink.sent) != 1 || rep.Deferred != 1 {
		t.Fatalf("one send then stop: sent=%d %+v", len(r.sink.sent), rep)
	}
	for _, row := range r.store.rows {
		if row.state != "pending" || row.until != 0 {
			t.Fatalf("%s must be pending and free: %+v", row.ID, row)
		}
	}
}

func TestClockIsReadAgainForEveryReminder(t *testing.T) {
	r := newRig(t, true)
	// Two reminders for the same expiry; the first send takes so long that the extractor has
	// expired before the second is handled.
	r.store.add("a1", t0.Plus(30*time.Minute), h2)
	r.store.add("a2", t0.Plus(30*time.Minute), h2)
	r.sink.onSend = func() { r.clk.Advance(time.Hour) }
	rep, _ := r.runner.RunOnce(context.Background())
	if rep.Sent != 1 || rep.Skipped != 1 || len(r.sink.sent) != 1 {
		t.Fatalf("%+v", rep)
	}
}

func TestPortFailureReleasesTheUnfinishedClaims(t *testing.T) {
	r := newRig(t, true)
	boom := errors.New("accounts down")
	r.runner = application.NewReminderRunner(r.store, r.clk, r.sink, &failingPolicy{boom}, directory{&user}, true)
	r.store.add("a1", t0.Plus(time.Hour), h2)
	r.store.add("a2", t0.Plus(time.Hour), h2)
	if _, err := r.runner.RunOnce(context.Background()); err == nil {
		t.Fatal("the failure surfaces")
	}
	for _, row := range r.store.rows {
		if row.state != "pending" || row.until != 0 {
			t.Fatalf("claims must be released: %+v", row)
		}
	}
}

type failingPolicy struct{ err error }

func (p *failingPolicy) Permission(context.Context, id.DiscordUser) (application.Permission, error) {
	return 0, p.err
}
func (p *failingPolicy) Block(context.Context, id.DiscordUser, application.BlockReason, clock.Millis) error {
	return p.err
}
