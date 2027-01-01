package pgstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// These tests run the real history collector against the real store, with only ESI scripted.

type scriptedHistory struct {
	res   application.HistoryResult
	err   error
	calls []string
}

func (s *scriptedHistory) History(_ context.Context, _ market.Market, ifNoneMatch string) (application.HistoryResult, error) {
	s.calls = append(s.calls, ifNoneMatch)
	return s.res, s.err
}

type seqIDs struct{ n int }

func (i *seqIDs) New() string {
	i.n++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", i.n)
}

type historyRig struct {
	rig
	sid application.SubscriptionID
	src *scriptedHistory
	clk *clock.Manual
	c   *application.HistoryCollector
}

// The clock starts at the first second of UTC day 100.
const day100 = clock.Millis(100 * 86_400_000)

func newHistoryRig(t *testing.T) *historyRig {
	t.Helper()
	r := setup(t)
	h := &historyRig{rig: r, src: &scriptedHistory{}, clk: clock.NewManual(day100)}
	h.sid = r.hold("alert:1", forge)
	h.c = application.NewHistoryCollector(r.store, h.src, h.clk, &seqIDs{}, []uint32{7, 30}, true)
	return h
}

func (h *historyRig) run() (application.CollectOutcome, error) {
	return h.c.Collect(context.Background(), application.FetchJob{SubscriptionID: int64(h.sid), Region: uint32(forge.Region), Type: uint32(forge.Type)}, "corr")
}

func (h *historyRig) feed(etag string, expires clock.Millis, days ...domain.HistoryDay) {
	h.src.res, h.src.err = application.HistoryResult{Days: days, ETag: etag, Expires: expires}, nil
}

func (h *historyRig) baseline(window int64) string {
	h.t.Helper()
	return h.text(`SELECT average::text || '/' || days_used::text FROM market_data_baselines WHERE window_days = $1`, window)
}

func (r rig) text(sql string, args ...any) string {
	r.t.Helper()
	var s *string
	rows, err := r.conn.Query(context.Background(), sql, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&s); err != nil {
			r.t.Fatal(err)
		}
	}
	if s == nil {
		return "<none>"
	}
	return *s
}

func hday(d int32, avg int64) domain.HistoryDay { return day(d, avg) }

// Days that are missing from the feed are skipped, not counted as zero, and each period covers only
// its own window: a 7 day baseline ignores a day 10 days back that the 30 day one includes.
func TestGapDaysAreSkippedAndPeriodsOnlyCoverTheirWindow(t *testing.T) {
	h := newHistoryRig(t)
	h.feed("", 0, hday(90, 40_000), hday(93, 10_000), hday(99, 20_000))
	if out, err := h.run(); err != nil || out != application.Stored {
		t.Fatalf("run = %v %v", out, err)
	}
	if got := h.baseline(7); got != "15000/2" {
		t.Fatalf("7 day baseline = %s, want 150.00 over 2 days", got)
	}
	if got := h.baseline(30); got != "23333/3" && got != "23334/3" {
		t.Fatalf("30 day baseline = %s, want the volume weighted average of 3 days", got)
	}
}

// Fetching the same days again changes no row count and leaves the same baselines.
func TestRefetchingTheSameDaysIsIdempotent(t *testing.T) {
	h := newHistoryRig(t)
	h.feed("h1", day100+3_600_000, hday(98, 20_000), hday(99, 10_000))
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(2 * time.Hour)
	h.feed("h2", 0, hday(98, 20_000), hday(99, 10_000))
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.count(`SELECT COUNT(*) FROM market_data_history`) != 2 || h.count(`SELECT COUNT(*) FROM market_data_baselines`) != 2 {
		t.Fatal("a refetch duplicated rows")
	}
	if got := h.baseline(7); got != "15000/2" {
		t.Fatalf("baseline = %s", got)
	}
}

// A failed fetch changes nothing: the baseline and validators from before stay.
func TestAFailedFetchKeepsTheOldBaselineAndTheValidators(t *testing.T) {
	h := newHistoryRig(t)
	h.feed("h1", day100+1000, hday(99, 10_000))
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(2 * time.Second)
	h.src.err = fault.New(fault.TransientInfra, "502")
	if _, err := h.run(); err == nil || fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("err = %v, want a transient failure", err)
	}
	if got := h.baseline(7); got != "10000/1" {
		t.Fatalf("baseline after a failed fetch = %s", got)
	}
	if etag, _, _ := h.store.HistoryHead(context.Background(), h.sid); etag != "h1" {
		t.Fatalf("etag = %q", etag)
	}
}

// When every stored day has left the window and ESI has nothing new, the old baseline is removed
// rather than kept as if it were current.
func TestAnEmptyHistoryRemovesABaselineWhoseDaysLeftTheWindow(t *testing.T) {
	h := newHistoryRig(t)
	h.feed("h1", day100+1000, hday(99, 10_000))
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.baseline(7) == "<none>" {
		t.Fatal("the first fetch stored no baseline")
	}
	h.clk.Advance(10 * 24 * time.Hour)
	h.feed("", 0)
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	if got := h.baseline(7); got != "<none>" {
		t.Fatalf("a baseline of days outside the window survived: %s", got)
	}
}

// A 304 on a later day still drops the days that left the window and recomputes from what is
// stored, without asking ESI for the body again and without a new event for the same day count.
func TestANotModifiedAnswerOnALaterDayDropsTheExpiredDays(t *testing.T) {
	h := newHistoryRig(t)
	h.feed("h1", day100+1000, hday(93, 10_000), hday(99, 20_000))
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	if got := h.baseline(7); got != "15000/2" {
		t.Fatalf("baseline = %s", got)
	}
	h.clk.Advance(2 * 24 * time.Hour)
	h.src.res, h.src.err = application.HistoryResult{NotModified: true}, nil
	if out, err := h.run(); err != nil || out != application.NotModified {
		t.Fatalf("run = %v %v", out, err)
	}
	if h.src.calls[1] != "h1" {
		t.Fatalf("the request sent %q, want the stored validator", h.src.calls[1])
	}
	if got := h.baseline(7); got != "20000/1" {
		t.Fatalf("baseline after the window moved = %s", got)
	}
	if n := h.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key LIKE 'baseline:%'`); n != 2 {
		t.Fatalf("baseline events = %d, want one per UTC day", n)
	}
}

// A collection that fires early, or after the last holder released the market, sends no request.
func TestAnEarlyOrReleasedHistoryCollectionSendsNoRequest(t *testing.T) {
	h := newHistoryRig(t)
	h.feed("h1", day100+3_600_000, hday(99, 10_000))
	if _, err := h.run(); err != nil {
		t.Fatal(err)
	}
	if out, err := h.run(); err != nil || out != application.Skipped || len(h.src.calls) != 1 {
		t.Fatalf("early run = %v %v after %d requests", out, err, len(h.src.calls))
	}
	if err := h.store.Release(context.Background(), "alert:1", day100); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(24 * time.Hour)
	if out, err := h.run(); err != nil || out != application.Skipped || len(h.src.calls) != 1 {
		t.Fatalf("released run = %v %v after %d requests", out, err, len(h.src.calls))
	}
}
