package application

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
)

const (
	// reminderBatch is how many reminders one run handles.
	reminderBatch = 200
	// reminderLease is how long a claim holds a reminder before another run may take it.
	reminderLease = 5 * time.Minute
)

// ReminderReport says what one run did.
type ReminderReport struct {
	Sent uint32
	// Skipped were closed without a message: lapsed, no Discord user, no consent, or blocked.
	Skipped uint32
	// Deferred stay pending for a later run after a transient failure.
	Deferred uint32
}

// ReminderRunner sends extractor reminders (ADR 0035). There is one reminder per extractor, expiry
// and lead (24 h and 2 h). It goes only to the workspace's own Discord user, after consent, and is
// never retried after a permanent failure. A restarted extractor has a new expiry, so its old
// reminders no longer match the layout and are closed unsent. Reminders only tell; nothing is
// collected.
//
// Delivery is at least once: a crash between sending and recording leaves the claim to expire and
// the reminder may be sent again; the message nonce lets Discord drop the duplicate. A recorded
// reminder is never sent again.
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

func reminderMessage(p DueReminder) notify.DirectMessage {
	lead := "24 hours"
	if p.Lead <= domain.ReminderLeads[1] {
		lead = "2 hours"
	}
	when := int64(p.Expiry) / 1000
	id := p.ID
	if len(id) > 24 {
		id = id[:24]
	}
	return notify.DirectMessage{
		Title: "Extractor ending",
		Body: fmt.Sprintf("An extractor on your %s colony ends <t:%s:R> (less than %s left). EVE Companion only reminds you: restart it and collect in game.",
			p.PlanetType, strconv.FormatInt(when, 10), lead),
		// Discord accepts at most 25 characters. The first 24 hex digits keep 96 random bits.
		Nonce: "p" + id,
	}
}

// RunOnce sends what is due. With reminders switched off nothing is claimed, sent or changed.
func (r *ReminderRunner) RunOnce(ctx context.Context) (ReminderReport, error) {
	var report ReminderReport
	if !r.enabled {
		return report, nil
	}
	now := r.clk.Now()
	claimed, err := r.store.Claim(ctx, now, now.Plus(reminderLease), reminderBatch)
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
	r.log.Warn("colonies reminder port failure", "port", what)
	return colonies.ErrUnavailable
}

func (r *ReminderRunner) closeWith(ctx context.Context, p DueReminder, wasSent bool, now clock.Millis) (outcome, error) {
	if err := r.store.Close(ctx, p.ID, wasSent, now); err != nil {
		return 0, err
	}
	if wasSent {
		return sent, nil
	}
	return skipped, nil
}

func (r *ReminderRunner) handle(ctx context.Context, p DueReminder) (outcome, error) {
	// The clock is read again for every reminder: an earlier send in the batch may have taken a
	// while.
	now := r.clk.Now()
	if domain.ReminderStateOf(p.Lead, p.Expiry, now) != domain.ReminderDue {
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
	// A sync may have restarted the extractor and closed this reminder while the lookups above
	// ran. Send only if it is still pending and still matches the stored extractor.
	current, err := r.store.StillCurrent(ctx, p.ID)
	if err != nil {
		return 0, err
	}
	if !current {
		return skipped, nil
	}
	err = r.sink.SendDirect(ctx, *user, reminderMessage(p))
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
