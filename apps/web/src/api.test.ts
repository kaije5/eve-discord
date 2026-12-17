import { afterEach, describe, expect, it, vi } from "vitest";
import { fetchDashboard, fetchMe, logout, signInUrl, type Me } from "./api";

const me: Me = {
  workspace: { id: "0".repeat(32), created_at_unix_ms: "1765000000000" },
  characters: [{ id: "2112625428", name: "Test Pilot", primary: true }],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

function reply(status: number, body?: unknown) {
  return new Response(body === undefined ? null : JSON.stringify(body), { status });
}

afterEach(() => vi.unstubAllGlobals());

describe("fetchMe", () => {
  it("returns the workspace for 200 and sends the cookie only to this origin", async () => {
    const f = vi.fn().mockResolvedValue(reply(200, me));
    vi.stubGlobal("fetch", f);
    expect(await fetchMe()).toEqual({ kind: "signed-in", me });
    expect(f).toHaveBeenCalledWith("/api/v1/me", expect.objectContaining({ credentials: "same-origin" }));
  });
  it("maps 401 to signed-out", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(401, { error: "unauthenticated" })));
    expect(await fetchMe()).toEqual({ kind: "signed-out" });
  });
  it("maps 503, other statuses and network failure to unavailable", async () => {
    for (const r of [reply(503, { error: "unavailable" }), reply(500), reply(200, { nope: 1 })]) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(r));
      expect(await fetchMe()).toEqual({ kind: "unavailable" });
    }
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("offline")));
    expect(await fetchMe()).toEqual({ kind: "unavailable" });
  });
});

describe("fetchDashboard", () => {
  const discord = {
    consent_at_unix_ms: "5",
    delivery: "needs_attention",
    delivery_reason: "blocked",
    active_alerts: 4,
  };
  it("returns the discord part, or null for a web-only workspace", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { discord })));
    expect(await fetchDashboard()).toEqual({ kind: "ok", dashboard: { discord } });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { discord: null })));
    expect(await fetchDashboard()).toEqual({ kind: "ok", dashboard: { discord: null } });
  });
  it("maps 401 to signed-out and every other failure to unavailable", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(401)));
    expect(await fetchDashboard()).toEqual({ kind: "signed-out" });
    for (const r of [reply(503), reply(200, { discord: { delivery: 3 } }), reply(200, {})]) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(r));
      expect(await fetchDashboard()).toEqual({ kind: "unavailable" });
    }
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("offline")));
    expect(await fetchDashboard()).toEqual({ kind: "unavailable" });
  });
});

describe("logout", () => {
  it("posts with the anti-forgery header and reports the outcome", async () => {
    const f = vi.fn().mockResolvedValue(reply(204));
    vi.stubGlobal("fetch", f);
    expect(await logout("tok")).toBe("done");
    const [url, init] = f.mock.calls[0] as [string, RequestInit];
    expect(url).toBe("/api/v1/session/logout");
    expect(init.method).toBe("POST");
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe("tok");
  });
  it("treats 401 as already ended and other failures as failed", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(401)));
    expect(await logout("t")).toBe("expired");
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(503)));
    expect(await logout("t")).toBe("failed");
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("offline")));
    expect(await logout("t")).toBe("failed");
  });
});

describe("signInUrl", () => {
  it("carries the current app path as the return target", () => {
    expect(signInUrl("/app/")).toBe("/api/v1/session/login?return=%2Fapp%2F");
  });
  it("sends no return target for paths outside the app", () => {
    expect(signInUrl("/elsewhere")).toBe("/api/v1/session/login");
  });
});
