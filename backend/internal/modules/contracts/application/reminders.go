package application

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
)

const (
	// reminderBatch is how many reminders one run handles.
	reminderBatch = 200
	// tightThreshold is the 2-hour reminder, in seconds.
	tightThreshold = 7_200
)

// ReminderReport says what one run did.
type ReminderReport struct {
	Sent uint32
	// Skipped were closed without a message: no Discord user, no consent, blocked, or no longer due.
	Skipped uint32
	// Deferred stay pending for a later run after a transient failure.
	Deferred uint32
}

// ReminderRunner sends private deadline reminders (ADR 0031). There is one reminder per
// obligation, deadline and threshold: the tightest of 24 hours and 2 hours before the deadline.
// It goes only to the workspace's own Discord user, after consent, and is never retried after a
// permanent failure. Reminders only tell; nothing is transferred.
//
// Delivery is at least once: a crash between sending and recording leaves the claim to expire
// and the reminder may be sent again; the message nonce lets Discord drop the duplicate.
type ReminderRunner struct {
	store     ReminderStore
	clk       clock.Clock
	sink      Sink
	policy    Policy
	directory Directory
	enabled   bool
	log       *slog.Logger
}

// NewReminderRunner returns the runner. With enabled false RunOnce does nothing.
func NewReminderRunner(store ReminderStore, clk clock.Clock, sink Sink, policy Policy, directory Directory, enabled bool) *ReminderRunner {
	return &ReminderRunner{store: store, clk: clk, sink: sink, policy: policy, directory: directory, enabled: enabled, log: slog.Default()}
}

type outcome uint8

const (
	sent outcome = iota + 1
	skipped
	deferred
	deferredStop
)

// ReminderMessage is the private message of one reminder.
func ReminderMessage(p PendingReminder) notify.DirectMessage {
	lead := "24 hours"
	if p.Threshold <= tightThreshold {
		lead = "2 hours"
	}
	id := p.ID
	if len(id) > 24 {
		id = id[:24]
	}
	return notify.DirectMessage{
		Title: "Contract deadline",
		Body: fmt.Sprintf("\"%s\" is due <t:%d:R> (less than %s left). EVE Companion only reminds you: nothing is transferred for you.",
			p.Title, int64(p.Deadline)/1000, lead),
		// Discord accepts at most 25 characters. The first 24 hex digits keep 96 random bits.
		Nonce: "c" + id,
	}
}

// RunOnce queues what is due and sends it. With reminders switched off nothing is queued, claimed
// or sent.
func (r *ReminderRunner) RunOnce(ctx context.Context) (ReminderReport, error) {
	var report ReminderReport
	if !r.enabled {
		return report, nil
	}
	now := r.clk.Now()
	if _, err := r.store.Enqueue(ctx, now); err != nil {
		return report, err
	}
	claimed, err := r.store.Claim(ctx, reminderBatch, now)
	if err != nil {
		return report, err
	}
	for at, p := range claimed {
		out, err := r.handle(ctx, p)
		if err != nil {
			// Free this claim and the unprocessed ones rather than wait out their lease. The
			// context may be the cause, so do not reuse it.
			rel, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			for _, un := range claimed[at:] {
				if rerr := r.store.Release(rel, un.ID); rerr != nil {
					r.log.Warn("could not release a reminder claim")
				}
			}
			cancel()
			return report, err
		}
		switch out {
		case sent:
			report.Sent++
		case skipped:
			report.Skipped++
		case deferred, deferredStop:
			if err := r.store.Release(ctx, p.ID); err != nil {
				return report, err
			}
			report.Deferred++
			if out == deferredStop {
				for _, rest := range claimed[at+1:] {
					if err := r.store.Release(ctx, rest.ID); err != nil {
						return report, err
					}
				}
				return report, nil
			}
		}
	}
	return report, nil
}

func (r *ReminderRunner) portFailure(what string, err error) error {
	if fault.IsCancellation(err) {
		return err
	}
	r.log.Warn("contracts reminder port failure", "port", what)
	return ErrUnavailable
}

func (r *ReminderRunner) closeWith(ctx context.Context, p PendingReminder, wasSent bool, now clock.Millis) (outcome, error) {
	if err := r.store.Resolve(ctx, p.ID, wasSent, now); err != nil {
		return 0, err
	}
	if wasSent {
		return sent, nil
	}
	return skipped, nil
}

// stillDue: the obligation is open, its deadline is the one the reminder was made for and still
// ahead, and the reminder is not the 24-hour one of a deadline already inside two hours.
func stillDue(p PendingReminder, now clock.Millis) bool {
	if !p.Status.Open() || p.CurrentDeadline == nil || *p.CurrentDeadline != p.Deadline || p.Deadline <= now {
		return false
	}
	return p.Threshold == tightThreshold || int64(p.Deadline)-int64(now) > tightThreshold*1000
}

func (r *ReminderRunner) handle(ctx context.Context, p PendingReminder) (outcome, error) {
	now := r.clk.Now()
	if !stillDue(p, now) {
		return r.closeWith(ctx, p, false, now)
	}
	user, err := r.directory.DiscordUser(ctx, p.Workspace)
	if err != nil {
		return 0, r.portFailure("directory", err)
	}
	if user == nil {
		return r.closeWith(ctx, p, false, now)
	}
	perm, err := r.policy.Permission(ctx, *user)
	if err != nil {
		return 0, r.portFailure("policy", err)
	}
	if perm != Allowed {
		return r.closeWith(ctx, p, false, now)
	}
	err = r.sink.SendDirect(ctx, *user, ReminderMessage(p))
	if err == nil {
		return r.closeWith(ctx, p, true, now)
	}
	var f *notify.Failure
	if !errors.As(err, &f) {
		if fault.IsCancellation(err) {
			return 0, err
		}
		// An unclassified failure is treated like a transient one: the claim is released and the
		// same nonce lets Discord drop a duplicate.
		return deferred, nil
	}
	switch f.Kind {
	case notify.KindBlocked:
		if err := r.policy.Block(ctx, *user, BlockedByUser, now); err != nil {
			return 0, r.portFailure("policy", err)
		}
		return r.closeWith(ctx, p, false, now)
	case notify.KindAppUninstalled:
		if err := r.policy.Block(ctx, *user, AppUninstalled, now); err != nil {
			return 0, r.portFailure("policy", err)
		}
		return r.closeWith(ctx, p, false, now)
	case notify.KindPermanent:
		return r.closeWith(ctx, p, false, now)
	case notify.KindRateLimited:
		return deferredStop, nil
	}
	// Transient, and Unconfirmed: the outcome of the send is unknown, so the reminder stays
	// pending and is retried with the same nonce.
	return deferred, nil
}
