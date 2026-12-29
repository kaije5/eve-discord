package application

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
)

// Delivery limits.
const (
	// MaxSends is how many times one notification is sent at most.
	MaxSends = 4
	// WorkerTimeout is how long a worker may take for one attempt. A row still in "sending" after
	// it belongs to a process that died, and its message may or may not have arrived.
	WorkerTimeout = 45 * time.Second
	// DefaultSendTimeout bounds the Discord request itself.
	DefaultSendTimeout = 20 * time.Second
	saveAttempts       = 3
)

// SendJobType is the contracted job that delivers one crossing's notification.
const SendJobType = "SendNotification"

// SendJob is the payload of a SendNotification job (contracts/messages).
type SendJob struct {
	EventID int64  `json:"event_id"`
	Attempt uint32 `json:"attempt"`
}

// DeliveryDeps are the ports the notification worker uses.
type DeliveryDeps struct {
	Store       NotificationStore
	Catalog     Catalog
	Policy      Policy
	Sink        Sink
	Clock       clock.Clock
	SendTimeout time.Duration
	Log         *slog.Logger
}

// DeliveryMetrics counts attempts since the process started.
type DeliveryMetrics struct{ Sent, Failed, Retried uint64 }

// Delivery sends the private message of a crossing. The state of every notification lives in
// PostgreSQL; Redis carries only the identifiers. A send is claimed in one statement before the
// request leaves, so a crash after the claim is never answered by sending again: the row is
// settled as unconfirmed and a person decides (ADR 0023).
type Delivery struct {
	d                     DeliveryDeps
	sent, failed, retried atomic.Uint64
}

// NewDelivery returns the worker.
func NewDelivery(d DeliveryDeps) *Delivery {
	if d.SendTimeout <= 0 {
		d.SendTimeout = DefaultSendTimeout
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Delivery{d: d}
}

// Metrics reports the attempts so far.
func (w *Delivery) Metrics() DeliveryMetrics {
	return DeliveryMetrics{Sent: w.sent.Load(), Failed: w.failed.Load(), Retried: w.retried.Load()}
}

func blockReasonOf(code string) (BlockReason, bool) {
	switch code {
	case "50278":
		return AppUninstalled, true
	case "50007":
		return BlockedByUser, true
	case "permission_denied", "invalid_destination":
		return BlockedOther, true
	}
	return 0, false
}

// classify turns a send result into the error code to store and the minimum wait before a retry
// (nil: no retry).
func classify(parent context.Context, err error) (code string, retry *time.Duration) {
	zero, wait := time.Duration(0), time.Duration(0)
	if err == nil {
		return "", nil
	}
	var f *notify.Failure
	if errors.As(err, &f) {
		switch f.Kind {
		case notify.KindBlocked:
			return "50007", nil
		case notify.KindAppUninstalled:
			return "50278", nil
		case notify.KindPermanent:
			switch f.Reason {
			case "permission_denied", "invalid_destination", "authentication":
				return f.Reason, nil
			}
			return "unknown", nil
		case notify.KindRateLimited:
			wait = f.RetryAfter
			return "rate_limited", &wait
		case notify.KindTransient:
			return "temporary", &zero
		}
		return "no_response", &zero // the answer was lost: the retry reuses the nonce
	}
	if errors.Is(err, context.DeadlineExceeded) && parent.Err() == nil {
		return "timeout", &zero
	}
	return "no_response", &zero
}

// Run executes one SendNotification job.
func (w *Delivery) Run(ctx context.Context, correlation string, j SendJob) error {
	if j.EventID <= 0 || j.Attempt < 1 || j.Attempt > MaxSends {
		return fault.New(fault.Validation, "invalid notification job")
	}
	now := w.d.Clock.Now()
	p, err := w.d.Store.Load(ctx, j.EventID, j.Attempt, now, now.Plus(-WorkerTimeout))
	if err != nil || p == nil {
		return err
	}
	if p.State == "blocking" {
		reason, ok := blockReasonOf(p.LastError)
		if !ok {
			return fault.New(fault.PermanentInfra, "a blocked notification has no recorded refusal")
		}
		return w.block(ctx, j.EventID, p.Alert.Owner, reason, p.UpdatedAt)
	}
	msg, err := w.message(ctx, j.EventID, p)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	perm, err := w.d.Policy.Permission(ctx, p.Alert.Owner)
	if err != nil {
		return err
	}
	state := "sending"
	switch perm {
	case Blocked:
		state = "suppressed_blocked"
	case NoConsent:
		state = "suppressed_no_consent"
	}
	// Claim and count exactly one network attempt. A concurrent pause or delete wins when it commits
	// before this statement. No lock is held over the request.
	started := w.d.Clock.Now()
	claimed, err := w.d.Store.Claim(ctx, j.EventID, j.Attempt, started, state)
	if err != nil || !claimed || state != "sending" {
		return err
	}
	sendCtx, cancel := context.WithTimeout(ctx, w.d.SendTimeout)
	sendErr := w.d.Sink.SendDirect(sendCtx, p.Alert.Owner, msg)
	cancel()
	return w.finish(ctx, correlation, j, p.Alert.Owner, started, sendErr)
}

func (w *Delivery) message(ctx context.Context, eventID int64, p *PendingNotification) (notify.DirectMessage, error) {
	spec := p.Alert.Spec
	item, found, err := w.d.Catalog.ItemName(ctx, spec.Market.Type)
	if err != nil {
		return notify.DirectMessage{}, err
	}
	if !found {
		item = fmt.Sprintf("item %d", spec.Market.Type)
	}
	region, found, err := w.d.Catalog.RegionName(ctx, spec.Market.Region)
	if err != nil {
		return notify.DirectMessage{}, err
	}
	if !found {
		region = fmt.Sprintf("region %d", spec.Market.Region)
	}
	var station string
	if loc, ok := spec.Scope.LocationID(); ok {
		if name, _, found, err := w.d.Catalog.Station(ctx, loc); err != nil {
			return notify.DirectMessage{}, err
		} else if found {
			station = name
		}
	}
	msg := Notification(p.Crossing, spec, item, region, station)
	msg.Nonce = fmt.Sprintf("eve:%d", eventID)
	msg.Actions = Actions(eventID, spec.Repeat)
	return msg, nil
}

// block records the recipient's permanent refusal with accounts, then settles the row. It runs
// separately from the save of the send result, so a replay only repairs account state.
func (w *Delivery) block(ctx context.Context, eventID int64, user id.DiscordUser, reason BlockReason, at clock.Millis) error {
	if err := w.d.Policy.Block(ctx, user, reason, at); err != nil {
		return err
	}
	return w.d.Store.FinishBlock(ctx, eventID)
}

func (w *Delivery) finish(ctx context.Context, correlation string, j SendJob, user id.DiscordUser, started clock.Millis, sendErr error) error {
	// The result is known and the message must not be sent again, so the save is not cancelled with
	// the job and is retried back to back: a failed save is a database error, not a rate limit.
	save := context.WithoutCancel(ctx)
	now := w.d.Clock.Now()
	code, retry := classify(ctx, sendErr)
	reason, blocked := blockReasonOf(code)
	var due *clock.Millis
	if retry != nil && j.Attempt < MaxSends {
		d := now.Plus(max(*retry, time.Duration(1<<j.Attempt)*time.Second))
		due = &d
	}
	state := "sent"
	switch {
	case blocked:
		state = "blocking"
	case due != nil:
		state = "pending"
	case code != "":
		state = "failed"
	}
	f := Finish{EventID: j.EventID, Attempt: j.Attempt, State: state, Code: code, StartedAt: started, Now: now, Due: due, Correlation: correlation}
	var outcome string
	var found bool
	var err error
	for range saveAttempts {
		if outcome, found, err = w.d.Store.Finish(save, f); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	if !found {
		w.d.Log.Info("market notification sent; its owner was erased meanwhile", "correlation_id", correlation, "attempt", j.Attempt)
		return nil
	}
	switch outcome {
	case "sent":
		w.sent.Add(1)
	case "pending":
		w.retried.Add(1)
	default:
		w.failed.Add(1)
	}
	w.d.Log.Info("market notification attempt", "correlation_id", correlation, "attempt", j.Attempt, "outcome", outcome, "code", code)
	if blocked {
		return w.block(save, j.EventID, user, reason, started)
	}
	return nil
}
