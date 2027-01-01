package app_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	alertsdomain "github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// Market alerts stay keyed by Discord user, the dashboard asks per workspace (ADR 0028): the
// composition root maps one to the other. Only the unwired link was tested before.
func TestTheAlertCountOfAWorkspaceIsTheActiveAlertsOfItsDiscordUser(t *testing.T) {
	w := newMarketWorld(t)
	mine := w.user(t, 1, true)
	other := w.user(t, 2, true)
	a := w.alert(t, mine, 500_00, alertsdomain.Above)
	w.alert(t, mine, 600_00, alertsdomain.Above)
	w.alert(t, mine, 700_00, alertsdomain.Above)
	w.alert(t, other, 500_00, alertsdomain.Above)
	w.sql(t, `UPDATE market_alerts_alerts SET status = 'paused' WHERE alert_id = $1`, int64(a))

	ws := func(d int64) id.Workspace {
		v, err := id.ParseWorkspace(fmt.Sprintf("%032x", d))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct {
		name string
		ws   id.Workspace
		want uint32
	}{{"the paused alert does not count", ws(1), 2}, {"another user's alerts are theirs", ws(2), 1}} {
		got, err := w.r.ActiveAlerts(context.Background(), c.ws)
		if err != nil || got != c.want {
			t.Errorf("%s: got %d, %v; want %d", c.name, got, err, c.want)
		}
	}
}

func TestAWorkspaceWithoutDiscordHasNoAlertsAndAnUnknownOneCannotBeRead(t *testing.T) {
	w := newMarketWorld(t)
	mine := w.user(t, 1, true)
	w.alert(t, mine, 500_00, alertsdomain.Above)
	w.sql(t, `INSERT INTO accounts_workspaces (workspace_id, created_at) VALUES ($1, 1)`, fmt.Sprintf("%032x", 99))
	parse := func(d int64) id.Workspace {
		ws, err := id.ParseWorkspace(fmt.Sprintf("%032x", d))
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	if got, err := w.r.ActiveAlerts(context.Background(), parse(99)); err != nil || got != 0 {
		t.Errorf("workspace without Discord: got %d, %v; want 0", got, err)
	}
	// Unlike the Rust counter, which answered 0, an unknown workspace is an error here: the
	// dashboard only asks about a workspace it has just read, so an unknown one is a fault to see.
	if got, err := w.r.ActiveAlerts(context.Background(), parse(12345)); err == nil || got != 0 {
		t.Errorf("unknown workspace: got %d, %v; want an error", got, err)
	}
}
