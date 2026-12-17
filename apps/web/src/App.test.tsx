import { render, screen, waitFor } from "@testing-library/react";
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
    script({ "/api/v1/me": [{ status: 200, body: me }] });
    render(<App path="/app/" />);
    expect(await screen.findByRole("heading", { name: /your workspace/i })).toBeInTheDocument();
    const items = screen.getAllByRole("listitem");
    expect(items).toHaveLength(2);
    expect(items[0]).toHaveTextContent("Main Pilot");
    expect(items[0]).toHaveTextContent(/primary/i);
    expect(items[1]).not.toHaveTextContent(/primary/i);
    expect(screen.getByText(/discord is not connected/i)).toBeInTheDocument();
    expect(document.body.textContent).not.toContain(me.csrf_token);
  });

  it("says when Discord is connected", async () => {
    script({ "/api/v1/me": [{ status: 200, body: { ...me, discord_connected: true } }] });
    render(<App path="/app/" />);
    expect(await screen.findByText(/discord is connected/i)).toBeInTheDocument();
  });

  it("signs out with the anti-forgery token and returns to the signed-out view", async () => {
    const f = script({
      "/api/v1/me": [{ status: 200, body: me }],
      "/api/v1/session/logout": [{ status: 204 }],
    });
    render(<App path="/app/" />);
    await userEvent.click(await screen.findByRole("button", { name: /sign out/i }));
    expect(await screen.findByRole("link", { name: /sign in with eve online/i })).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent(/signed out/i);
    const init = f.mock.calls[1]?.[1];
    expect((init?.headers as Record<string, string>)["X-CSRF-Token"]).toBe(me.csrf_token);
  });

  it("explains an expired session when sign-out finds it already ended", async () => {
    script({
      "/api/v1/me": [{ status: 200, body: me }],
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
});
