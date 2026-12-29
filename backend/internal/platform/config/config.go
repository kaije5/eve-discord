// Package config loads and validates the process configuration from EVE_COMPANION__<SECTION>__<KEY>
// variables and an optional .env file. It mirrors the Rust application's keys, defaults and
// cross-checks (apps/companion/src/config) so one environment file starts either backend. Loading
// fails fast; errors name keys and never values; secrets are redacted in every representation.
package config

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// DefaultUserAgent is the ESI user agent when none is configured. Production refuses it because
// it names no contact.
const DefaultUserAgent = "eve-companion/0.1.0"

type Environment string

const (
	Development Environment = "development"
	Test        Environment = "test"
	Production  Environment = "production"
)

type App struct {
	Environment     Environment
	BindAddr        netip.AddrPort
	PublicBaseURL   *url.URL
	LogFormat       string // json | pretty
	LogLevel        string // trace | debug | info | warn | error
	ShutdownTimeout time.Duration
}

type Discord struct {
	ApplicationID uint64
	BotToken      secret.Secret
	DevGuildID    uint64 // zero: none
	// PublicKey verifies interaction requests (Ed25519). Nil: the interactions endpoint is not served.
	PublicKey ed25519.PublicKey
}

type Eve struct {
	ClientID          string
	ClientSecret      secret.Secret
	RedirectURI       *url.URL
	Scopes            []string
	ESIBaseURL        *url.URL
	UserAgent         string
	CompatibilityDate string
	RequestTimeout    time.Duration
}

type Database struct {
	URL                   secret.Secret
	MaxConnections        uint32
	AcquireTimeout        time.Duration
	StatementTimeout      time.Duration
	LockTimeout           time.Duration
	IdleInTxTimeout       time.Duration
	SnapshotRetentionDays uint32
	HistoryRetentionDays  uint32
	JobRetentionDays      uint32
	EventRetentionDays    uint32
	// MigrateOnStart applies pending migrations when the server starts (default). Switch it off
	// where one designated migrator (`companion migrate`) owns the schema: the server then only
	// verifies the history and refuses to start on a pending or altered one.
	MigrateOnStart bool
	MigrationsDir  string
	// RequireCutover refuses to start unless the database carries the completion marker of the
	// cutover tool (internal/platform/cutover) for this process's Redis namespace. Switch it on for
	// every database that came from the Rust backend; leave it off for a database Go created.
	RequireCutover bool
}

type Redis struct {
	URL              secret.Secret
	KeyNamespace     string
	StreamMaxLen     uint64
	RetryMaxAttempts uint32
	LeaseTTL         time.Duration
}

type Workers struct {
	GlobalConcurrency  uint32
	ExecutionTimeout   time.Duration
	MaxAttempts        uint32
	SchedulerInterval  time.Duration
	RetryBase          time.Duration
	RetryMax           time.Duration
	ReclaimIdle        time.Duration
	OutboxBatchSize    uint32
	OutboxPollInterval time.Duration
	BackpressureLimit  uint64
}

type Market struct {
	DefaultRegionID      uint32
	SupportedPeriodsDays []uint32
	FreshnessLimit       time.Duration
	AlertCooldown        time.Duration
	MaxAlertsPerUser     uint32
	OrdersRefresh        time.Duration
	TokenReserve         uint32
	SDESyncInterval      time.Duration
}

type Security struct {
	EncryptionKey         secret.Bytes
	PreviousEncryptionKey *secret.Bytes
	OAuthStateTTL         time.Duration
	// CommandRateLimitPerMinute is the most commands one user may run per minute.
	CommandRateLimitPerMinute uint32
}

type Web struct {
	Enabled                   bool
	SessionTTL                time.Duration
	AssetsDir                 string
	SignInPerAddressPerMinute uint32
	TrustedProxies            []netip.Prefix
}

type Grants struct{ Enabled bool }
type Inventory struct{ Enabled, ReservationsEnabled bool }
type Contracts struct{ Enabled, ImportsEnabled, RemindersEnabled bool }
type Finance struct{ Enabled, ImportsEnabled bool }
type Logistics struct {
	Enabled, DispatchEnabled bool
	ExitStaleAfter           time.Duration
}
type Industry struct {
	Enabled, PlansEnabled, SDERecipesEnabled, CostDataEnabled, ESISyncEnabled, SkillsEnabled bool
	FormulaCheckedVersion                                                                    string
}
type Colonies struct {
	Enabled, RemindersEnabled bool
	SchematicsFile            string
	StaleAfter                time.Duration
}
type Planning struct{ Enabled, SuggestionsEnabled bool }

// Config is the complete validated configuration.
type Config struct {
	App       App
	Discord   Discord
	Eve       Eve
	Database  Database
	Redis     Redis
	Workers   Workers
	Market    Market
	Security  Security
	Web       Web
	Grants    Grants
	Inventory Inventory
	Contracts Contracts
	Finance   Finance
	Logistics Logistics
	Industry  Industry
	Colonies  Colonies
	Planning  Planning
}

// EnabledFeatures lists the feature modules switched on, sorted. The composition root compares it
// with the modules the build provides and refuses to start on a mismatch.
func (c *Config) EnabledFeatures() []string {
	var out []string
	for name, on := range map[string]bool{
		"web": c.Web.Enabled, "grants": c.Grants.Enabled, "inventory": c.Inventory.Enabled,
		"contracts": c.Contracts.Enabled, "finance": c.Finance.Enabled, "logistics": c.Logistics.Enabled,
		"industry": c.Industry.Enabled, "colonies": c.Colonies.Enabled, "planning": c.Planning.Enabled,
	} {
		if on {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// FromPairs builds the configuration from explicit pairs. Keys without the EVE_COMPANION__
// prefix are ignored.
func FromPairs(pairs []Pair) (*Config, error) {
	e, err := newEnv(pairs)
	if err != nil {
		return nil, err
	}
	var c Config
	steps := []func(*env, *Config) error{loadApp, loadDiscord, loadEve, loadDatabase, loadRedis, loadWorkers,
		loadMarket, loadSecurity, loadWeb, loadFeatures, crossChecks}
	for _, step := range steps {
		if err := step(e, &c); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func loadApp(e *env, c *Config) error {
	raw, err := e.required("APP", "ENVIRONMENT")
	if err != nil {
		return err
	}
	switch Environment(raw) {
	case Development, Test, Production:
		c.App.Environment = Environment(raw)
	default:
		return invalid(key("APP", "ENVIRONMENT"), "expected development, test or production")
	}
	c.App.BindAddr = netip.MustParseAddrPort("127.0.0.1:8080")
	if raw := e.opt("APP", "BIND_ADDR"); raw != "" {
		if c.App.BindAddr, err = netip.ParseAddrPort(raw); err != nil {
			return invalid(key("APP", "BIND_ADDR"), "expected an address such as 127.0.0.1:8080")
		}
	}
	raw, err = e.required("APP", "PUBLIC_BASE_URL")
	if err != nil {
		return err
	}
	if c.App.PublicBaseURL, err = publicURL(key("APP", "PUBLIC_BASE_URL"), raw, c.App.Environment); err != nil {
		return err
	}
	switch v := e.opt("APP", "LOG_FORMAT"); v {
	case "", "json":
		c.App.LogFormat = "json"
	case "pretty":
		c.App.LogFormat = "pretty"
	default:
		return invalid(key("APP", "LOG_FORMAT"), "expected json or pretty")
	}
	c.App.LogLevel = "info"
	if v := strings.ToLower(e.opt("APP", "LOG_LEVEL")); v != "" {
		switch v {
		case "trace", "debug", "info", "warn", "error":
			c.App.LogLevel = v
		default:
			return invalid(key("APP", "LOG_LEVEL"), "expected trace, debug, info, warn or error")
		}
	}
	c.App.ShutdownTimeout, err = e.secs("APP", "SHUTDOWN_TIMEOUT_SECS", 30)
	return err
}

// publicURL parses an absolute http or https URL with a host. Production accepts only https.
func publicURL(k, raw string, environment Environment) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return nil, invalid(k, "expected an absolute URL with a host")
	}
	switch {
	case u.Scheme == "https", u.Scheme == "http" && environment != Production:
		return u, nil
	case u.Scheme == "http":
		return nil, invalid(k, "production requires an https URL")
	}
	return nil, invalid(k, "expected an http or https URL")
}

func snowflake(name, raw string) (uint64, error) {
	var n uint64
	for _, r := range raw {
		if r < '0' || r > '9' || n > (1<<64-1)/10 {
			return 0, invalid(key("DISCORD", name), "expected a non-zero unsigned 64-bit integer")
		}
		d := uint64(r - '0')
		if n*10 > 1<<64-1-d {
			return 0, invalid(key("DISCORD", name), "expected a non-zero unsigned 64-bit integer")
		}
		n = n*10 + d
	}
	if n == 0 {
		return 0, invalid(key("DISCORD", name), "expected a non-zero unsigned 64-bit integer")
	}
	return n, nil
}

func loadDiscord(e *env, c *Config) error {
	raw, err := e.required("DISCORD", "APPLICATION_ID")
	if err != nil {
		return err
	}
	if c.Discord.ApplicationID, err = snowflake("APPLICATION_ID", raw); err != nil {
		return err
	}
	token, err := e.required("DISCORD", "BOT_TOKEN")
	if err != nil {
		return err
	}
	c.Discord.BotToken = secret.New(token)
	if raw := e.opt("DISCORD", "DEV_GUILD_ID"); raw != "" {
		if c.Discord.DevGuildID, err = snowflake("DEV_GUILD_ID", raw); err != nil {
			return err
		}
	}
	if raw := e.opt("DISCORD", "PUBLIC_KEY"); raw != "" {
		b, err := hex.DecodeString(raw)
		if err != nil || len(b) != ed25519.PublicKeySize {
			return invalid(key("DISCORD", "PUBLIC_KEY"), "expected 64 hexadecimal characters (the application's public key)")
		}
		c.Discord.PublicKey = ed25519.PublicKey(b)
	}
	return nil
}

func isCalendarShaped(d string) bool {
	if len(d) != 10 || d[4] != '-' || d[7] != '-' {
		return false
	}
	digits := func(s string) (int, bool) {
		n := 0
		for _, r := range s {
			if r < '0' || r > '9' {
				return 0, false
			}
			n = n*10 + int(r-'0')
		}
		return n, true
	}
	_, y := digits(d[:4])
	m, mo := digits(d[5:7])
	day, dd := digits(d[8:])
	return y && mo && dd && m >= 1 && m <= 12 && day >= 1 && day <= 31
}

func loadEve(e *env, c *Config) error {
	var err error
	if c.Eve.ClientID, err = e.required("EVE", "CLIENT_ID"); err != nil {
		return err
	}
	sec, err := e.required("EVE", "CLIENT_SECRET")
	if err != nil {
		return err
	}
	c.Eve.ClientSecret = secret.New(sec)
	raw, err := e.required("EVE", "REDIRECT_URI")
	if err != nil {
		return err
	}
	if c.Eve.RedirectURI, err = publicURL(key("EVE", "REDIRECT_URI"), raw, c.App.Environment); err != nil {
		return err
	}
	c.Eve.Scopes = strings.Fields(e.opt("EVE", "SCOPES"))
	if len(c.Eve.Scopes) > 20 {
		return invalid(key("EVE", "SCOPES"), "expected at most 20 scopes")
	}
	for _, s := range c.Eve.Scopes {
		for _, r := range s {
			if !(r == '.' || r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
				return invalid(key("EVE", "SCOPES"), "scopes may contain only letters, digits, '.', '_' and '-'")
			}
		}
	}
	raw = e.opt("EVE", "ESI_BASE_URL")
	if raw == "" {
		raw = "https://esi.evetech.net"
	}
	if c.Eve.ESIBaseURL, err = publicURL(key("EVE", "ESI_BASE_URL"), raw, c.App.Environment); err != nil {
		return err
	}
	c.Eve.UserAgent = e.opt("EVE", "USER_AGENT")
	if c.Eve.UserAgent == "" {
		c.Eve.UserAgent = DefaultUserAgent
	}
	// ESI may ban generic agents; in production the operator must be reachable.
	if c.App.Environment == Production && !strings.ContainsAny(c.Eve.UserAgent, "@") &&
		!strings.Contains(c.Eve.UserAgent, "http://") && !strings.Contains(c.Eve.UserAgent, "https://") {
		return invalid(key("EVE", "USER_AGENT"), `production needs a contact email or URL in the user agent, e.g. "eve-companion/0.1 (you@example.com)"`)
	}
	c.Eve.CompatibilityDate = e.opt("EVE", "COMPATIBILITY_DATE")
	if c.Eve.CompatibilityDate == "" {
		c.Eve.CompatibilityDate = "2026-12-01"
	}
	if !isCalendarShaped(c.Eve.CompatibilityDate) {
		return invalid(key("EVE", "COMPATIBILITY_DATE"), "expected a date in YYYY-MM-DD form")
	}
	c.Eve.RequestTimeout, err = e.secs("EVE", "REQUEST_TIMEOUT_SECS", 30)
	return err
}

func loadDatabase(e *env, c *Config) error {
	raw, err := e.required("DATABASE", "URL")
	if err != nil {
		return err
	}
	const expected = "expected a postgres:// or postgresql:// URL with a host and a database name"
	u, perr := url.Parse(raw)
	if perr != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() == "" || strings.Trim(u.Path, "/") == "" {
		return invalid(key("DATABASE", "URL"), expected)
	}
	c.Database.URL = secret.New(raw)
	d := &c.Database
	if d.MaxConnections, err = e.u32("DATABASE", "MAX_CONNECTIONS", 10); err != nil {
		return err
	}
	for _, f := range []struct {
		dst  *time.Duration
		name string
		def  uint64
	}{
		{&d.AcquireTimeout, "ACQUIRE_TIMEOUT_MS", 5_000}, {&d.StatementTimeout, "STATEMENT_TIMEOUT_MS", 30_000},
		{&d.LockTimeout, "LOCK_TIMEOUT_MS", 5_000}, {&d.IdleInTxTimeout, "IDLE_IN_TRANSACTION_TIMEOUT_MS", 30_000},
	} {
		if *f.dst, err = e.millis("DATABASE", f.name, f.def); err != nil {
			return err
		}
	}
	for _, f := range []struct {
		dst  *uint32
		name string
		def  uint32
	}{
		{&d.SnapshotRetentionDays, "SNAPSHOT_RETENTION_DAYS", 30}, {&d.HistoryRetentionDays, "HISTORY_RETENTION_DAYS", 365},
		{&d.JobRetentionDays, "JOB_RETENTION_DAYS", 14}, {&d.EventRetentionDays, "EVENT_RETENTION_DAYS", 90},
	} {
		if *f.dst, err = e.u32("DATABASE", f.name, f.def); err != nil {
			return err
		}
	}
	if d.MigrateOnStart, err = e.flag("DATABASE", "MIGRATE_ON_START", true); err != nil {
		return err
	}
	if d.MigrationsDir = e.opt("DATABASE", "MIGRATIONS_DIR"); d.MigrationsDir == "" {
		d.MigrationsDir = "migrations/postgres"
	}
	if d.RequireCutover, err = e.flag("DATABASE", "REQUIRE_CUTOVER", false); err != nil {
		return err
	}
	return nil
}

func loadRedis(e *env, c *Config) error {
	raw, err := e.required("REDIS", "URL")
	if err != nil {
		return err
	}
	u, perr := url.Parse(raw)
	if perr != nil || (u.Scheme != "redis" && u.Scheme != "rediss") || u.Hostname() == "" {
		return invalid(key("REDIS", "URL"), "expected a redis:// or rediss:// URL with a host and an optional numeric port")
	}
	r := &c.Redis
	r.URL = secret.New(raw)
	if r.KeyNamespace = e.opt("REDIS", "KEY_NAMESPACE"); r.KeyNamespace == "" {
		r.KeyNamespace = "eve"
	}
	if r.StreamMaxLen, err = e.u64("REDIS", "STREAM_MAX_LEN", 10_000); err != nil {
		return err
	}
	if r.RetryMaxAttempts, err = e.u32("REDIS", "RETRY_MAX_ATTEMPTS", 5); err != nil {
		return err
	}
	r.LeaseTTL, err = e.secs("REDIS", "LEASE_TTL_SECS", 60)
	return err
}

func loadWorkers(e *env, c *Config) error {
	w := &c.Workers
	var err error
	if w.ExecutionTimeout, err = e.secs("WORKERS", "EXECUTION_TIMEOUT_SECS", 60); err != nil {
		return err
	}
	if w.RetryBase, err = e.secs("WORKERS", "RETRY_BASE_SECS", 5); err != nil {
		return err
	}
	if w.RetryMax, err = e.secs("WORKERS", "RETRY_MAX_SECS", 600); err != nil {
		return err
	}
	if w.ReclaimIdle, err = e.secs("WORKERS", "RECLAIM_IDLE_SECS", 120); err != nil {
		return err
	}
	if w.RetryBase > w.RetryMax {
		return invalid(key("WORKERS", "RETRY_BASE_SECS"), "must not exceed RETRY_MAX_SECS")
	}
	if w.ReclaimIdle <= w.ExecutionTimeout {
		return invalid(key("WORKERS", "RECLAIM_IDLE_SECS"), "must be greater than EXECUTION_TIMEOUT_SECS, or running jobs would be reclaimed")
	}
	if w.GlobalConcurrency, err = e.u32("WORKERS", "GLOBAL_CONCURRENCY", 16); err != nil {
		return err
	}
	if w.MaxAttempts, err = e.u32("WORKERS", "MAX_ATTEMPTS", 5); err != nil {
		return err
	}
	if w.SchedulerInterval, err = e.secs("WORKERS", "SCHEDULER_INTERVAL_SECS", 5); err != nil {
		return err
	}
	if w.OutboxBatchSize, err = e.u32("WORKERS", "OUTBOX_BATCH_SIZE", 100); err != nil {
		return err
	}
	if w.OutboxPollInterval, err = e.millis("WORKERS", "OUTBOX_POLL_INTERVAL_MS", 500); err != nil {
		return err
	}
	w.BackpressureLimit, err = e.u64("WORKERS", "BACKPRESSURE_LIMIT", 5_000)
	return err
}

func loadMarket(e *env, c *Config) error {
	m := &c.Market
	m.SupportedPeriodsDays = []uint32{7, 14, 30, 90}
	if raw := e.opt("MARKET", "SUPPORTED_PERIODS_DAYS"); raw != "" {
		m.SupportedPeriodsDays = nil
		for _, part := range strings.Split(raw, ",") {
			n, err := parseDays(strings.TrimSpace(part))
			if err != nil {
				return invalid(key("MARKET", "SUPPORTED_PERIODS_DAYS"), "expected comma-separated day counts between 1 and 365")
			}
			m.SupportedPeriodsDays = append(m.SupportedPeriodsDays, n)
		}
	}
	var err error
	if m.OrdersRefresh, err = e.secs("MARKET", "ORDERS_REFRESH_SECS", 300); err != nil {
		return err
	}
	if m.OrdersRefresh < 300*time.Second {
		return invalid(key("MARKET", "ORDERS_REFRESH_SECS"), "must be at least 300 seconds, the ESI cache time of market orders")
	}
	if m.DefaultRegionID, err = e.u32("MARKET", "DEFAULT_REGION_ID", 10_000_002); err != nil {
		return err
	}
	if m.FreshnessLimit, err = e.secs("MARKET", "FRESHNESS_LIMIT_SECS", 15*60); err != nil {
		return err
	}
	if m.AlertCooldown, err = e.secs("MARKET", "ALERT_COOLDOWN_SECS", 30*60); err != nil {
		return err
	}
	if m.MaxAlertsPerUser, err = e.u32("MARKET", "MAX_ALERTS_PER_USER", 25); err != nil {
		return err
	}
	if m.TokenReserve, err = e.u32("MARKET", "TOKEN_RESERVE", 600); err != nil {
		return err
	}
	m.SDESyncInterval, err = e.secs("MARKET", "SDE_SYNC_INTERVAL_SECS", 86_400)
	return err
}

func parseDays(s string) (uint32, error) {
	var n uint32
	if s == "" {
		return 0, errBad
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errBad
		}
		n = n*10 + uint32(r-'0')
		if n > 365 {
			return 0, errBad
		}
	}
	if n == 0 {
		return 0, errBad
	}
	return n, nil
}

type badValue struct{}

func (badValue) Error() string { return "bad value" }

var errBad error = badValue{}

func decodeKey(name, raw string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(b) != 32 {
		return nil, invalid(key("SECURITY", name), "expected base64 of exactly 32 bytes")
	}
	return b, nil
}

func loadSecurity(e *env, c *Config) error {
	raw, err := e.required("SECURITY", "ENCRYPTION_KEY")
	if err != nil {
		return err
	}
	cur, err := decodeKey("ENCRYPTION_KEY", raw)
	if err != nil {
		return err
	}
	c.Security.EncryptionKey = secret.NewBytes(cur)
	if raw := e.opt("SECURITY", "ENCRYPTION_KEY_PREVIOUS"); raw != "" {
		prev, err := decodeKey("ENCRYPTION_KEY_PREVIOUS", raw)
		if err != nil {
			return err
		}
		if string(prev) == string(cur) {
			return invalid(key("SECURITY", "ENCRYPTION_KEY_PREVIOUS"), "must differ from ENCRYPTION_KEY")
		}
		b := secret.NewBytes(prev)
		c.Security.PreviousEncryptionKey = &b
	}
	if c.Security.OAuthStateTTL, err = e.secs("SECURITY", "OAUTH_STATE_TTL_SECS", 10*60); err != nil {
		return err
	}
	c.Security.CommandRateLimitPerMinute, err = e.u32("SECURITY", "COMMAND_RATE_LIMIT_PER_MINUTE", 30)
	return err
}

func loadWeb(e *env, c *Config) error {
	w := &c.Web
	var err error
	if w.Enabled, err = e.flag("WEB", "ENABLED", false); err != nil {
		return err
	}
	if w.SessionTTL, err = e.secs("WEB", "SESSION_TTL_SECS", 12*3600); err != nil {
		return err
	}
	if w.SessionTTL > 7*24*time.Hour {
		return invalid(key("WEB", "SESSION_TTL_SECS"), "must not exceed 604800 (seven days)")
	}
	if w.AssetsDir = e.opt("WEB", "ASSETS_DIR"); w.AssetsDir == "" {
		w.AssetsDir = "web"
	}
	if w.SignInPerAddressPerMinute, err = e.u32("WEB", "SIGN_IN_PER_ADDRESS_PER_MINUTE", 20); err != nil {
		return err
	}
	if raw := e.opt("WEB", "TRUSTED_PROXIES"); raw != "" {
		entries := strings.Split(raw, ",")
		if len(entries) > 16 {
			return invalid(key("WEB", "TRUSTED_PROXIES"), "expected at most 16 entries")
		}
		for _, entry := range entries {
			entry = strings.TrimSpace(entry)
			prefix, perr := netip.ParsePrefix(entry)
			if perr != nil {
				addr, aerr := netip.ParseAddr(entry)
				if aerr != nil {
					return invalid(key("WEB", "TRUSTED_PROXIES"), "expected comma-separated IP addresses or CIDR ranges such as 10.0.0.0/8")
				}
				prefix = netip.PrefixFrom(addr, addr.BitLen())
			}
			if prefix.Bits() == 0 {
				return invalid(key("WEB", "TRUSTED_PROXIES"), "must not trust every address: a client could then choose its own")
			}
			w.TrustedProxies = append(w.TrustedProxies, prefix)
		}
	}
	return nil
}

var versionLabel = func(s string) bool {
	if len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r == '-' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

func loadFeatures(e *env, c *Config) error {
	type f struct {
		dst       *bool
		sec, name string
		def       bool
	}
	flags := []f{
		{&c.Grants.Enabled, "GRANTS", "ENABLED", false},
		{&c.Inventory.Enabled, "INVENTORY", "ENABLED", false}, {&c.Inventory.ReservationsEnabled, "INVENTORY", "RESERVATIONS_ENABLED", true},
		{&c.Contracts.Enabled, "CONTRACTS", "ENABLED", false}, {&c.Contracts.ImportsEnabled, "CONTRACTS", "IMPORTS_ENABLED", true},
		{&c.Contracts.RemindersEnabled, "CONTRACTS", "REMINDERS_ENABLED", true},
		{&c.Finance.Enabled, "FINANCE", "ENABLED", false}, {&c.Finance.ImportsEnabled, "FINANCE", "IMPORTS_ENABLED", true},
		{&c.Logistics.Enabled, "LOGISTICS", "ENABLED", false}, {&c.Logistics.DispatchEnabled, "LOGISTICS", "DISPATCH_ENABLED", true},
		{&c.Industry.Enabled, "INDUSTRY", "ENABLED", false}, {&c.Industry.PlansEnabled, "INDUSTRY", "PLANS_ENABLED", true},
		{&c.Industry.SDERecipesEnabled, "INDUSTRY", "SDE_RECIPES_ENABLED", false},
		{&c.Industry.CostDataEnabled, "INDUSTRY", "COST_DATA_ENABLED", false},
		{&c.Industry.ESISyncEnabled, "INDUSTRY", "ESI_SYNC_ENABLED", false}, {&c.Industry.SkillsEnabled, "INDUSTRY", "SKILLS_ENABLED", false},
		{&c.Colonies.Enabled, "COLONIES", "ENABLED", false}, {&c.Colonies.RemindersEnabled, "COLONIES", "REMINDERS_ENABLED", true},
		{&c.Planning.Enabled, "PLANNING", "ENABLED", false}, {&c.Planning.SuggestionsEnabled, "PLANNING", "SUGGESTIONS_ENABLED", true},
	}
	var err error
	for _, fl := range flags {
		if *fl.dst, err = e.flag(fl.sec, fl.name, fl.def); err != nil {
			return err
		}
	}
	mins, err := e.secs("LOGISTICS", "EXIT_STALE_AFTER_MINUTES", 240)
	if err != nil {
		return err
	}
	c.Logistics.ExitStaleAfter = mins / time.Second * time.Minute
	hours, err := e.secs("COLONIES", "STALE_AFTER_HOURS", 6)
	if err != nil {
		return err
	}
	c.Colonies.StaleAfter = hours / time.Second * time.Hour
	c.Colonies.SchematicsFile = e.opt("COLONIES", "SCHEMATICS_FILE")
	c.Industry.FormulaCheckedVersion = e.opt("INDUSTRY", "FORMULA_CHECKED_VERSION")
	if !versionLabel(c.Industry.FormulaCheckedVersion) {
		return invalid(key("INDUSTRY", "FORMULA_CHECKED_VERSION"), "expected up to 32 letters, digits, '-' or '.'")
	}
	return nil
}

func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[strings.ToLower(u.Scheme)]
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

func crossChecks(_ *env, c *Config) error {
	type rule struct {
		ok       bool
		sec, key string
		reason   string
	}
	rules := []rule{
		{!c.Grants.Enabled || c.Web.Enabled, "GRANTS", "ENABLED", "requires WEB__ENABLED=true: a permission is granted by a signed-in browser"},
		{!c.Inventory.Enabled || c.Web.Enabled, "INVENTORY", "ENABLED", "requires WEB__ENABLED=true: stock is managed from a signed-in browser"},
		{!c.Contracts.Enabled || c.Web.Enabled, "CONTRACTS", "ENABLED", "requires WEB__ENABLED=true: obligations are managed from a signed-in browser"},
		{!c.Finance.Enabled || c.Web.Enabled, "FINANCE", "ENABLED", "requires WEB__ENABLED=true: finance records are managed from a signed-in browser"},
		{!c.Logistics.Enabled || c.Web.Enabled, "LOGISTICS", "ENABLED", "requires WEB__ENABLED=true: trips are managed from a signed-in browser"},
		{!c.Logistics.Enabled || c.Inventory.Enabled, "LOGISTICS", "ENABLED", "requires INVENTORY__ENABLED=true: an outbound line reserves stock"},
		{!c.Industry.Enabled || c.Inventory.Enabled, "INDUSTRY", "ENABLED", "requires INVENTORY__ENABLED=true: a plan reserves its inputs"},
	}
	for _, f := range []struct {
		on   bool
		name string
	}{{c.Industry.SDERecipesEnabled, "SDE_RECIPES_ENABLED"}, {c.Industry.CostDataEnabled, "COST_DATA_ENABLED"},
		{c.Industry.ESISyncEnabled, "ESI_SYNC_ENABLED"}, {c.Industry.SkillsEnabled, "SKILLS_ENABLED"}} {
		rules = append(rules, rule{!f.on || c.Industry.Enabled, "INDUSTRY", f.name, "requires INDUSTRY__ENABLED=true: the data feeds the industry module"})
	}
	for _, f := range []struct {
		on   bool
		name string
	}{{c.Industry.ESISyncEnabled, "ESI_SYNC_ENABLED"}, {c.Industry.SkillsEnabled, "SKILLS_ENABLED"}} {
		rules = append(rules, rule{!f.on || c.Grants.Enabled, "INDUSTRY", f.name, "requires GRANTS__ENABLED=true: it is read from ESI with the player's consent"})
	}
	rules = append(rules,
		rule{!c.Colonies.Enabled || c.Grants.Enabled, "COLONIES", "ENABLED", "requires GRANTS__ENABLED=true: colonies are read from ESI with the player's consent"},
		rule{!c.Planning.Enabled || c.Industry.Enabled, "PLANNING", "ENABLED", "requires INDUSTRY__ENABLED=true: a goal is linked to an industry plan"},
		rule{!c.Planning.Enabled || c.Colonies.Enabled, "PLANNING", "ENABLED", "requires COLONIES__ENABLED=true: pickups are planned from colony forecasts"},
	)
	for _, r := range rules {
		if !r.ok {
			return invalid(key(r.sec, r.key), r.reason)
		}
	}
	if c.Web.Enabled {
		// The login cookie is set when the browser starts a sign-in and must come back with EVE's
		// redirect, so both happen on one origin; the API prefix stays free of it.
		if origin(c.Eve.RedirectURI) != origin(c.App.PublicBaseURL) {
			return invalid(key("WEB", "ENABLED"), "requires EVE__REDIRECT_URI on the same origin as APP__PUBLIC_BASE_URL")
		}
		path := c.Eve.RedirectURI.Path
		if path == "/app" || strings.HasPrefix(path, "/app/") {
			return invalid(key("EVE", "REDIRECT_URI"), "the path must not be /app or under /app/ when web is enabled")
		}
		if strings.HasPrefix(path, "/api/") {
			return invalid(key("EVE", "REDIRECT_URI"), "the path must not be under /api/ when web is enabled")
		}
	}
	if c.Redis.LeaseTTL > c.Workers.ReclaimIdle {
		// A lease that outlives the reclaim delay would turn every reclaim after a crash into a
		// bounce that still counts toward the redelivery limit.
		return invalid(key("REDIS", "LEASE_TTL_SECS"), "must not exceed WORKERS RECLAIM_IDLE_SECS")
	}
	return nil
}
