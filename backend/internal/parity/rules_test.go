package parity

import "testing"

func TestRulesLoadAndJitter(t *testing.T) {
	r, err := LoadRules()
	if err != nil {
		t.Fatal(err)
	}
	row := map[string]any{"next_run_at": int64(1765000310000), "interval_ms": int64(300000)}
	r.applyJitter("scheduled_jobs", row, 1765000000000, 1765000000000)
	if row["next_run_at"] != "<within one interval>" {
		t.Fatalf("jitter not applied: %v (rules %+v)", row, r)
	}
	row = map[string]any{"next_run_at": int64(1765000340000), "interval_ms": int64(300000)}
	r.applyJitter("scheduled_jobs", row, 1765000000000, 1765000000000)
	if row["next_run_at"] == "<within one interval>" {
		t.Fatal("a value beyond one interval must stay visible")
	}
}

func TestRulesRefuseBusinessColumns(t *testing.T) {
	for _, c := range []string{"unit_price", "quantity", "expires_at", "workspace_id", "status"} {
		r := &Rules{Columns: []ColumnRule{{Table: "t", Column: c, Reason: "x"}}}
		if r.Check() == nil {
			t.Errorf("a rule on %s was accepted", c)
		}
	}
	if (&Rules{ResponseKeys: []KeyRule{{Key: "due_unix_ms", Reason: "x"}}}).Check() == nil {
		t.Error("a response key rule on a due time was accepted")
	}
}

// An added column is left out of a row while NULL; only a rule that says AnyValue leaves out a value.
func TestAddedColumnsDropNullAlwaysAndValuesOnlyWhenTheRuleSaysSo(t *testing.T) {
	r := &Rules{AddedColumns: []ColumnRule{{Table: "t", Column: "plain", Reason: "x"}, {Table: "t", Column: "any", Reason: "x", AnyValue: true}}}
	for _, tc := range []struct {
		column string
		value  any
		want   bool
	}{
		{"plain", nil, true}, {"plain", int64(1), false}, {"any", nil, true}, {"any", int64(1), true}, {"other", nil, false},
	} {
		if got := r.dropsAddedColumn("t", tc.column, tc.value); got != tc.want {
			t.Errorf("%s=%v dropped = %v, want %v", tc.column, tc.value, got, tc.want)
		}
	}
}
