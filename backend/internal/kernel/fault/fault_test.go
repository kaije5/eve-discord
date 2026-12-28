package fault_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
)

// Mirrors crates/kernel/src/error.rs::retry_class_mapping_is_total.
func TestRetryClassMappingIsTotal(t *testing.T) {
	wait := 3 * time.Second
	permanent := []fault.Category{fault.Validation, fault.Authentication, fault.Authorization, fault.Configuration, fault.PermanentInfra, fault.UpstreamProtocol, fault.MissingData}
	for _, c := range permanent {
		if got := c.RetryClass(wait); got != (fault.Retry{Class: fault.ClassPermanent}) {
			t.Errorf("%v = %+v", c, got)
		}
	}
	for _, c := range []fault.Category{fault.TransientInfra, fault.StaleData} {
		if got := c.RetryClass(wait); got != (fault.Retry{Class: fault.ClassTransient}) {
			t.Errorf("%v = %+v", c, got)
		}
	}
	if got := fault.RateLimited.RetryClass(wait); got != (fault.Retry{Class: fault.ClassRateLimit, After: wait}) {
		t.Errorf("rate limited = %+v", got)
	}
}

// A new category must fail here until its meaning is defined.
func TestEveryCategoryHasAMeaning(t *testing.T) {
	seen := 0
	for _, c := range fault.AllCategories() {
		seen++
		if c.String() == "" || c.String() == "unknown" {
			t.Errorf("category %d has no name", c)
		}
		if c.RetryClass(0).Class == 0 {
			t.Errorf("category %v has no retry class", c)
		}
	}
	if seen != 10 {
		t.Fatalf("expected the ten worker categories, got %d", seen)
	}
	if fault.Category(0).String() != "unknown" || fault.Category(200).String() != "unknown" {
		t.Fatal("out-of-range categories must be unknown")
	}
}

func TestMissingAndStaleAreDistinctOutcomes(t *testing.T) {
	if fault.MissingData.RetryClass(0).Class != fault.ClassPermanent || fault.StaleData.RetryClass(0).Class != fault.ClassTransient {
		t.Fatal("missing ends the attempt, stale is retried")
	}
}

func TestErrorCarriesSafeMessageAndCause(t *testing.T) {
	cause := errors.New("dial tcp 10.0.0.1: secret-host refused")
	err := fault.Wrap(fault.TransientInfra, "stock is unavailable", cause)
	if err.Error() != "stock is unavailable" {
		t.Fatalf("Error() must be the safe text only: %q", err.Error())
	}
	if !errors.Is(err, cause) {
		t.Fatal("cause must stay reachable for logs")
	}
	wrapped := fmt.Errorf("loading: %w", err)
	if fault.CategoryOf(wrapped) != fault.TransientInfra {
		t.Fatal("category through wrapping")
	}
	if fault.CategoryOf(errors.New("plain")) != fault.PermanentInfra {
		t.Fatal("an unclassified error is a permanent infrastructure fault, never a silent success")
	}
	if fault.CategoryOf(nil) != 0 {
		t.Fatal("nil has no category")
	}
}

func TestRateLimitCarriesRetryAfter(t *testing.T) {
	err := fault.NewRateLimited(7*time.Second, "slow down")
	r := fault.RetryOf(err)
	if r.Class != fault.ClassRateLimit || r.After != 7*time.Second {
		t.Fatalf("%+v", r)
	}
}

func TestCancellationAndAmbiguousOutcome(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !fault.IsCancellation(ctx.Err()) || !fault.IsCancellation(fmt.Errorf("x: %w", context.DeadlineExceeded)) {
		t.Fatal("context errors are cancellation")
	}
	if fault.IsCancellation(errors.New("boom")) {
		t.Fatal("plain error is not cancellation")
	}
	// Cancellation never classifies as a retryable infrastructure fault by itself: the caller
	// must resolve the persisted outcome first.
	amb := fault.Ambiguous(ctx.Err())
	if !fault.IsAmbiguous(amb) || !fault.IsAmbiguous(fmt.Errorf("w: %w", amb)) {
		t.Fatal("ambiguous marker survives wrapping")
	}
	if fault.IsAmbiguous(errors.New("plain")) {
		t.Fatal("plain is not ambiguous")
	}
	if !errors.Is(amb, context.Canceled) {
		t.Fatal("cause preserved")
	}
}
