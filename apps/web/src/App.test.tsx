import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type { Me } from "./api";
import { list as profitList, profitSettings } from "./fixtures/profit";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [
    { id: "1", name: "Main Pilot", primary: true },
    { id: "2", name: "Alt Pilot", primary: false },
  ],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

const quiet = { status: 200, body: { discord: null } };
const discordStatus = {
  consent_at_unix_ms: "1765000000000",
  delivery: "ok",
  delivery_reason: null,
  active_alerts: 2,
};

type Step = { status: number; body?: unknown };
function script(steps: Record<string, Step[]>) {
  const f = vi.fn(async (url: string, _init?: RequestInit) => {
    const next = steps[url]?.shift() ?? (url === "/api/v1/grants" || url === "/api/v1/stock" || url === "/api/v1/obligations" || url === "/api/v1/trips" || url === "/api/v1/finance" ? { status: 404 } : undefined);
    if (!next) throw new Error(`unexpected request ${url}`);
    return new Response(next.body === undefined ? null : JSON.stringify(next.body), { status: next.status });
  });
  vi.stubGlobal("fetch", f);
  return f;
}
afterEach(() => vi.unstubAllGlobals());

describe("App", () => {
  it("shows a loading status first", async () => {
    script({ "/api/v1/me": [{ status: 200, body: me }] });
    render(<App path="/app/" />);
    expect(await screen.findByRole("status")).toHaveTextContent(/checking/i);
  });

  it("offers EVE sign-in when signed out, as a link that returns to this page", async () => {
    script({ "/api/v1/me": [{ status: 401, body: { error: "unauthenticated" } }] });
    render(<App path="/app/" />);
    const link = await screen.findByRole("link", { name: /sign in with eve online/i });
    expect(link).toHaveAttribute("href", "/api/v1/session/login?return=%2Fapp%2F");
    expect(screen.queryByText(/discord/i)).toBeNull();
  });

  it("lists the characters of the signed-in workspace and marks the primary", async () => {
    script({ "/api/v1/me": [{ status: 200, body: me }], "/api/v1/dashboard": [quiet] });
    render(<App path="/app/settings" />);
    expect(await screen.findByRole("heading", { name: /^settings$/i })).toBeInTheDocument();
    expect(screen.getByRole("table", { name: /characters/i })).toBeInTheDocument();
    const rows = screen.getAllByRole("row").slice(1);
    expect(rows).toHaveLength(2);
    expect(rows[0]).toHaveTextContent("Main Pilot");
    expect(rows[0]).toHaveTextContent(/primary/i);
    expect(rows[1]).not.toHaveTextContent(/primary/i);
    expect(screen.getByText(/discord is not connected/i)).toBeInTheDocument();
    expect(document.body.textContent).not.toContain(me.csrf_token);
  });

  it("says when Discord is connected", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: { ...me, discord_connected: true } }],
      "/api/v1/dashboard": [{ status: 200, body: { discord: discordStatus } }],
    });
    render(<App path="/app/settings" />);
    expect(await screen.findByText(/discord is connected/i)).toBeInTheDocument();
    expect(await screen.findByText(/notifications are on since 2025-12-06/i)).toBeInTheDocument();
    expect(screen.getByText(/direct messages work/i)).toBeInTheDocument();
    expect(screen.getByText(/active alerts:/i)).toHaveTextContent(/active alerts: 2/i);
  });

  it("explains how to connect Discord when none is attached", async () => {
    script({ "/api/v1/me": [{ status: 200, body: me }], "/api/v1/dashboard": [quiet] });
    render(<App path="/app/settings" />);
    expect(await screen.findByText(/run \/eve-login in discord/i)).toBeInTheDocument();
    expect(screen.queryByText(/active alerts/i)).toBeNull();
  });

  it("says what to do when notifications are off or blocked, and never shows zero for an unknown count", async () => {
    const connected = { ...me, discord_connected: true };
    script({
      "/api/v1/me": [{ status: 200, body: connected }],
      "/api/v1/dashboard": [
        {
          status: 200,
          body: {
            discord: {
              consent_at_unix_ms: null,
              delivery: "needs_attention",
              delivery_reason: "blocked",
              active_alerts: null,
            },
          },
        },
      ],
    });
    render(<App path="/app/settings" />);
    expect(await screen.findByText(/notifications are off/i)).toBeInTheDocument();
    expect(screen.getByText(/run \/eve-test-notification/i)).toBeInTheDocument();
    expect(screen.getByText(/blocked the app or closed direct messages/i)).toBeInTheDocument();
    expect(screen.getByText(/active alerts:/i)).toHaveTextContent(/active alerts: unavailable/i);
  });

  it("keeps the workspace visible when the Discord details cannot be loaded", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: { ...me, discord_connected: true } }],
      "/api/v1/dashboard": [{ status: 503 }],
    });
    render(<App path="/app/settings" />);
    expect(await screen.findByText(/discord details are unavailable/i)).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /^settings$/i })).toBeInTheDocument();
  });

  it("returns to sign-in when the session ends while the dashboard loads", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [{ status: 401 }],
    });
    render(<App path="/app/settings" />);
    expect(await screen.findByRole("alert")).toHaveTextContent(/session ended/i);
  });

  it("signs out with the anti-forgery token and returns to the signed-out view", async () => {
    const f = script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/session/logout": [{ status: 204 }],
    });
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent(/signed out/i);
    const init = f.mock.calls.find(([url]) => url === "/api/v1/session/logout")?.[1];
    expect((init?.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
  });

  it("stays signed out when the dashboard answer arrives after a successful sign-out", async () => {
    let release: (r: Response) => void = () => {};
    const late = new Promise<Response>((resolve) => (release = resolve));
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, _init?: RequestInit) => {
        if (url === "/api/v1/me") return new Response(JSON.stringify(me), { status: 200 });
        if (url === "/api/v1/dashboard") return late;
        if (url === "/api/v1/session/logout") return new Response(null, { status: 204 });
        if (url === "/api/v1/grants") return new Response(null, { status: 404 });
        throw new Error(`unexpected request ${url}`);
      }),
    );
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
    release(new Response(JSON.stringify({ discord: null }), { status: 200 }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByRole("heading", { name: /^settings$/i })).toBeNull();
    expect(screen.getByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
  });

  it("explains an expired session when sign-out finds it already ended", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/session/logout": [{ status: 401 }],
    });
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/session ended/i);
    expect(screen.getByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
  });

  it("stays signed in and says so when sign-out fails", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/session/logout": [{ status: 503 }],
    });
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/could not sign out/i);
    expect(screen.getByRole("heading", { name: /^settings$/i })).toBeInTheDocument();
  });

  it("shows an unavailable state with a retry that works", async () => {
    script({
      "/api/v1/me": [
        { status: 503, body: { error: "unavailable" } },
        { status: 200, body: me },
      ],
      "/api/v1/dashboard": [quiet],
    });
    render(<App path="/app/settings" />);
    expect(await screen.findByRole("alert")).toHaveTextContent(/temporarily unavailable/i);
    await userEvent.click(screen.getByRole("button", { name: /try again/i }));
    await waitFor(() => expect(screen.getByRole("heading", { name: /^settings$/i })).toBeInTheDocument());
  });

  it("shows a not-found page for unknown app paths without calling the API", async () => {
    const f = script({});
    render(<App path="/app/nope" />);
    expect(await screen.findByRole("heading", { name: /page not found/i })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /back to start/i })).toHaveAttribute("href", "/app/");
    expect(f).not.toHaveBeenCalled();
  });

  it("has a skip link and one main landmark", async () => {
    script({ "/api/v1/me": [{ status: 401 }] });
    render(<App path="/app/settings" />);
    await screen.findByRole("link", { name: /sign in with eve online/i });
    expect(screen.getByRole("link", { name: /skip to content/i })).toHaveAttribute("href", "#main");
    expect(screen.getAllByRole("main")).toHaveLength(1);
  });

  describe("navigation", () => {
    const signedIn = () => script({ "/api/v1/me": [{ status: 200, body: me }], "/api/v1/dashboard": [quiet] });

    it("offers no navigation while signed out", async () => {
      script({ "/api/v1/me": [{ status: 401 }] });
      render(<App path="/app/settings" />);
      await screen.findByRole("link", { name: /sign in with eve online/i });
      expect(screen.queryByRole("navigation")).toBeNull();
      expect(screen.queryByRole("button", { name: /menu/i })).toBeNull();
    });

    it("renders the top menubar with Logistics submenu and Settings", async () => {
      signedIn();
      render(<App path="/app/settings" />);
      await screen.findByRole("heading", { name: /^settings$/i });
      const nav = screen.getByRole("navigation", { name: /^main$/i });
      const settingsLink = within(nav).getByRole("link", { name: "Settings" });
      expect(settingsLink).toHaveAttribute("aria-current", "page");
      const logisticsButton = within(nav).getByRole("button", { name: "Logistics" });
      expect(logisticsButton).toHaveAttribute("aria-expanded", "false");
      await userEvent.click(logisticsButton);
      expect(logisticsButton).toHaveAttribute("aria-expanded", "true");
      expect(within(nav).getByRole("link", { name: /stock/i })).toHaveAttribute("href", "/app/logistics/stock");
      expect(within(nav).getByRole("link", { name: /obligations/i })).toHaveAttribute("href", "/app/logistics/obligations");
      expect(within(nav).getByRole("link", { name: /trips/i })).toHaveAttribute("href", "/app/logistics/trips");
    });

    it("selects an active character in Settings and updates the top bar", async () => {
      signedIn();
      render(<App path="/app/settings" />);
      await screen.findByRole("heading", { name: /^settings$/i });
      await userEvent.click(screen.getByRole("button", { name: "Select Alt Pilot" }));
      expect(screen.getByRole("button", { name: "Select Main Pilot" })).toBeInTheDocument();
      expect(screen.getByTitle("Active character: Alt Pilot")).toBeInTheDocument();
    });

    it("navigates via Logistics -> Stock and shows a clear notice when a module is off", async () => {
      const meWithModules: Me = {
        ...me,
        modules: { grants: false, inventory: false, contracts: false, logistics: false },
      };
      const f = script({ "/api/v1/me": [{ status: 200, body: meWithModules }], "/api/v1/dashboard": [quiet] });
      render(<App path="/app/settings" />);
      await screen.findByRole("heading", { name: /^settings$/i });
      const nav = screen.getByRole("navigation", { name: /^main$/i });
      await userEvent.click(within(nav).getByRole("button", { name: "Logistics" }));
      await userEvent.click(within(nav).getByRole("link", { name: /stock/i }));
      expect(await screen.findByRole("heading", { name: /^stock$/i })).toBeInTheDocument();
      expect(screen.getByRole("status")).toHaveTextContent(/turned off on this server/i);
      // Because /api/v1/me reported inventory: false, no 404 fetch was made to /api/v1/stock.
      expect(f.mock.calls.some(([url]) => url === "/api/v1/stock")).toBe(false);
    });

    it("focuses the Logistics page heading while loading and keeps focus after data arrives", async () => {
      let releaseStock: (r: Response) => void = () => {};
      const pendingStock = new Promise<Response>((resolve) => (releaseStock = resolve));
      const meWithStock: Me = {
        ...me,
        modules: { grants: false, inventory: true, contracts: true, logistics: true },
      };
      vi.stubGlobal(
        "fetch",
        vi.fn(async (url: string) => {
          if (url === "/api/v1/me") return new Response(JSON.stringify(meWithStock), { status: 200 });
          if (url === "/api/v1/dashboard") return new Response(JSON.stringify({ discord: null }), { status: 200 });
          if (url === "/api/v1/stock") return pendingStock;
          throw new Error(`unexpected request ${url}`);
        }),
      );

      render(<App path="/app/settings" />);
      await screen.findByRole("heading", { name: /^settings$/i });
      const nav = screen.getByRole("navigation", { name: /^main$/i });
      await userEvent.click(within(nav).getByRole("button", { name: "Logistics" }));
      await userEvent.click(within(nav).getByRole("link", { name: /stock/i }));

      const heading = await screen.findByRole("heading", { name: /^stock$/i });
      expect(screen.getByRole("status")).toHaveTextContent(/loading stock/i);
      expect(heading).toHaveFocus();

      releaseStock(
        new Response(
          JSON.stringify({
            lines: [],
            snapshots: [],
            manual: [],
            floors: [],
            reservations_enabled: false,
          }),
          { status: 200 },
        ),
      );
      expect(await screen.findByText(/no stock yet/i)).toBeInTheDocument();
      expect(screen.getByRole("heading", { name: /^stock$/i })).toHaveFocus();
    });

    it("opens and closes the menu sheet with the button and Escape, returning focus", async () => {
      signedIn();
      render(<App path="/app/settings" />);
      const button = await screen.findByRole("button", { name: /menu/i });
      expect(button).toHaveAttribute("aria-expanded", "false");
      await userEvent.click(button);
      expect(button).toHaveAttribute("aria-expanded", "true");
      await userEvent.keyboard("{Escape}");
      expect(button).toHaveAttribute("aria-expanded", "false");
      expect(button).toHaveFocus();
    });

    it("closes the menu when a destination is chosen", async () => {
      signedIn();
      render(<App path="/app/settings" />);
      const button = await screen.findByRole("button", { name: /menu/i });
      await userEvent.click(button);
      const mobileNav = screen.getByRole("navigation", { name: /main navigation/i });
      await userEvent.click(within(mobileNav).getByRole("link", { name: "Settings" }));
      expect(button).toHaveAttribute("aria-expanded", "false");
    });
  });
});

const grantsBody = {
  offers: [{ id: "assets", scopes: ["esi-assets.read_assets.v1"] }],
  grants: [
    {
      id: "0123456789abcdef0123456789abcdef",
      character_id: "1",
      scopes: ["esi-assets.read_assets.v1"],
      features: ["assets"],
      status: "active",
      sources: [
        { source: "assets", last_complete_at_unix_ms: null, next_eligible_at_unix_ms: null, state: "ok" },
      ],
    },
  ],
};
const grantsId = grantsBody.grants[0]!.id;

function signedInWithGrants(grants: Step, extra: Record<string, Step[]> = {}) {
  return script({
    "/api/v1/me": [{ status: 200, body: me }],
    "/api/v1/dashboard": [quiet],
    "/api/v1/grants": [grants],
    ...extra,
  });
}

describe("EVE permissions panel", () => {
  it("lists_grants_and_sync_state", async () => {
    signedInWithGrants({ status: 200, body: { offers: [], grants: [
      { ...grantsBody.grants[0]!, sources: [{ source: "assets", last_complete_at_unix_ms: "1765000000000", next_eligible_at_unix_ms: null, state: "stale" }] },
    ] } });
    render(<App path="/app/settings" />);
    const panel = await screen.findByRole("region", { name: /eve permissions/i });
    expect(panel).toHaveTextContent("Main Pilot");
    expect(panel).toHaveTextContent("esi-assets.read_assets.v1");
    expect(panel).toHaveTextContent(/assets/i);
    expect(panel).toHaveTextContent(/out of date/i);
    expect(panel).toHaveTextContent(/last complete 2025-12-06/i);
  });

  it("shows not synced yet for a source that never finished", async () => {
    signedInWithGrants({ status: 200, body: { offers: [], grants: grantsBody.grants } });
    render(<App path="/app/settings" />);
    expect(await screen.findByText(/not synced yet/i)).toBeInTheDocument();
  });

  it("empty_state_explains_no_permissions_granted", async () => {
    signedInWithGrants({ status: 200, body: { offers: [], grants: [] } });
    render(<App path="/app/settings" />);
    const panel = await screen.findByRole("region", { name: /eve permissions/i });
    expect(panel).toHaveTextContent(/no permissions have been granted/i);
    expect(panel).toHaveTextContent(/signing in never gives this app access to your game data/i);
  });

  it("connect_hidden_when_no_offers", async () => {
    signedInWithGrants({ status: 200, body: { offers: [], grants: [] } });
    render(<App path="/app/settings" />);
    await screen.findByRole("region", { name: /eve permissions/i });
    expect(screen.queryByRole("button", { name: /connect/i })).toBeNull();
  });

  it("offers_connect_for_a_feature_and_sends_the_csrf_header", async () => {
    const f = signedInWithGrants({ status: 200, body: { offers: grantsBody.offers, grants: [] } });
    f.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === "/api/v1/me") return new Response(JSON.stringify(me), { status: 200 });
      if (url === "/api/v1/dashboard") return new Response(JSON.stringify({ discord: null }), { status: 200 });
      if (url === "/api/v1/grants" && init?.method === "POST") {
        return new Response(JSON.stringify({ authorize_url: "https://login.eveonline.com/v2/oauth/authorize?x=1" }), { status: 200 });
      }
      return new Response(JSON.stringify({ offers: grantsBody.offers, grants: [] }), { status: 200 });
    });
    const assign = vi.fn();
    vi.stubGlobal("location", { ...window.location, assign });
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /connect assets for alt pilot/i }));
    const post = f.mock.calls.find(([, init]) => init?.method === "POST");
    expect((post?.[1]?.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
    expect(JSON.parse(String(post?.[1]?.body))).toEqual({ character_id: "2", features: ["assets"] });
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://login.eveonline.com/v2/oauth/authorize?x=1"));
  });

  it("connecting_a_second_feature_keeps_the_first", async () => {
    const offers = [...grantsBody.offers, { id: "wallet", scopes: ["esi-wallet.read_character_wallet.v1"] }];
    const f = signedInWithGrants({ status: 200, body: { offers, grants: grantsBody.grants } });
    f.mockImplementation(async (url: string, init?: RequestInit) => {
      if (url === "/api/v1/me") return new Response(JSON.stringify(me), { status: 200 });
      if (url === "/api/v1/dashboard") return new Response(JSON.stringify({ discord: null }), { status: 200 });
      if (url === "/api/v1/grants" && init?.method === "POST") {
        return new Response(JSON.stringify({ authorize_url: "https://login.eveonline.com/v2/oauth/authorize?x=2" }), { status: 200 });
      }
      return new Response(JSON.stringify({ offers, grants: grantsBody.grants }), { status: 200 });
    });
    vi.stubGlobal("location", { ...window.location, assign: vi.fn() });
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /connect wallet for main pilot/i }));
    const post = f.mock.calls.find(([, init]) => init?.method === "POST");
    expect(JSON.parse(String(post?.[1]?.body))).toEqual({ character_id: "1", features: ["assets", "wallet"] });
  });

  it("disconnect_confirms_then_calls_api_with_csrf", async () => {
    const f = signedInWithGrants(
      { status: 200, body: { offers: [], grants: grantsBody.grants } },
      { [`/api/v1/grants/${grantsId}`]: [{ status: 204 }] },
    );
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /^disconnect main pilot/i }));
    // Nothing is sent until the user confirms.
    expect(f.mock.calls.some(([, init]) => init?.method === "DELETE")).toBe(false);
    expect(screen.getByText(/deletes the stored permission/i)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /yes, disconnect/i }));
    await waitFor(() => expect(f.mock.calls.some(([, init]) => init?.method === "DELETE")).toBe(true));
    const del = f.mock.calls.find(([, init]) => init?.method === "DELETE");
    expect(del?.[0]).toBe(`/api/v1/grants/${grantsId}`);
    expect((del?.[1]?.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
    await waitFor(() => expect(screen.queryByRole("button", { name: /^disconnect main pilot/i })).toBeNull());
  });

  it("cancelling_the_confirmation_sends_nothing", async () => {
    const f = signedInWithGrants({ status: 200, body: { offers: [], grants: grantsBody.grants } });
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /^disconnect main pilot/i }));
    await userEvent.click(screen.getByRole("button", { name: /cancel/i }));
    expect(f.mock.calls.some(([, init]) => init?.method === "DELETE")).toBe(false);
    expect(screen.getByRole("button", { name: /^disconnect main pilot/i })).toBeInTheDocument();
  });

  it("error_shows_actionable_message_without_internals", async () => {
    signedInWithGrants(
      { status: 200, body: { offers: [], grants: grantsBody.grants } },
      { [`/api/v1/grants/${grantsId}`]: [{ status: 500, body: { error: "boom: SqliteError at /srv/x" } }] },
    );
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /^disconnect main pilot/i }));
    await userEvent.click(screen.getByRole("button", { name: /yes, disconnect/i }));
    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/could not disconnect/i);
    expect(alert).toHaveTextContent(/try again/i);
    expect(document.body.textContent).not.toMatch(/sqlite|boom|\/srv/i);
    // The confirmation stays open, so the user can try again.
    expect(screen.getByRole("button", { name: /yes, disconnect/i })).toBeInTheDocument();
  });

  it("a_load_failure_is_explained_and_keeps_the_workspace", async () => {
    signedInWithGrants({ status: 503 });
    render(<App path="/app/settings" />);
    expect(await screen.findByText(/permissions are unavailable right now/i)).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /^settings$/i })).toBeInTheDocument();
  });

  it("reconnect_is_offered_when_a_grant_needs_it", async () => {
    signedInWithGrants({ status: 200, body: { offers: [], grants: [{ ...grantsBody.grants[0]!, status: "needs_reauth" }] } });
    render(<App path="/app/settings" />);
    expect(await screen.findByText(/reconnect main pilot to keep syncing/i)).toBeInTheDocument();
  });

  it("the_panel_is_absent_when_grants_are_off", async () => {
    script({ "/api/v1/me": [{ status: 200, body: me }], "/api/v1/dashboard": [quiet] });
    render(<App path="/app/settings" />);
    await screen.findByRole("heading", { name: /^settings$/i });
    await waitFor(() => expect(screen.queryByText(/loading permissions/i)).toBeNull());
    expect(screen.queryByRole("region", { name: /eve permissions/i })).toBeNull();
  });

  it("stale_grants_load_after_sign_out_is_ignored", async () => {
    let release: (r: Response) => void = () => {};
    const late = new Promise<Response>((resolve) => (release = resolve));
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, _init?: RequestInit) => {
        if (url === "/api/v1/me") return new Response(JSON.stringify(me), { status: 200 });
        if (url === "/api/v1/dashboard") return new Response(JSON.stringify({ discord: null }), { status: 200 });
        if (url === "/api/v1/grants") return late;
        if (url === "/api/v1/session/logout") return new Response(null, { status: 204 });
        throw new Error(`unexpected request ${url}`);
      }),
    );
    render(<App path="/app/settings" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
    release(new Response(JSON.stringify(grantsBody), { status: 200 }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByRole("region", { name: /eve permissions/i })).toBeNull();
    expect(screen.queryByText(/main pilot/i)).toBeNull();
  });
});

describe("Today and settings routes", () => {
  const todayBody = { items: [], snoozed: [], sources: [] };
  const grantsBody = {
    offers: [{ id: "assets", label: "Assets", scopes: ["esi-assets.read_assets.v1"] }],
    grants: [],
  };

  it("opens Today at the app root and links it from the top bar", async () => {
    script({ "/api/v1/me": [{ status: 200, body: me }], "/api/v1/dashboard": [quiet], "/api/v1/today": [{ status: 200, body: todayBody }] });
    render(<App path="/app/" />);
    expect(await screen.findByRole("heading", { name: /^today$/i })).toBeInTheDocument();
    const nav = screen.getByRole("navigation", { name: /^main$/i });
    expect(within(nav).getByRole("link", { name: "Today" })).toHaveAttribute("aria-current", "page");
    await userEvent.click(within(nav).getByRole("button", { name: "Production" }));
    expect(within(nav).getByRole("link", { name: /industry/i })).toHaveAttribute("href", "/app/industry");
    expect(within(nav).getByRole("link", { name: /colonies/i })).toHaveAttribute("href", "/app/colonies");
    expect(within(nav).getByRole("link", { name: /planning/i })).toHaveAttribute("href", "/app/planning");
  });

  it("opens the build planner from its route and links it under Production", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/planning/trees": [{ status: 200, body: { trees: [] } }],
    });
    render(<App path="/app/planning/build" />);
    expect(await screen.findByRole("heading", { level: 1, name: "Build planner" })).toBeInTheDocument();
    expect(await screen.findByText("No build trees yet.")).toBeInTheDocument();
    const nav = screen.getByRole("navigation", { name: /^main$/i });
    await userEvent.click(within(nav).getByRole("button", { name: "Production" }));
    expect(within(nav).getByRole("link", { name: /build planner/i })).toHaveAttribute("href", "/app/planning/build");
  });

  it("opens the profit finder from its route, links it under Production and links it from Planning", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/planning/profit": [{ status: 200, body: profitList({ ranked: [], unranked: [], dismissed: [] }) }],
      "/api/v1/planning/profit/settings": [{ status: 200, body: profitSettings({ watchlist: [], hidden: [] }) }],
    });
    render(<App path="/app/planning/profit" />);
    expect(await screen.findByRole("heading", { level: 1, name: "Profit finder" })).toBeInTheDocument();
    expect(await screen.findByText(/No blueprints have been read yet/)).toBeInTheDocument();
    const nav = screen.getByRole("navigation", { name: /^main$/i });
    await userEvent.click(within(nav).getByRole("button", { name: "Production" }));
    expect(within(nav).getByRole("link", { name: /profit finder/i })).toHaveAttribute("href", "/app/planning/profit");
  });

  it("fills in the build planner form from the profit finder's link and creates nothing", async () => {
    const f = script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/planning/trees": [{ status: 200, body: { trees: [] } }],
      "/api/v1/planning/names?types=5000": [{ status: 200, body: { types: { "5000": "Synthetic Hull" }, stations: {}, regions: {} } }],
    });
    render(<App path="/app/planning/build?product=5000&units=100" />);
    expect(await screen.findByRole("heading", { level: 1, name: "Build planner" })).toBeInTheDocument();
    expect(await screen.findByText(/Filled in from the profit finder/)).toBeInTheDocument();
    expect(await screen.findByRole("combobox", { name: "Item" })).toHaveValue("Synthetic Hull");
    expect(screen.getByLabelText("Units")).toHaveValue("100");
    expect(f.mock.calls.filter(([, init]) => (init?.method ?? "GET") !== "GET")).toHaveLength(0);
  });

  it("adds the Build planner category to settings, and drops it when planning is off", async () => {
    const settingsBody = { hubs: ["60003760"], valuation_hub: "60003760", hauling_rate: null, facility_profile: null, facility_profiles: [] };
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/planning/settings": [{ status: 200, body: settingsBody }],
    });
    const on = render(<App path="/app/settings" />);
    expect(await screen.findByRole("heading", { level: 2, name: "Build planner" })).toBeInTheDocument();
    on.unmount();
    const off = { ...me, modules: { grants: true, inventory: true, contracts: true, logistics: true, planning: false } };
    script({ "/api/v1/me": [{ status: 200, body: off }], "/api/v1/dashboard": [quiet] });
    render(<App path="/app/settings" />);
    await screen.findByRole("heading", { name: /^settings$/i });
    expect(screen.queryByRole("heading", { name: "Build planner" })).toBeNull();
  });

  it("opens the Industry page from its route", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/industry": [{ status: 200, body: { plans_enabled: true, blueprints: [], plans: [] } }],
    });
    render(<App path="/app/industry" />);
    expect(await screen.findByRole("heading", { name: /^industry$/i })).toBeInTheDocument();
    expect(await screen.findByText("No production plans yet.")).toBeInTheDocument();
  });

  it("groups settings by category and gives every option an information bubble", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/grants": [{ status: 200, body: grantsBody }],
    });
    render(<App path="/app/settings" />);
    await screen.findByRole("heading", { name: /^settings$/i });
    for (const name of ["Account", "EVE access", "Notifications"]) {
      expect(await screen.findByRole("heading", { level: 2, name })).toBeInTheDocument();
    }
    expect(screen.queryByRole("heading", { name: "Industry" })).toBeNull();
    const main = screen.getByRole("main");
    const connects = await within(main).findAllByRole("button", { name: /^Connect / });
    // every Connect action carries its own bubble
    expect(within(main).getAllByRole("button", { name: /^About connecting / })).toHaveLength(connects.length);
    const signOut = within(main).getByRole("button", { name: "Sign out" });
    expect(within(main).getByRole("button", { name: "About active character" })).toBeInTheDocument();
    expect(within(main).getByRole("button", { name: "About signing out" })).toBeInTheDocument();
    expect(signOut).toBeInTheDocument();
    await userEvent.click(within(main).getByRole("button", { name: "About signing out" }));
    expect(within(main).getByRole("note")).toHaveTextContent(/ends this session/i);
  });
});
