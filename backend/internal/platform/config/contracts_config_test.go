package config_test

import (
	"strings"
	"testing"
)

// The contracts switches of the Rust build (apps/companion/tests/config.rs): the module is off by
// default with its imports and reminders on, it needs the web console, the imports and reminders
// switch off independently of each other, and every switch accepts only the exact words true and
// false.

func TestContractsAreOffByDefaultWithImportsAndRemindersOn(t *testing.T) {
	c := mustLoad(t, base())
	if c.Contracts.Enabled || !c.Contracts.ImportsEnabled || !c.Contracts.RemindersEnabled {
		t.Fatalf("defaults: %+v, want contracts off with imports and reminders on", c.Contracts)
	}
}

func TestContractsEnabledWithoutWebIsAConfigurationError(t *testing.T) {
	_, err := load(t, with("CONTRACTS__ENABLED", "true"))
	if err == nil || !strings.Contains(err.Error(), "CONTRACTS__ENABLED") || !strings.Contains(err.Error(), "WEB__ENABLED") {
		t.Fatalf("contracts without web: %v", err)
	}
}

func TestContractsImportsAndRemindersSwitchOffIndependently(t *testing.T) {
	noImports := mustLoad(t, with("WEB__ENABLED", "true", "CONTRACTS__ENABLED", "true", "CONTRACTS__IMPORTS_ENABLED", "false"))
	if !noImports.Contracts.Enabled || noImports.Contracts.ImportsEnabled || !noImports.Contracts.RemindersEnabled {
		t.Fatalf("imports off: %+v", noImports.Contracts)
	}
	noReminders := mustLoad(t, with("WEB__ENABLED", "true", "CONTRACTS__ENABLED", "true", "CONTRACTS__REMINDERS_ENABLED", "false"))
	if !noReminders.Contracts.Enabled || !noReminders.Contracts.ImportsEnabled || noReminders.Contracts.RemindersEnabled {
		t.Fatalf("reminders off: %+v", noReminders.Contracts)
	}
}

func TestContractsSwitchesAcceptOnlyTrueOrFalse(t *testing.T) {
	for _, name := range []string{"ENABLED", "IMPORTS_ENABLED", "REMINDERS_ENABLED"} {
		for _, bad := range []string{"yes", "1", "TRUE"} {
			_, err := load(t, with("WEB__ENABLED", "true", "CONTRACTS__"+name, bad))
			if err == nil || !strings.Contains(err.Error(), "CONTRACTS__"+name) {
				t.Errorf("CONTRACTS__%s=%s: %v", name, bad, err)
			}
		}
	}
}
