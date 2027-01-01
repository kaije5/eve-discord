package pgstore_test

import (
	"context"
	"strings"
	"testing"

	mon "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
)

// plan is the server's plan for a statement with sequential scans made as unattractive as they can
// be, so the plan shows which index the statement is able to use.
func (r *monRig) plan(sql string) string {
	r.t.Helper()
	ctx := context.Background()
	if _, err := r.conn.Exec(ctx, `SET enable_seqscan = off`); err != nil {
		r.t.Fatal(err)
	}
	rows, err := r.conn.Query(ctx, `EXPLAIN `+sql)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// The statements of the monitors read the indexes built for them, so measuring the system does not
// scan the tables it measures.
func TestTheMonitorQueriesUseTheirIndexes(t *testing.T) {
	r := newMonRig(t)
	for _, c := range []struct{ name, sql, index string }{
		{"open delivery rows", `SELECT state, COUNT(*) FROM market_alerts_notifications WHERE state IN ('pending', 'sending', 'blocking') GROUP BY 1`, "ix_market_alerts_notifications_state"},
		{"crossings in a window", `SELECT COUNT(*) FROM market_alerts_events WHERE created_at >= 1 AND delivery IN ('suppressed_cooldown')`, "ix_market_alerts_events_created"},
		{"coverage of active alerts", `SELECT region_id, type_id, window_days, covered_observed_at, covered_baseline_revision, covered_inputs_valid, COUNT(*), MIN(updated_at), MAX(last_evaluated_at)
FROM market_alerts_alerts WHERE status = 'active'
GROUP BY region_id, type_id, window_days, covered_observed_at, covered_baseline_revision, covered_inputs_valid ORDER BY region_id, type_id`, "ix_market_alerts_alerts_market"},
	} {
		if plan := r.plan(c.sql); !strings.Contains(plan, c.index) {
			t.Errorf("%s does not use %s:\n%s", c.name, c.index, plan)
		}
	}
}

// A resumed alert has no proof of an evaluation: it is pending from the moment it was resumed, and a
// fresh evaluation makes it current.
func TestAResumedAlertIsPendingFromItsResumeUntilItIsEvaluatedAgain(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, nil)}
	r.in.holds[forge] = 1
	resumed := t0 + 30_000
	r.alert(forge, "active", nil, resumed, coverage{}, nil)
	e := r.evaluation(resumed + 10)
	if e.Outstanding[mon.AlertPending] != 1 || e.Current != 0 || e.OldestDueSince == nil || *e.OldestDueSince != resumed {
		t.Fatalf("%+v", e)
	}
	r.exec(`UPDATE market_alerts_alerts SET covered_observed_at = $1, covered_inputs_valid = 1, last_evaluated_at = $2`, int64(t0)+1_000, int64(resumed)+5)
	if e := r.evaluation(resumed + 10); e.Current != 1 || len(e.Outstanding) != 0 {
		t.Fatalf("%+v", e)
	}
}
