package config_test

import (
	"strings"
	"testing"
)

// The finance switches of the Rust build (apps/companion/tests/config.rs): the module is off by
// default with its wallet import on, it needs the web console, the import can be turned off alone,
// and both accept only the exact words true and false.

func TestFinanceIsOffByDefaultWithImportsOn(t *testing.T) {
	c := mustLoad(t, base())
	if c.Finance.Enabled || !c.Finance.ImportsEnabled {
		t.Fatalf("defaults: %+v, want finance off and imports on", c.Finance)
	}
}

func TestFinanceEnabledWithoutWebIsAConfigurationError(t *testing.T) {
	_, err := load(t, with("FINANCE__ENABLED", "true"))
	if err == nil || !strings.Contains(err.Error(), "FINANCE__ENABLED") || !strings.Contains(err.Error(), "WEB__ENABLED") {
		t.Fatalf("finance without web: %v", err)
	}
}

func TestFinanceImportsSwitchOffWithoutTurningTheModuleOff(t *testing.T) {
	c := mustLoad(t, with("WEB__ENABLED", "true", "FINANCE__ENABLED", "true", "FINANCE__IMPORTS_ENABLED", "false"))
	if !c.Finance.Enabled || c.Finance.ImportsEnabled {
		t.Fatalf("finance: %+v, want enabled with imports off", c.Finance)
	}
}

func TestFinanceSwitchesAcceptOnlyTrueOrFalse(t *testing.T) {
	for _, name := range []string{"ENABLED", "IMPORTS_ENABLED"} {
		for _, bad := range []string{"yes", "1", "TRUE"} {
			_, err := load(t, with("WEB__ENABLED", "true", "FINANCE__"+name, bad))
			if err == nil || !strings.Contains(err.Error(), "FINANCE__"+name) {
				t.Errorf("FINANCE__%s=%s: %v", name, bad, err)
			}
		}
	}
}
