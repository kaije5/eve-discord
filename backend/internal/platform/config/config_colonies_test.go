package config_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/config"
)

// grantsOn adds what the grants flag itself needs: a signed-in browser.
func grantsOn(kv ...string) map[string]string {
	return with(append([]string{"WEB__ENABLED", "true", "GRANTS__ENABLED", "true"}, kv...)...)
}

func TestColoniesAreOffByDefaultWithRemindersOnAndASixHourStaleLimit(t *testing.T) {
	c := mustLoad(t, base())
	if c.Colonies.Enabled || !c.Colonies.RemindersEnabled || c.Colonies.SchematicsFile != "" {
		t.Fatalf("defaults: %+v", c.Colonies)
	}
	if c.Colonies.StaleAfter != 6*time.Hour {
		t.Fatalf("stale after %v", c.Colonies.StaleAfter)
	}
}

func TestEnablingColoniesWithoutGrantsIsAConfigurationErrorThatNamesTheFlag(t *testing.T) {
	_, err := load(t, with("WEB__ENABLED", "true", "COLONIES__ENABLED", "true"))
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Key != p+"COLONIES__ENABLED" {
		t.Fatalf("error %v", err)
	}
	if !strings.Contains(err.Error(), "GRANTS__ENABLED") {
		t.Fatalf("the error does not name the missing flag: %v", err)
	}
}

func TestColoniesSettingsAreRead(t *testing.T) {
	c := mustLoad(t, grantsOn("COLONIES__ENABLED", "true", "COLONIES__SCHEMATICS_FILE", "/etc/eve/schematics.json",
		"COLONIES__STALE_AFTER_HOURS", "12", "COLONIES__REMINDERS_ENABLED", "false"))
	if !c.Colonies.Enabled || c.Colonies.RemindersEnabled {
		t.Fatalf("flags: %+v", c.Colonies)
	}
	if c.Colonies.SchematicsFile != "/etc/eve/schematics.json" || c.Colonies.StaleAfter != 12*time.Hour {
		t.Fatalf("values: %+v", c.Colonies)
	}
}

func TestColoniesValuesMustBeValidAndTheErrorNamesTheKey(t *testing.T) {
	for _, bad := range [][2]string{
		{"COLONIES__ENABLED", "yes"},
		{"COLONIES__REMINDERS_ENABLED", "1"},
		{"COLONIES__STALE_AFTER_HOURS", "0"},
		{"COLONIES__STALE_AFTER_HOURS", "soon"},
	} {
		_, err := load(t, grantsOn(bad[0], bad[1]))
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Key != p+bad[0] {
			t.Errorf("%s=%q: error %v", bad[0], bad[1], err)
		}
	}
}
