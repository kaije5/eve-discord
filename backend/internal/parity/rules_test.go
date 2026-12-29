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
