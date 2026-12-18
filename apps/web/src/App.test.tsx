import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "./App";
import type { Me } from "./api";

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
    const next = steps[url]?.shift();
    if (!next) throw new Error(`unexpected request ${url}`);
    return new Response(next.body === undefined ? null : JSON.stringify(next.body), { status: next.status });
  });
  vi.stubGlobal("fetch", f);
  return f;
}
afterEach(() => vi.unstubAllGlobals());

describe("App", () => {
  it("shows a loading status first", () => {
    script({ "/api/v1/me": [{ status: 200, body: me }] });
    render(<App path="/app/" />);
    expect(screen.getByRole("status")).toHaveTextContent(/checking/i);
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
    render(<App path="/app/" />);
    expect(await screen.findByRole("heading", { name: /your workspace/i })).toBeInTheDocument();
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
    render(<App path="/app/" />);
    expect(await screen.findByText(/discord is connected/i)).toBeInTheDocument();
    expect(await screen.findByText(/notifications are on since 2025-12-06/i)).toBeInTheDocument();
    expect(screen.getByText(/direct messages work/i)).toBeInTheDocument();
    expect(screen.getByText(/active alerts:/i)).toHaveTextContent(/active alerts: 2/i);
  });

  it("explains how to connect Discord when none is attached", async () => {
    script({ "/api/v1/me": [{ status: 200, body: me }], "/api/v1/dashboard": [quiet] });
    render(<App path="/app/" />);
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
    render(<App path="/app/" />);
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
    render(<App path="/app/" />);
    expect(await screen.findByText(/discord details are unavailable/i)).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: /your workspace/i })).toBeInTheDocument();
  });

  it("returns to sign-in when the session ends while the dashboard loads", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [{ status: 401 }],
    });
    render(<App path="/app/" />);
    expect(await screen.findByRole("alert")).toHaveTextContent(/session ended/i);
  });

  it("signs out with the anti-forgery token and returns to the signed-out view", async () => {
    const f = script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/session/logout": [{ status: 204 }],
    });
    render(<App path="/app/" />);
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
        throw new Error(`unexpected request ${url}`);
      }),
    );
    render(<App path="/app/" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
    release(new Response(JSON.stringify({ discord: null }), { status: 200 }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByRole("heading", { name: /your workspace/i })).toBeNull();
    expect(screen.getByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
  });

  it("explains an expired session when sign-out finds it already ended", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/dashboard": [quiet],
      "/api/v1/session/logout": [{ status: 401 }],
    });
    render(<App path="/app/" />);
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
    render(<App path="/app/" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/could not sign out/i);
    expect(screen.getByRole("heading", { name: /your workspace/i })).toBeInTheDocument();
  });

  it("shows an unavailable state with a retry that works", async () => {
    script({
      "/api/v1/me": [
        { status: 503, body: { error: "unavailable" } },
        { status: 200, body: me },
      ],
      "/api/v1/dashboard": [quiet],
    });
    render(<App path="/app/" />);
    expect(await screen.findByRole("alert")).toHaveTextContent(/temporarily unavailable/i);
    await userEvent.click(screen.getByRole("button", { name: /try again/i }));
    await waitFor(() => expect(screen.getByRole("heading", { name: /your workspace/i })).toBeInTheDocument());
  });

  it("shows a not-found page for unknown app paths without calling the API", () => {
    const f = script({});
    render(<App path="/app/nope" />);
    expect(screen.getByRole("heading", { name: /page not found/i })).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /back to start/i })).toHaveAttribute("href", "/app/");
    expect(f).not.toHaveBeenCalled();
  });

  it("has a skip link and one main landmark", async () => {
    script({ "/api/v1/me": [{ status: 401 }] });
    render(<App path="/app/" />);
    await screen.findByRole("link", { name: /sign in with eve online/i });
    expect(screen.getByRole("link", { name: /skip to content/i })).toHaveAttribute("href", "#main");
    expect(screen.getAllByRole("main")).toHaveLength(1);
  });

  describe("navigation", () => {
    const signedIn = () => script({ "/api/v1/me": [{ status: 200, body: me }], "/api/v1/dashboard": [quiet] });

    it("offers no navigation while signed out", async () => {
      script({ "/api/v1/me": [{ status: 401 }] });
      render(<App path="/app/" />);
      await screen.findByRole("link", { name: /sign in with eve online/i });
      expect(screen.queryByRole("navigation")).toBeNull();
      expect(screen.queryByRole("button", { name: /menu/i })).toBeNull();
    });

    it("lists only the module that exists and marks the current page", async () => {
      signedIn();
      render(<App path="/app/" />);
      await screen.findByRole("heading", { name: /your workspace/i });
      const nav = screen.getByRole("navigation", { name: /main/i });
      const links = within(nav).getAllByRole("link");
      expect(links).toHaveLength(1);
      expect(links[0]).toHaveAccessibleName("Overview");
      expect(links[0]).toHaveAttribute("aria-current", "page");
    });

    it("opens and closes the menu sheet with the button and Escape, returning focus", async () => {
      signedIn();
      render(<App path="/app/" />);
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
      render(<App path="/app/" />);
      const button = await screen.findByRole("button", { name: /menu/i });
      await userEvent.click(button);
      // jsdom cannot navigate; the click handler still runs.
      const nav = screen.getByRole("navigation", { name: /main/i });
      nav.addEventListener("click", (e) => e.preventDefault());
      await userEvent.click(within(nav).getByRole("link"));
      expect(button).toHaveAttribute("aria-expanded", "false");
    });
  });
});
