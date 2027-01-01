package config_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/config"
)

// These tests close the G08 coverage rows for Rust config tests whose behavior the table tests in
// config_test.go do not pin one by one (previous key, scopes, market limits, proxies, assets, feature
// defaults and dependencies). Each asserts the same expected result the Rust test asserted.

func keyedErr(t *testing.T, err error, key string) {
	t.Helper()
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Key != p+key {
		t.Fatalf("want an error naming %s, got %v", key, err)
	}
}

func TestAMalformedPreviousKeyIsRejectedWithoutEchoingIt(t *testing.T) {
	for _, bad := range []string{"SENTINEL_NOT_BASE64!", base64.StdEncoding.EncodeToString(make([]byte, 16))} {
		_, err := load(t, with("SECURITY__ENCRYPTION_KEY_PREVIOUS", bad))
		keyedErr(t, err, "SECURITY__ENCRYPTION_KEY_PREVIOUS")
		if strings.Contains(err.Error(), bad) || strings.Contains(fmt.Sprintf("%#v", err), bad) {
			t.Fatalf("error echoes the value: %v", err)
		}
	}
}

func TestThePreviousKeyIsOptionalAndLoadedWhenValid(t *testing.T) {
	if c := mustLoad(t, base()); c.Security.PreviousEncryptionKey != nil {
		t.Fatal("an unset previous key must stay nil")
	}
	other := make([]byte, 32)
	for i := range other {
		other[i] = 8
	}
	c := mustLoad(t, with("SECURITY__ENCRYPTION_KEY_PREVIOUS", base64.StdEncoding.EncodeToString(other)))
	if c.Security.PreviousEncryptionKey == nil || string(c.Security.PreviousEncryptionKey.Reveal()) != string(other) {
		t.Fatal("the valid previous key was not loaded")
	}
}

func TestScopesAreSplitOnWhitespaceDefaultEmptyAndCapped(t *testing.T) {
	if c := mustLoad(t, base()); len(c.Eve.Scopes) != 0 {
		t.Fatalf("default scopes = %v", c.Eve.Scopes)
	}
	c := mustLoad(t, with("EVE__SCOPES", "  publicData   esi-wallet.read_character_wallet.v1 "))
	if fmt.Sprint(c.Eve.Scopes) != "[publicData esi-wallet.read_character_wallet.v1]" {
		t.Fatalf("scopes = %v", c.Eve.Scopes)
	}
	_, err := load(t, with("EVE__SCOPES", "publicData bad;scope"))
	keyedErr(t, err, "EVE__SCOPES")
	if strings.Contains(err.Error(), "bad;scope") {
		t.Fatalf("error echoes the value: %v", err)
	}
	var many []string
	for i := 0; i < 21; i++ {
		many = append(many, fmt.Sprintf("scope%d", i))
	}
	_, err = load(t, with("EVE__SCOPES", strings.Join(many, " ")))
	keyedErr(t, err, "EVE__SCOPES")
	if c := mustLoad(t, with("EVE__SCOPES", strings.Join(many[:20], " "))); len(c.Eve.Scopes) != 20 {
		t.Fatalf("20 scopes must load, got %d", len(c.Eve.Scopes))
	}
}

func TestMarketCollectionDefaultsAndLimits(t *testing.T) {
	c := mustLoad(t, base())
	if c.Market.TokenReserve != 600 || c.Market.SDESyncInterval.Seconds() != 86400 {
		t.Fatalf("defaults: reserve %d sde %v", c.Market.TokenReserve, c.Market.SDESyncInterval)
	}
	for _, k := range []string{"MARKET__TOKEN_RESERVE", "MARKET__SDE_SYNC_INTERVAL_SECS"} {
		if _, err := load(t, with(k, "0")); err == nil {
			t.Errorf("%s=0 accepted", k)
		}
		mustLoad(t, with(k, "10"))
	}
	for _, bad := range []string{"0", "299", "abc"} {
		if _, err := load(t, with("MARKET__ORDERS_REFRESH_SECS", bad)); err == nil {
			t.Errorf("orders refresh %q accepted", bad)
		}
	}
	if c := mustLoad(t, with("MARKET__ORDERS_REFRESH_SECS", "600")); c.Market.OrdersRefresh.Seconds() != 600 {
		t.Fatalf("orders refresh = %v", c.Market.OrdersRefresh)
	}
}

func TestSupportedPeriodsParseAndValidate(t *testing.T) {
	c := mustLoad(t, with("MARKET__SUPPORTED_PERIODS_DAYS", "7, 30"))
	if fmt.Sprint(c.Market.SupportedPeriodsDays) != "[7 30]" {
		t.Fatalf("periods = %v", c.Market.SupportedPeriodsDays)
	}
	for _, bad := range []string{"7,,30", "0", "7,x", "9999"} {
		if _, err := load(t, with("MARKET__SUPPORTED_PERIODS_DAYS", bad)); err == nil {
			t.Errorf("periods %q accepted", bad)
		}
	}
	if c := mustLoad(t, with("MARKET__SUPPORTED_PERIODS_DAYS", "")); fmt.Sprint(c.Market.SupportedPeriodsDays) != "[7 14 30 90]" {
		t.Fatalf("an empty value must fall back to the default, got %v", c.Market.SupportedPeriodsDays)
	}
}

func TestDiscordApplicationIDMustBeANonzeroU64(t *testing.T) {
	for _, bad := range []string{"0", "-1", "abc", "18446744073709551616"} {
		_, err := load(t, with("DISCORD__APPLICATION_ID", bad))
		keyedErr(t, err, "DISCORD__APPLICATION_ID")
	}
	if c := mustLoad(t, with("DISCORD__APPLICATION_ID", "18446744073709551615")); c.Discord.ApplicationID == 0 {
		t.Fatal("the largest u64 must load")
	}
}

func TestWebProxiesAssetsAndSignInDefaultsAndLimits(t *testing.T) {
	c := mustLoad(t, base())
	if c.Web.SignInPerAddressPerMinute != 20 || len(c.Web.TrustedProxies) != 0 || c.Web.AssetsDir != "web" || c.Web.Enabled {
		t.Fatalf("defaults: %+v", c.Web)
	}
	c = mustLoad(t, with("WEB__TRUSTED_PROXIES", "127.0.0.1, 10.0.0.0/8 ,fd00::/8", "WEB__SIGN_IN_PER_ADDRESS_PER_MINUTE", "5", "WEB__ASSETS_DIR", "/srv/companion/web"))
	if c.Web.SignInPerAddressPerMinute != 5 || c.Web.AssetsDir != "/srv/companion/web" {
		t.Fatalf("set values: %+v", c.Web)
	}
	has := func(addr string) bool {
		a := netip.MustParseAddr(addr)
		for _, pfx := range c.Web.TrustedProxies {
			if pfx.Contains(a) {
				return true
			}
		}
		return false
	}
	for _, ok := range []string{"127.0.0.1", "10.20.30.40", "fd12::1"} {
		if !has(ok) {
			t.Errorf("%s must be trusted", ok)
		}
	}
	if has("203.0.113.9") {
		t.Error("an address outside the list is trusted")
	}
	for _, kv := range [][2]string{
		{"TRUSTED_PROXIES", "10.0.0.0/33"}, {"TRUSTED_PROXIES", "proxy.example"}, {"TRUSTED_PROXIES", "10.0.0.1,,10.0.0.2"},
		{"TRUSTED_PROXIES", "0.0.0.0/0"}, {"TRUSTED_PROXIES", "::/0"},
		{"SIGN_IN_PER_ADDRESS_PER_MINUTE", "0"}, {"SIGN_IN_PER_ADDRESS_PER_MINUTE", "-1"}, {"SIGN_IN_PER_ADDRESS_PER_MINUTE", "many"},
	} {
		_, err := load(t, with("WEB__"+kv[0], kv[1]))
		keyedErr(t, err, "WEB__"+kv[0])
	}
}

func TestTheAppPrefixStaysFreeOfTheEveCallbackButALookalikeIsFine(t *testing.T) {
	for _, path := range []string{"/app", "/app/", "/app/callback"} {
		_, err := load(t, with("WEB__ENABLED", "true", "EVE__REDIRECT_URI", "http://localhost:8080"+path))
		keyedErr(t, err, "EVE__REDIRECT_URI")
	}
	mustLoad(t, with("WEB__ENABLED", "true", "EVE__REDIRECT_URI", "http://localhost:8080/application/cb"))
}

func TestWebIsOffByDefaultWithATwelveHourSessionAndAShorterOneCanBeSet(t *testing.T) {
	c := mustLoad(t, base())
	if c.Web.Enabled || c.Web.SessionTTL.Hours() != 12 {
		t.Fatalf("defaults: %+v", c.Web)
	}
	c = mustLoad(t, with("WEB__ENABLED", "true", "WEB__SESSION_TTL_SECS", "3600"))
	if !c.Web.Enabled || c.Web.SessionTTL.Hours() != 1 {
		t.Fatalf("set: %+v", c.Web)
	}
}

func TestGrantsAndInventoryAndIndustryDefaultsAndSwitches(t *testing.T) {
	c := mustLoad(t, base())
	if c.Grants.Enabled || c.Inventory.Enabled || !c.Inventory.ReservationsEnabled || c.Industry.Enabled || !c.Industry.PlansEnabled {
		t.Fatalf("defaults: %+v %+v %+v", c.Grants, c.Inventory, c.Industry)
	}
	if c.Industry.SDERecipesEnabled || c.Industry.CostDataEnabled || c.Industry.ESISyncEnabled || c.Industry.SkillsEnabled || c.Industry.FormulaCheckedVersion != "" {
		t.Fatalf("L01 sources must be off and the formula unchecked: %+v", c.Industry)
	}
	for _, k := range []string{"GRANTS__ENABLED", "INVENTORY__ENABLED", "INVENTORY__RESERVATIONS_ENABLED", "INDUSTRY__ENABLED", "INDUSTRY__PLANS_ENABLED"} {
		_, err := load(t, with(k, "yes"))
		keyedErr(t, err, k)
	}
	if _, err := load(t, with("WEB__ENABLED", "true", "GRANTS__ENABLED", "true")); err != nil {
		t.Fatalf("grants with web: %v", err)
	}
	// Industry without inventory names the missing switch.
	_, err := load(t, with("WEB__ENABLED", "true", "INDUSTRY__ENABLED", "true"))
	keyedErr(t, err, "INDUSTRY__ENABLED")
	if !strings.Contains(err.Error(), "INVENTORY__ENABLED") {
		t.Fatalf("error must name INVENTORY__ENABLED: %v", err)
	}
	c = mustLoad(t, with("WEB__ENABLED", "true", "INVENTORY__ENABLED", "true", "INDUSTRY__ENABLED", "true", "INDUSTRY__PLANS_ENABLED", "false"))
	if !c.Industry.Enabled || c.Industry.PlansEnabled {
		t.Fatalf("industry %+v", c.Industry)
	}
}

func TestTheL01SwitchesNeedIndustryAndTheESIOnesNeedGrants(t *testing.T) {
	for _, name := range []string{"SDE_RECIPES_ENABLED", "COST_DATA_ENABLED", "ESI_SYNC_ENABLED", "SKILLS_ENABLED"} {
		_, err := load(t, with("INDUSTRY__"+name, "true"))
		keyedErr(t, err, "INDUSTRY__"+name)
		if !strings.Contains(err.Error(), "INDUSTRY__ENABLED") {
			t.Errorf("%s: error must name INDUSTRY__ENABLED: %v", name, err)
		}
	}
	industry := []string{"WEB__ENABLED", "true", "INVENTORY__ENABLED", "true", "INDUSTRY__ENABLED", "true"}
	for _, name := range []string{"ESI_SYNC_ENABLED", "SKILLS_ENABLED"} {
		_, err := load(t, with(append(append([]string{}, industry...), "INDUSTRY__"+name, "true")...))
		if err == nil || !strings.Contains(err.Error(), "GRANTS__ENABLED") {
			t.Errorf("%s without grants: %v", name, err)
		}
		mustLoad(t, with(append(append([]string{}, industry...), "GRANTS__ENABLED", "true", "INDUSTRY__"+name, "true")...))
	}
	for _, name := range []string{"SDE_RECIPES_ENABLED", "COST_DATA_ENABLED"} {
		mustLoad(t, with(append(append([]string{}, industry...), "INDUSTRY__"+name, "true")...))
	}
	for _, name := range []string{"SDE_RECIPES_ENABLED", "COST_DATA_ENABLED", "ESI_SYNC_ENABLED", "SKILLS_ENABLED"} {
		_, err := load(t, with(append(append([]string{}, industry...), "GRANTS__ENABLED", "true", "INDUSTRY__"+name, "maybe")...))
		keyedErr(t, err, "INDUSTRY__"+name)
	}
	c := mustLoad(t, with(append(append([]string{}, industry...), "INDUSTRY__FORMULA_CHECKED_VERSION", "v1.2")...))
	if c.Industry.FormulaCheckedVersion != "v1.2" {
		t.Fatalf("formula version = %q", c.Industry.FormulaCheckedVersion)
	}
}

func TestDatabaseSettingsHaveBoundedDefaultsAndRejectMalformedURLsWithoutEchoing(t *testing.T) {
	c := mustLoad(t, base())
	if c.Database.MaxConnections != 10 || c.Database.AcquireTimeout.Seconds() != 5 {
		t.Fatalf("defaults: %+v", c.Database)
	}
	for _, bad := range []string{"mysql://u:sentinel-pass@h/db", "postgres://u:sentinel-pass@h", "sentinel-pass"} {
		_, err := load(t, with("DATABASE__URL", bad))
		keyedErr(t, err, "DATABASE__URL")
		if strings.Contains(err.Error(), "sentinel-pass") {
			t.Fatalf("error echoes the password: %v", err)
		}
	}
	for _, bad := range []string{"redis-sentinel-pass", "http://:sentinel-pass@h", "redis://:sentinel-pass@"} {
		_, err := load(t, with("REDIS__URL", bad))
		keyedErr(t, err, "REDIS__URL")
		if strings.Contains(err.Error(), "sentinel-pass") {
			t.Fatalf("error echoes the password: %v", err)
		}
	}
	for _, ok := range []string{"redis://localhost:6379", "rediss://:pw@cache.example:6380/2", "redis://:pw@[::1]:6379"} {
		mustLoad(t, with("REDIS__URL", ok))
	}
}

func TestDurationsAndCountsMustBePositiveNumbers(t *testing.T) {
	for _, k := range []string{
		"APP__SHUTDOWN_TIMEOUT_SECS", "SECURITY__OAUTH_STATE_TTL_SECS", "MARKET__ALERT_COOLDOWN_SECS", "WORKERS__GLOBAL_CONCURRENCY",
		"DATABASE__MAX_CONNECTIONS", "DATABASE__ACQUIRE_TIMEOUT_MS", "DATABASE__STATEMENT_TIMEOUT_MS", "DATABASE__LOCK_TIMEOUT_MS",
		"DATABASE__IDLE_IN_TRANSACTION_TIMEOUT_MS",
	} {
		for _, bad := range []string{"0", "-5", "abc"} {
			if _, err := load(t, with(k, bad)); err == nil {
				t.Errorf("%s=%s accepted", k, bad)
			}
		}
	}
}

func TestTheRetiredSQLiteKeysAreRejectedSoAStaleEnvFileCannotStartTheWrongStore(t *testing.T) {
	for _, old := range []string{"PATH", "BUSY_TIMEOUT_MS"} {
		_, err := load(t, with("DATABASE__"+old, "x"))
		keyedErr(t, err, "DATABASE__"+old)
	}
}

func TestSurroundingWhitespaceIsTrimmedAndTheLogLevelLowercased(t *testing.T) {
	if c := mustLoad(t, with("APP__LOG_LEVEL", "  WARN \n")); c.App.LogLevel != "warn" {
		t.Fatalf("log level = %q", c.App.LogLevel)
	}
	if c := mustLoad(t, with("APP__BIND_ADDR", "")); c.App.BindAddr.String() != "127.0.0.1:8080" {
		t.Fatalf("an empty optional key must fall back to the default, got %s", c.App.BindAddr)
	}
	if c := mustLoad(t, base()); c.App.PublicBaseURL.Scheme != "http" {
		t.Fatal("development must allow http")
	}
}

func TestWebSettingsThatAreNotUnderstoodAreRejectedNamingTheKey(t *testing.T) {
	for _, kv := range [][2]string{
		{"ENABLED", "yes"}, {"ENABLED", "1"}, {"SESSION_TTL_SECS", "0"}, {"SESSION_TTL_SECS", "-5"},
		{"SESSION_TTL_SECS", "604801"}, {"SESSION_TTL_SECS", "soon"},
	} {
		_, err := load(t, with("WEB__"+kv[0], kv[1]))
		keyedErr(t, err, "WEB__"+kv[0])
	}
}

func TestWebNeedsTheEveCallbackOnThePublicOriginAndDiscordOnlyKeepsAnyAddress(t *testing.T) {
	other := []string{"EVE__REDIRECT_URI", "http://localhost:10001/auth/callback"}
	_, err := load(t, with(append([]string{"WEB__ENABLED", "true"}, other...)...))
	keyedErr(t, err, "WEB__ENABLED")
	mustLoad(t, with(other...))
}

func TestEnvExampleDocumentsEveryKnownKeyAndItsPlaceholderKeyDoesNotLoad(t *testing.T) {
	path := "../../../../.env.example"
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range config.KnownKeys() {
		if !strings.Contains(string(text), k) {
			t.Errorf("%s is missing from .env.example", k)
		}
	}
	if _, err := config.Load(path, nil); err == nil {
		t.Fatal("the placeholder encryption key must not load")
	}
	if _, err := config.Load(path, []string{p + "SECURITY__ENCRYPTION_KEY=" + key32}); err != nil {
		t.Fatalf(".env.example with a valid key must load: %v", err)
	}
}

func TestNonUTF8EnvironmentValuesNeverPanicAndNeverEchoTheSecret(t *testing.T) {
	// Go reads the environment as byte strings, so an unrelated non-UTF-8 variable is simply ignored and
	// a prefixed one is an opaque value. Either way nothing panics and the value is not printed.
	env := environ(base())
	env = append(env, "UNRELATED_JUNK=f\xffo")
	if _, err := config.Load("", env); err != nil {
		t.Fatalf("an unrelated non-UTF-8 variable stopped the load: %v", err)
	}
	env = append(environ(with("DISCORD__BOT_TOKEN", "unused")), p+"DISCORD__BOT_TOKEN=SENTINEL_SECRET\xff")
	c, err := config.Load("", env)
	shown := fmt.Sprintf("%v %#v", err, err)
	if c != nil {
		shown += fmt.Sprintf("%v %+v %#v", c, c, c)
	}
	if strings.Contains(shown, "SENTINEL") {
		t.Fatalf("the secret value is printed: %s", shown)
	}
}
