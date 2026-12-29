package app_test

// Live smoke tests. They talk to the real EVE SSO and the real Discord API, so they never run
// unless EVE_COMPANION_LIVE=1 is set on purpose, and CI never sets it. They use a dedicated test
// Discord application and a test guild given through the environment, never production
// credentials, and they change nothing but that test guild's slash commands.
//
//	EVE_COMPANION_LIVE=1
//	EVE_COMPANION_LIVE_DISCORD_APPLICATION_ID  the test application
//	EVE_COMPANION_LIVE_DISCORD_BOT_TOKEN       its bot token
//	EVE_COMPANION_LIVE_DISCORD_GUILD_ID        a test guild the application is in
//
// Run: EVE_COMPANION_LIVE=1 go test -count=1 ./internal/app -run Live

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	accdiscord "github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/discord"
	"github.com/kaije5/eve-discord/backend/internal/platform/discord"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
)

func liveOnly(t *testing.T) {
	t.Helper()
	if os.Getenv("EVE_COMPANION_LIVE") != "1" {
		t.Skip("live test: set EVE_COMPANION_LIVE=1 to run it against the real services")
	}
	if os.Getenv("CI") != "" {
		t.Fatal("live tests must never run in CI")
	}
}

// The real EVE SSO publishes the endpoints the sign-in uses; the authorization URL built from them
// carries PKCE and the state and holds no secret. Nothing is sent to EVE but a metadata request.
func TestLiveEveSSOPublishesTheEndpointsTheSignInUses(t *testing.T) {
	liveOnly(t)
	base, _ := url.Parse("https://login.eveonline.com")
	c, err := sso.New(sso.Config{BaseURL: base, ClientID: "live-smoke-test", ClientSecret: secret.New("unused"),
		RedirectURI: "https://localhost/auth/callback", UserAgent: "eve-companion-live-smoke-test", Timeout: 15 * time.Second}, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := c.AuthorizeURL(ctx, "state-live", "challenge-live")
	if err != nil {
		t.Fatalf("authorize url: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Host, "eveonline.com") || u.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("unexpected authorization URL %q", got)
	}
}

// The five account commands are accepted by Discord for the test guild.
func TestLiveDiscordAcceptsTheAccountCommandsInTheTestGuild(t *testing.T) {
	liveOnly(t)
	appID, token, guild := os.Getenv("EVE_COMPANION_LIVE_DISCORD_APPLICATION_ID"), os.Getenv("EVE_COMPANION_LIVE_DISCORD_BOT_TOKEN"), os.Getenv("EVE_COMPANION_LIVE_DISCORD_GUILD_ID")
	if appID == "" || token == "" || guild == "" {
		t.Skip("set the EVE_COMPANION_LIVE_DISCORD_* variables of a dedicated test application and guild")
	}
	base, _ := url.Parse("https://discord.com/api/v10")
	c, err := discord.NewClient(discord.Config{BaseURL: base, Token: secret.New(token),
		UserAgent: "DiscordBot (https://github.com/kaije5/eve-discord, live-smoke-test)", Timeout: 20 * time.Second}, clock.System{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.RegisterCommands(ctx, appID, guild, accdiscord.Commands(true)); err != nil {
		if strings.Contains(err.Error(), token) {
			t.Fatal("the error leaks the bot token")
		}
		t.Fatalf("register commands: %v", err)
	}
}
