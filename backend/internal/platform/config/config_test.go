package config_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"bytes"

	"github.com/kaije5/eve-discord/backend/internal/platform/config"
)

const p = "EVE_COMPANION__"

var key32 = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

// base is the smallest valid configuration: every required key and nothing else.
func base() map[string]string {
	return map[string]string{
		p + "APP__ENVIRONMENT":         "test",
		p + "APP__PUBLIC_BASE_URL":     "http://localhost:8080",
		p + "DISCORD__APPLICATION_ID":  "111111111111111111",
		p + "DISCORD__BOT_TOKEN":       "bot-canary-token",
		p + "EVE__CLIENT_ID":           "client-id",
		p + "EVE__CLIENT_SECRET":       "eve-canary-secret",
		p + "EVE__REDIRECT_URI":        "http://localhost:8080/auth/callback",
		p + "DATABASE__URL":            "postgres://user:db-canary-pass@localhost:5432/eve",
		p + "REDIS__URL":               "redis://:redis-canary-pass@localhost:6379",
		p + "SECURITY__ENCRYPTION_KEY": key32,
	}
}

func load(t *testing.T, m map[string]string) (*config.Config, error) {
	t.Helper()
	var pairs []config.Pair
	for k, v := range m {
		pairs = append(pairs, config.Pair{Key: k, Value: v})
	}
	return config.FromPairs(pairs)
}

func with(kv ...string) map[string]string {
	m := base()
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == "\x00" {
			delete(m, p+kv[i])
		} else {
			m[p+kv[i]] = kv[i+1]
		}
	}
	return m
}

func mustLoad(t *testing.T, m map[string]string) *config.Config {
	t.Helper()
	c, err := load(t, m)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return c
}

func TestMinimalConfigurationUsesTheDocumentedDefaults(t *testing.T) {
	c := mustLoad(t, base())
	checks := []struct {
		name      string
		got, want any
	}{
		{"bind", c.App.BindAddr.String(), "127.0.0.1:8080"},
		{"log format", c.App.LogFormat, "json"},
		{"log level", c.App.LogLevel, "info"},
		{"shutdown", c.App.ShutdownTimeout, 30 * time.Second},
		{"db max conns", c.Database.MaxConnections, uint32(10)},
		{"db acquire", c.Database.AcquireTimeout, 5 * time.Second},
		{"db statement", c.Database.StatementTimeout, 30 * time.Second},
		{"db lock", c.Database.LockTimeout, 5 * time.Second},
		{"db idle in tx", c.Database.IdleInTxTimeout, 30 * time.Second},
		{"snapshot days", c.Database.SnapshotRetentionDays, uint32(30)},
		{"history days", c.Database.HistoryRetentionDays, uint32(365)},
		{"job days", c.Database.JobRetentionDays, uint32(14)},
		{"event days", c.Database.EventRetentionDays, uint32(90)},
		{"migrate on start", c.Database.MigrateOnStart, true},
		{"migrations dir", c.Database.MigrationsDir, "migrations/postgres"},
		{"require cutover", c.Database.RequireCutover, false},
		{"namespace", c.Redis.KeyNamespace, "eve"},
		{"stream max", c.Redis.StreamMaxLen, uint64(10000)},
		{"redis retries", c.Redis.RetryMaxAttempts, uint32(5)},
		{"lease", c.Redis.LeaseTTL, 60 * time.Second},
		{"global concurrency", c.Workers.GlobalConcurrency, uint32(16)},
		{"exec timeout", c.Workers.ExecutionTimeout, 60 * time.Second},
		{"max attempts", c.Workers.MaxAttempts, uint32(5)},
		{"scheduler", c.Workers.SchedulerInterval, 5 * time.Second},
		{"retry base", c.Workers.RetryBase, 5 * time.Second},
		{"retry max", c.Workers.RetryMax, 600 * time.Second},
		{"reclaim", c.Workers.ReclaimIdle, 120 * time.Second},
		{"outbox batch", c.Workers.OutboxBatchSize, uint32(100)},
		{"outbox poll", c.Workers.OutboxPollInterval, 500 * time.Millisecond},
		{"backpressure", c.Workers.BackpressureLimit, uint64(5000)},
		{"periods", fmt.Sprint(c.Market.SupportedPeriodsDays), "[7 14 30 90]"},
		{"region", c.Market.DefaultRegionID, uint32(10000002)},
		{"orders refresh", c.Market.OrdersRefresh, 300 * time.Second},
		{"oauth ttl", c.Security.OAuthStateTTL, 10 * time.Minute},
		{"rate limit", c.Security.CommandRateLimitPerMinute, uint32(30)},
		{"session ttl", c.Web.SessionTTL, 12 * time.Hour},
		{"assets dir", c.Web.AssetsDir, "web"},
		{"sign-in limit", c.Web.SignInPerAddressPerMinute, uint32(20)},
		{"web off", c.Web.Enabled, false},
		{"reservations on", c.Inventory.ReservationsEnabled, true},
		{"plans on", c.Industry.PlansEnabled, true},
		{"dispatch on", c.Logistics.DispatchEnabled, true},
		{"exit stale", c.Logistics.ExitStaleAfter, 240 * time.Minute},
		{"colony stale", c.Colonies.StaleAfter, 6 * time.Hour},
		{"esi base", c.Eve.ESIBaseURL.String(), "https://esi.evetech.net"},
		{"compat date", c.Eve.CompatibilityDate, "2026-12-01"},
	}
	for _, ch := range checks {
		if ch.got != ch.want {
			t.Errorf("%s = %v, want %v", ch.name, ch.got, ch.want)
		}
	}
}

func TestEveryRequiredKeyIsRequiredAndNamedInTheError(t *testing.T) {
	for k := range base() {
		m := base()
		delete(m, k)
		_, err := load(t, m)
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Key != k {
			t.Errorf("without %s: err = %v", k, err)
		}
	}
}

func TestEmptyAndBlankValuesCountAsAbsent(t *testing.T) {
	m := with("APP__LOG_LEVEL", "   ", "DISCORD__DEV_GUILD_ID", "")
	if c := mustLoad(t, m); c.App.LogLevel != "info" || c.Discord.DevGuildID != 0 {
		t.Fatalf("got %q %d", c.App.LogLevel, c.Discord.DevGuildID)
	}
	if _, err := load(t, with("DATABASE__URL", " ")); err == nil {
		t.Fatal("a blank required value must be missing")
	}
}

func TestDiscordPublicKeyIsOptionalHexOfThirtyTwoBytes(t *testing.T) {
	if c := mustLoad(t, base()); c.Discord.PublicKey != nil {
		t.Fatal("an unset public key must stay nil")
	}
	good := strings.Repeat("ab", 32)
	c := mustLoad(t, with("DISCORD__PUBLIC_KEY", good))
	if len(c.Discord.PublicKey) != 32 || c.Discord.PublicKey[0] != 0xab {
		t.Fatalf("decoded key = %x", []byte(c.Discord.PublicKey))
	}
	for _, bad := range []string{"zz", strings.Repeat("ab", 31), strings.Repeat("ab", 33), strings.Repeat("xy", 32)} {
		_, err := load(t, with("DISCORD__PUBLIC_KEY", bad))
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Key != p+"DISCORD__PUBLIC_KEY" {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestUnknownPrefixedKeyIsRejectedOtherKeysIgnored(t *testing.T) {
	_, err := load(t, with("NOT__A__KEY", "x"))
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Key != p+"NOT__A__KEY" {
		t.Fatalf("err = %v", err)
	}
	m := base()
	m["PATH"] = "/usr/bin"
	mustLoad(t, m)
}

func TestInvalidValuesAreRejectedWithoutEchoingThem(t *testing.T) {
	cases := []struct{ key, val string }{
		{"APP__ENVIRONMENT", "staging"}, {"APP__BIND_ADDR", "nonsense"}, {"APP__LOG_FORMAT", "xml"},
		{"APP__LOG_LEVEL", "loud"}, {"APP__SHUTDOWN_TIMEOUT_SECS", "0"}, {"APP__SHUTDOWN_TIMEOUT_SECS", "-3"},
		{"APP__PUBLIC_BASE_URL", "ftp://example.org"}, {"APP__PUBLIC_BASE_URL", "not a url"},
		{"DISCORD__APPLICATION_ID", "0"}, {"DISCORD__APPLICATION_ID", "abc"}, {"DISCORD__DEV_GUILD_ID", "0"},
		{"DATABASE__URL", "mysql://u:secret-pass@h/db"}, {"DATABASE__URL", "postgres://u:secret-pass@h"},
		{"DATABASE__MAX_CONNECTIONS", "0"}, {"DATABASE__MAX_CONNECTIONS", "4294967296"},
		{"DATABASE__MIGRATE_ON_START", "maybe"}, {"DATABASE__REQUIRE_CUTOVER", "maybe"},
		{"REDIS__URL", "http://secret-pass@h"}, {"REDIS__STREAM_MAX_LEN", "0"},
		{"WORKERS__RETRY_BASE_SECS", "700"}, {"WORKERS__RECLAIM_IDLE_SECS", "60"},
		{"MARKET__ORDERS_REFRESH_SECS", "299"}, {"MARKET__SUPPORTED_PERIODS_DAYS", "7,0"},
		{"MARKET__SUPPORTED_PERIODS_DAYS", "366"}, {"MARKET__SUPPORTED_PERIODS_DAYS", "a"},
		{"SECURITY__ENCRYPTION_KEY", "short"}, {"SECURITY__ENCRYPTION_KEY", base64.StdEncoding.EncodeToString([]byte("too short"))},
		{"SECURITY__ENCRYPTION_KEY_PREVIOUS", key32},
		{"WEB__ENABLED", "yes"}, {"WEB__SESSION_TTL_SECS", "604801"}, {"WEB__TRUSTED_PROXIES", "0.0.0.0/0"},
		{"WEB__TRUSTED_PROXIES", "nope"}, {"EVE__SCOPES", "bad scope!"}, {"EVE__COMPATIBILITY_DATE", "2026-13-01"},
		{"EVE__COMPATIBILITY_DATE", "20261201"}, {"INDUSTRY__FORMULA_CHECKED_VERSION", "bad version!"},
		{"INDUSTRY__ENABLED", "1"}, {"GRANTS__ENABLED", "TRUE"}, {"COLONIES__STALE_AFTER_HOURS", "0"},
	}
	for _, c := range cases {
		_, err := load(t, with(c.key, c.val))
		var ce *config.Error
		if !errors.As(err, &ce) {
			t.Errorf("%s=%q accepted (err %v)", c.key, c.val, err)
			continue
		}
		if ce.Key != p+c.key {
			t.Errorf("%s=%q: error names %s", c.key, c.val, ce.Key)
		}
		if strings.Contains(err.Error(), c.val) && len(c.val) > 3 {
			t.Errorf("%s: error echoes the value: %v", c.key, err)
		}
	}
}

func TestZeroIsRejectedWherePositiveIsRequired(t *testing.T) {
	for _, k := range []string{
		"APP__SHUTDOWN_TIMEOUT_SECS", "DATABASE__ACQUIRE_TIMEOUT_MS", "DATABASE__STATEMENT_TIMEOUT_MS",
		"DATABASE__LOCK_TIMEOUT_MS", "DATABASE__IDLE_IN_TRANSACTION_TIMEOUT_MS", "DATABASE__SNAPSHOT_RETENTION_DAYS",
		"DATABASE__JOB_RETENTION_DAYS", "REDIS__LEASE_TTL_SECS", "REDIS__RETRY_MAX_ATTEMPTS", "WORKERS__GLOBAL_CONCURRENCY",
		"WORKERS__EXECUTION_TIMEOUT_SECS", "WORKERS__MAX_ATTEMPTS", "WORKERS__SCHEDULER_INTERVAL_SECS",
		"WORKERS__OUTBOX_BATCH_SIZE", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "WORKERS__BACKPRESSURE_LIMIT",
	} {
		if _, err := load(t, with(k, "0")); err == nil {
			t.Errorf("%s=0 accepted", k)
		}
	}
}

func TestProductionRequiresHTTPSAndAReachableUserAgent(t *testing.T) {
	prod := []string{"APP__ENVIRONMENT", "production", "APP__PUBLIC_BASE_URL", "https://eve.example.org",
		"EVE__REDIRECT_URI", "https://eve.example.org/auth/callback", "EVE__USER_AGENT", "eve-companion/0.1 (ops@example.org)"}
	mustLoad(t, with(prod...))
	for name, override := range map[string][]string{
		"http public url":   {"APP__PUBLIC_BASE_URL", "http://eve.example.org"},
		"http redirect":     {"EVE__REDIRECT_URI", "http://eve.example.org/auth/callback"},
		"http esi":          {"EVE__ESI_BASE_URL", "http://esi.example.org"},
		"anonymous agent":   {"EVE__USER_AGENT", "eve-companion/0.1"},
		"default agent too": {"EVE__USER_AGENT", "\x00"},
	} {
		if _, err := load(t, with(append(append([]string{}, prod...), override...)...)); err == nil {
			t.Errorf("%s accepted in production", name)
		}
	}
}

func TestFeatureCombinations(t *testing.T) {
	web := []string{"WEB__ENABLED", "true"}
	cat := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	on := func(keys ...string) []string {
		var out []string
		for _, k := range keys {
			out = append(out, k, "true")
		}
		return out
	}
	valid := map[string][]string{
		"web only":          web,
		"grants":            on("WEB__ENABLED", "GRANTS__ENABLED"),
		"inventory":         on("WEB__ENABLED", "INVENTORY__ENABLED"),
		"logistics":         on("WEB__ENABLED", "INVENTORY__ENABLED", "LOGISTICS__ENABLED"),
		"industry feeds":    on("WEB__ENABLED", "GRANTS__ENABLED", "INVENTORY__ENABLED", "INDUSTRY__ENABLED", "INDUSTRY__ESI_SYNC_ENABLED", "INDUSTRY__SKILLS_ENABLED", "INDUSTRY__SDE_RECIPES_ENABLED", "INDUSTRY__COST_DATA_ENABLED"),
		"planning complete": on("WEB__ENABLED", "GRANTS__ENABLED", "INVENTORY__ENABLED", "INDUSTRY__ENABLED", "COLONIES__ENABLED", "PLANNING__ENABLED"),
		"all":               on("WEB__ENABLED", "GRANTS__ENABLED", "INVENTORY__ENABLED", "CONTRACTS__ENABLED", "FINANCE__ENABLED", "LOGISTICS__ENABLED", "INDUSTRY__ENABLED", "COLONIES__ENABLED", "PLANNING__ENABLED"),
	}
	for name, kv := range valid {
		if _, err := load(t, with(kv...)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	invalid := map[string][]string{
		"grants without web":        on("GRANTS__ENABLED"),
		"inventory without web":     on("INVENTORY__ENABLED"),
		"contracts without web":     on("CONTRACTS__ENABLED"),
		"finance without web":       on("FINANCE__ENABLED"),
		"logistics without web":     on("LOGISTICS__ENABLED"),
		"logistics w/o inventory":   on("WEB__ENABLED", "LOGISTICS__ENABLED"),
		"industry w/o inventory":    on("WEB__ENABLED", "INDUSTRY__ENABLED"),
		"industry feed w/o module":  on("WEB__ENABLED", "INDUSTRY__SDE_RECIPES_ENABLED"),
		"esi sync w/o grants":       on("WEB__ENABLED", "INVENTORY__ENABLED", "INDUSTRY__ENABLED", "INDUSTRY__ESI_SYNC_ENABLED"),
		"skills w/o grants":         on("WEB__ENABLED", "INVENTORY__ENABLED", "INDUSTRY__ENABLED", "INDUSTRY__SKILLS_ENABLED"),
		"colonies w/o grants":       on("WEB__ENABLED", "COLONIES__ENABLED"),
		"planning w/o industry":     on("WEB__ENABLED", "GRANTS__ENABLED", "COLONIES__ENABLED", "PLANNING__ENABLED"),
		"planning w/o colonies":     on("WEB__ENABLED", "GRANTS__ENABLED", "INVENTORY__ENABLED", "INDUSTRY__ENABLED", "PLANNING__ENABLED"),
		"web with foreign redirect": cat(web, []string{"EVE__REDIRECT_URI", "http://other.example.org/auth/callback"}),
		"web redirect under /app":   cat(web, []string{"EVE__REDIRECT_URI", "http://localhost:8080/app/cb"}),
		"web redirect is /app":      cat(web, []string{"EVE__REDIRECT_URI", "http://localhost:8080/app"}),
		"web redirect under /api":   cat(web, []string{"EVE__REDIRECT_URI", "http://localhost:8080/api/cb"}),
		"lease beyond reclaim":      {"REDIS__LEASE_TTL_SECS", "121"},
	}
	for name, kv := range invalid {
		if _, err := load(t, with(kv...)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestSameOriginComparesDefaultPortsAndCase(t *testing.T) {
	mustLoad(t, with("WEB__ENABLED", "true", "APP__PUBLIC_BASE_URL", "https://Eve.Example.org:443",
		"EVE__REDIRECT_URI", "https://eve.example.org/auth/callback"))
}

func TestSecretsNeverAppearInAnyRepresentation(t *testing.T) {
	m := with("SECURITY__ENCRYPTION_KEY_PREVIOUS", base64.StdEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210")))
	c := mustLoad(t, m)
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("cfg", "config", c)
	js, _ := json.Marshal(c)
	all := fmt.Sprintf("%v|%+v|%#v|%s|%s|%v", c, c, c, js, buf.String(), c.Database)
	for _, canary := range []string{"bot-canary-token", "eve-canary-secret", "db-canary-pass", "redis-canary-pass", key32,
		"0123456789abcdef", "fedcba9876543210"} {
		if strings.Contains(all, canary) {
			t.Errorf("representation leaks %q", canary)
		}
	}
}

func TestErrorsNeverContainSecretValues(t *testing.T) {
	_, err := load(t, with("DATABASE__URL", "mysql://u:db-canary-pass@h/db", "REDIS__URL", "http://redis-canary-pass@h"))
	if err != nil && strings.Contains(err.Error(), "canary") {
		t.Fatalf("error leaks: %v", err)
	}
}

func TestTrustedProxiesAcceptAddressesAndPrefixes(t *testing.T) {
	c := mustLoad(t, with("WEB__TRUSTED_PROXIES", "10.0.0.0/8, 127.0.0.1 ,::1"))
	if len(c.Web.TrustedProxies) != 3 {
		t.Fatalf("got %v", c.Web.TrustedProxies)
	}
	var many []string
	for i := 0; i < 17; i++ {
		many = append(many, fmt.Sprintf("10.0.%d.1", i))
	}
	if _, err := load(t, with("WEB__TRUSTED_PROXIES", strings.Join(many, ","))); err == nil {
		t.Fatal("17 entries accepted")
	}
}

func TestDotenvIsOverlaidByTheProcessEnvironment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	var lines []string
	lines = append(lines, "# comment", "", "export "+p+"APP__LOG_LEVEL=debug", p+"APP__SHUTDOWN_TIMEOUT_SECS='45'")
	for k, v := range base() {
		lines = append(lines, k+"=\""+v+"\"")
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(path, []string{p + "APP__LOG_LEVEL=warn", "UNRELATED=1"})
	if err != nil {
		t.Fatal(err)
	}
	if c.App.LogLevel != "warn" || c.App.ShutdownTimeout != 45*time.Second {
		t.Fatalf("level %q shutdown %v", c.App.LogLevel, c.App.ShutdownTimeout)
	}
	if _, err := config.Load(filepath.Join(dir, "absent.env"), environ(base())); err != nil {
		t.Fatalf("missing .env must be fine: %v", err)
	}
}

func environ(m map[string]string) []string {
	var out []string
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func TestMalformedDotenvNamesTheLineNeverItsContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("A=1\nthis line holds hunter2-canary\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.Load(path, environ(base()))
	if err == nil || !strings.Contains(err.Error(), "line 2") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
}

// KnownKeys must contain every key the Rust application accepted, so one environment file starts
// either backend. The list is frozen in contracts/frozen/rust-config-keys.txt (G08), so this check
// does not need the Rust sources. The Go build may add keys; they are listed here on purpose.
func TestKnownKeysCoverEveryRustKeyAndAreDocumented(t *testing.T) {
	frozen, err := os.ReadFile("../../../../contracts/frozen/rust-config-keys.txt")
	if err != nil {
		t.Fatal(err)
	}
	var rust [][]string
	for _, l := range strings.Split(string(frozen), "\n") {
		if strings.HasPrefix(l, "EVE_COMPANION__") {
			rust = append(rust, []string{l, l})
		}
	}
	if len(rust) < 80 {
		t.Fatalf("parsed only %d Rust keys", len(rust))
	}
	known := map[string]bool{}
	for _, k := range config.KnownKeys() {
		known[k] = true
	}
	for _, m := range rust {
		if !known[m[1]] {
			t.Errorf("Rust key %s is not known to the Go build", m[1])
		}
		delete(known, m[1])
	}
	goOnly := map[string]bool{p + "DATABASE__MIGRATE_ON_START": true, p + "DATABASE__MIGRATIONS_DIR": true, p + "DATABASE__REQUIRE_CUTOVER": true, p + "DISCORD__PUBLIC_KEY": true}
	for k := range known {
		if !goOnly[k] {
			t.Errorf("Go key %s is not in the Go-only list", k)
		}
	}
	doc, err := os.ReadFile("../../../../docs/operations/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range config.KnownKeys() {
		if !strings.Contains(string(doc), k) {
			t.Errorf("docs/operations/configuration.md does not document %s", k)
		}
	}
}

func TestUnsupportedFeaturesListsEnabledModulesTheBuildLacks(t *testing.T) {
	c := mustLoad(t, with("WEB__ENABLED", "true", "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true"))
	got := c.EnabledFeatures()
	want := []string{"grants", "inventory", "web"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := mustLoad(t, base()).EnabledFeatures(); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestLogisticsIsOffByDefaultWithDispatchOnAndAFourHourExitLimit(t *testing.T) {
	c := mustLoad(t, with())
	if c.Logistics.Enabled || !c.Logistics.DispatchEnabled || c.Logistics.ExitStaleAfter != 4*time.Hour {
		t.Fatalf("defaults: %+v", c.Logistics)
	}
}

func TestLogisticsNeedsWebAndInventory(t *testing.T) {
	on := []string{"LOGISTICS__ENABLED", "true"}
	for name, kv := range map[string][]string{
		"no web":       append([]string{"INVENTORY__ENABLED", "true"}, on...),
		"no inventory": append([]string{"WEB__ENABLED", "true"}, on...),
	} {
		if _, err := load(t, with(kv...)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if c := mustLoad(t, with("WEB__ENABLED", "true", "INVENTORY__ENABLED", "true", "LOGISTICS__ENABLED", "true")); !c.Logistics.Enabled {
		t.Fatal("logistics with web and inventory is off")
	}
}

func TestLogisticsSwitchesAndMinutesAreValidated(t *testing.T) {
	ready := []string{"WEB__ENABLED", "true", "INVENTORY__ENABLED", "true"}
	for _, k := range []string{"LOGISTICS__ENABLED", "LOGISTICS__DISPATCH_ENABLED"} {
		_, err := load(t, with(append(ready, k, "yes")...))
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Key != p+k {
			t.Errorf("%s=yes: %v", k, err)
		}
	}
	for _, bad := range []string{"0", "abc", "-5"} {
		if _, err := load(t, with(append(ready, "LOGISTICS__EXIT_STALE_AFTER_MINUTES", bad)...)); err == nil {
			t.Errorf("minutes %q accepted", bad)
		}
	}
	c := mustLoad(t, with(append(ready, "LOGISTICS__EXIT_STALE_AFTER_MINUTES", "30")...))
	if c.Logistics.ExitStaleAfter != 30*time.Minute {
		t.Fatalf("exit stale after %v", c.Logistics.ExitStaleAfter)
	}
}

func TestPlanningIsOffByDefaultWithSuggestionsOn(t *testing.T) {
	c := mustLoad(t, with())
	if c.Planning.Enabled || !c.Planning.SuggestionsEnabled {
		t.Fatalf("defaults: %+v", c.Planning)
	}
}

func TestThePlanningSuggestionsSwitchIsIndependentOfTheModule(t *testing.T) {
	ready := []string{"WEB__ENABLED", "true", "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true", "INDUSTRY__ENABLED", "true", "COLONIES__ENABLED", "true", "PLANNING__ENABLED", "true"}
	c := mustLoad(t, with(append(ready, "PLANNING__SUGGESTIONS_ENABLED", "false")...))
	if !c.Planning.Enabled || c.Planning.SuggestionsEnabled {
		t.Fatalf("planning %+v", c.Planning)
	}
}

func TestPlanningSwitchesAcceptOnlyTrueOrFalse(t *testing.T) {
	for _, k := range []string{"PLANNING__ENABLED", "PLANNING__SUGGESTIONS_ENABLED"} {
		_, err := load(t, with(k, "yes"))
		var ce *config.Error
		if !errors.As(err, &ce) || ce.Key != p+k {
			t.Errorf("%s=yes: %v", k, err)
		}
	}
}

// While the Rust sources are still in the repository, the frozen key list must equal them. The test
// is deleted with the Rust build (G08 retirement change).
func TestFrozenRustKeysMatchTheRustSources(t *testing.T) {
	src, err := os.ReadFile("../../../../apps/companion/src/config/mod.rs")
	if err != nil {
		t.Skipf("the Rust sources are not in this checkout: %v", err)
	}
	block := string(src)
	block = block[strings.Index(block, "KNOWN_KEYS"):]
	block = block[:strings.Index(block, "];")]
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`"(EVE_COMPANION__[A-Z_]+)"`).FindAllStringSubmatch(block, -1) {
		seen[m[1]] = true
	}
	frozen, err := os.ReadFile("../../../../contracts/frozen/rust-config-keys.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(frozen), "\n") {
		if strings.HasPrefix(l, "EVE_COMPANION__") {
			if !seen[l] {
				t.Errorf("frozen key %s is not in the Rust sources", l)
			}
			delete(seen, l)
		}
	}
	for k := range seen {
		t.Errorf("Rust key %s is missing from contracts/frozen/rust-config-keys.txt", k)
	}
}
