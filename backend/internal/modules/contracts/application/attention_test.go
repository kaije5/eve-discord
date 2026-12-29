package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/attention"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

const (
	attNow  = clock.Millis(1_800_000_000_000)
	attHour = int64(3_600_000)
)

func obligationAt(oid, phase string, deadline *int64) ObligationView {
	v := ObligationView{ID: oid, Phase: phase, Title: "Courier to Jita", Reconciliation: "not_required", Version: 1,
		UpdatedAt: attNow - clock.Millis(attHour)}
	if deadline != nil {
		d := attNow + clock.Millis(*deadline)
		v.DeadlineAt = &d
	}
	return v
}

func in(offset int64) *int64 { return &offset }

func overviewOf(o ...ObligationView) Overview { return Overview{Obligations: o} }

func TestADeadlineWithinADayNeedsYouNowWithItsDueTime(t *testing.T) {
	items := AttentionItems(overviewOf(obligationAt("a", "in_progress", in(3*attHour))), attNow)
	if len(items) != 1 {
		t.Fatalf("%+v", items)
	}
	i := items[0]
	if i.Band != attention.NeedsNow || i.Due == nil || *i.Due != attNow+clock.Millis(3*attHour) ||
		i.Link != "/app/logistics/obligations" || i.Key != "contracts:deadline:a" || i.Source != "contracts" {
		t.Fatalf("%+v", i)
	}
}

func TestADeadlineInThreeDaysAndSettledContractsHaveNoItem(t *testing.T) {
	items := AttentionItems(overviewOf(obligationAt("a", "in_progress", in(72*attHour)), obligationAt("b", "settled", in(-attHour)),
		obligationAt("c", "closed", in(attHour))), attNow)
	if len(items) != 0 {
		t.Fatalf("%+v", items)
	}
}

func TestOverdueIsListedAndItsEvidenceDiffersFromInProgress(t *testing.T) {
	soon := AttentionItems(overviewOf(obligationAt("a", "in_progress", in(attHour))), attNow)
	late := AttentionItems(overviewOf(obligationAt("a", "overdue", in(-attHour))), attNow)
	if len(late) != 1 || soon[0].Evidence == late[0].Evidence {
		t.Fatalf("%+v %+v", soon, late)
	}
}

func TestVanishedConflictingOrUnreconciledContractsAreWorthALook(t *testing.T) {
	vanished := obligationAt("v", "open", nil)
	vanished.Vanished = true
	conflict := obligationAt("c", "in_progress", nil)
	conflict.EvidenceConflict = true
	review := obligationAt("r", "settled", nil)
	review.Reconciliation = "needs_review"
	items := AttentionItems(overviewOf(vanished, conflict, review), attNow)
	if len(items) != 3 {
		t.Fatalf("%+v", items)
	}
	for _, i := range items {
		if i.Band != attention.WorthALook || !strings.HasPrefix(i.Key, "contracts:review:") {
			t.Fatalf("%+v", i)
		}
	}
}

func TestOpenAndExpiredContractsWithADeadlineAreListed(t *testing.T) {
	soon := AttentionItems(overviewOf(obligationAt("o", "open", in(attHour))), attNow)
	if len(soon) != 1 || soon[0].Band != attention.NeedsNow {
		t.Fatalf("%+v", soon)
	}
	gone := AttentionItems(overviewOf(obligationAt("e", "expired", in(-attHour))), attNow)
	if len(gone) != 1 || gone[0].Detail == nil || *gone[0].Detail != "The deadline has passed." {
		t.Fatalf("%+v", gone)
	}
	if far := AttentionItems(overviewOf(obligationAt("f", "open", in(3*24*attHour))), attNow); len(far) != 0 {
		t.Fatalf("%+v", far)
	}
}

type stubConsole struct {
	overview Overview
	err      error
}

func (s stubConsole) Overview(context.Context, actor.Actor) (Overview, error) {
	return s.overview, s.err
}

func TestTheSourceMapsItsFailuresToTodaysVocabulary(t *testing.T) {
	a := actors.For(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	clk := clock.NewManual(attNow)
	ctx := context.Background()
	if got, err := NewAttention(stubConsole{err: ErrDisabled}, clk).Items(ctx, a); !errors.Is(err, attention.ErrDisabled) || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := NewAttention(stubConsole{err: errors.New("secret detail: password=x")}, clk).Items(ctx, a); !errors.Is(err, attention.ErrUnavailable) ||
		strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
	if _, err := NewAttention(stubConsole{err: context.Canceled}, clk).Items(ctx, a); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	items, err := NewAttention(stubConsole{overview: overviewOf(obligationAt("a", "overdue", in(-attHour)))}, clk).Items(ctx, a)
	if err != nil || len(items) != 1 {
		t.Fatalf("%v %v", items, err)
	}
	if NewAttention(nil, clk).Module() != "contracts" {
		t.Fatal("module name")
	}
}
