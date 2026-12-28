// Package notify holds the shared shape of a private message and of a failed send. Accounts
// (the delivery test) and alerts (durable notifications) agree on these, and the Discord adapter
// produces them, so none of the three imports another.
package notify

import (
	"fmt"
	"time"
)

// MessageAction is a button under a message. Its ID only names an action: a handler never treats
// it as proof of who may press it.
type MessageAction struct{ ID, Label string }

// DirectMessage is a private message to one user. A non-empty Nonce makes Discord drop a second
// message with the same nonce, so retries of one notification reuse one nonce.
type DirectMessage struct {
	Title, Body string
	Nonce       string
	Actions     []MessageAction
}

// FailureKind classifies a failed send for the retry owner.
type FailureKind uint8

const (
	// KindAppUninstalled is Discord 50278: the app is no longer installed for the user. Permanent.
	KindAppUninstalled FailureKind = iota + 1
	// KindBlocked is Discord 50007: the user blocks the app or closed DMs. Permanent.
	KindBlocked
	// KindRateLimited carries the wait Discord demanded.
	KindRateLimited
	// KindPermanent is any other refusal that retrying cannot change.
	KindPermanent
	// KindTransient is a failure after which nothing was sent: safe to retry.
	KindTransient
	// KindUnconfirmed means the request may have reached Discord and the answer was lost. The
	// message may have been delivered, so it is never resent as a new message: a retry reuses the
	// nonce, and a person resolves it when attempts run out (ADR 0023).
	KindUnconfirmed
)

func (k FailureKind) String() string {
	switch k {
	case KindAppUninstalled:
		return "app_uninstalled"
	case KindBlocked:
		return "blocked"
	case KindRateLimited:
		return "rate_limited"
	case KindPermanent:
		return "permanent"
	case KindTransient:
		return "transient"
	case KindUnconfirmed:
		return "unconfirmed"
	}
	return "unknown"
}

// Failure is a classified send failure. Reason is a fixed word or phrase that holds no message
// text, token or address.
type Failure struct {
	Kind       FailureKind
	Reason     string
	RetryAfter time.Duration
}

func (f *Failure) Error() string {
	if f.Reason == "" {
		return "delivery failed: " + f.Kind.String()
	}
	return fmt.Sprintf("delivery failed: %s (%s)", f.Kind, f.Reason)
}

// IsPermanent reports a failure retrying cannot fix: the recipient must act first.
func (f *Failure) IsPermanent() bool {
	return f.Kind == KindAppUninstalled || f.Kind == KindBlocked || f.Kind == KindPermanent
}

// IsAmbiguous reports that the message may have been delivered.
func (f *Failure) IsAmbiguous() bool { return f.Kind == KindUnconfirmed }

func AppUninstalled() *Failure           { return &Failure{Kind: KindAppUninstalled} }
func Blocked() *Failure                  { return &Failure{Kind: KindBlocked} }
func Permanent(reason string) *Failure   { return &Failure{Kind: KindPermanent, Reason: reason} }
func Transient(reason string) *Failure   { return &Failure{Kind: KindTransient, Reason: reason} }
func Unconfirmed(reason string) *Failure { return &Failure{Kind: KindUnconfirmed, Reason: reason} }
func RateLimited(after time.Duration) *Failure {
	return &Failure{Kind: KindRateLimited, RetryAfter: after}
}
