import { afterEach, describe, expect, it, vi } from "vitest";
import {
  addFinanceLot,
  addFinanceSale,
  addFinanceTransfer,
  classifyFinanceRecord,
  deleteFinanceRecord,
  disconnectGrant,
  fetchDashboard,
  fetchFinance,
  fetchGrants,
  fetchMe,
  fetchObligations,
  logout,
  setFinanceSaleFees,
  signInUrl,
  startGrant,
  type Me,
} from "./api";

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

describe("grants api", () => {
  const body = {
    offers: [{ id: "assets", scopes: ["esi-assets.read_assets.v1"] }],
    grants: [
      {
        id: "a".repeat(32),
        character_id: "1",
        scopes: ["esi-assets.read_assets.v1"],
        features: ["assets"],
        status: "active",
        sources: [{ source: "assets", last_complete_at_unix_ms: null, next_eligible_at_unix_ms: null, state: "ok" }],
      },
    ],
  };

  it("fetchGrants reads the response and maps statuses", async () => {
    const f = vi.fn().mockResolvedValue(reply(200, body));
    vi.stubGlobal("fetch", f);
    expect(await fetchGrants()).toEqual({ kind: "ok", grants: body });
    expect(f).toHaveBeenCalledWith("/api/v1/grants", expect.objectContaining({ credentials: "same-origin" }));
    for (const [status, kind] of [[404, "off"], [401, "signed-out"], [503, "unavailable"], [500, "unavailable"]] as const) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(status)));
      expect(await fetchGrants()).toEqual({ kind });
    }
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { offers: 1 })));
    expect(await fetchGrants()).toEqual({ kind: "unavailable" });
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("offline")));
    expect(await fetchGrants()).toEqual({ kind: "unavailable" });
  });

  it("disconnectGrant sends DELETE with the anti-forgery token", async () => {
    const f = vi.fn().mockResolvedValue(reply(204));
    vi.stubGlobal("fetch", f);
    expect(await disconnectGrant("a".repeat(32), "tok")).toBe("done");
    expect(f).toHaveBeenCalledWith(
      `/api/v1/grants/${"a".repeat(32)}`,
      expect.objectContaining({ method: "DELETE", headers: { "X-CSRF-Token": "tok" } }),
    );
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(404, { error: "not_found" })));
    expect(await disconnectGrant("a".repeat(32), "tok")).toBe("done");
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(401)));
    expect(await disconnectGrant("a".repeat(32), "tok")).toBe("expired");
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(500)));
    expect(await disconnectGrant("a".repeat(32), "tok")).toBe("failed");
  });

  it("disconnectGrant encodes the id so it cannot change the path", async () => {
    const f = vi.fn().mockResolvedValue(reply(204));
    vi.stubGlobal("fetch", f);
    await disconnectGrant("../me", "tok");
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/grants/..%2Fme");
  });

  it("startGrant posts JSON with the token and returns the EVE address", async () => {
    const f = vi.fn().mockResolvedValue(reply(200, { authorize_url: "https://login.eveonline.com/v2/oauth/authorize" }));
    vi.stubGlobal("fetch", f);
    expect(await startGrant("2", ["assets"], "tok")).toEqual({ kind: "ok", url: "https://login.eveonline.com/v2/oauth/authorize" });
    const init = f.mock.calls[0]?.[1] as RequestInit;
    expect(init.method).toBe("POST");
    expect(init.headers).toEqual({ "Content-Type": "application/json", "X-CSRF-Token": "tok" });
    expect(JSON.parse(String(init.body))).toEqual({ character_id: "2", features: ["assets"] });
  });

  it("startGrant refuses a non-https address and shows only the fixed server message", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { authorize_url: "javascript:alert(1)" })));
    expect(await startGrant("2", ["assets"], "tok")).toEqual({ kind: "failed" });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(400, { error: "rejected", message: "Confirm this character first." })));
    expect(await startGrant("2", ["assets"], "tok")).toEqual({ kind: "rejected", message: "Confirm this character first." });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(401)));
    expect(await startGrant("2", ["assets"], "tok")).toEqual({ kind: "expired" });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(500)));
    expect(await startGrant("2", ["assets"], "tok")).toEqual({ kind: "failed" });
  });
});

describe("fetchObligations", () => {
  afterEach(() => vi.unstubAllGlobals());
  const reply = (status: number, body?: unknown) =>
    vi.stubGlobal("fetch", vi.fn(async () => new Response(body === undefined ? null : JSON.stringify(body), { status })));

  it("maps 404 to off and 401 to signed-out", async () => {
    reply(404);
    expect(await fetchObligations()).toEqual({ kind: "off" });
    reply(401);
    expect(await fetchObligations()).toEqual({ kind: "signed-out" });
  });

  it.each([
    { stock: [null] },
    { stock: [{ type_id: 34, type_name: {}, needed: 10, available: null }] },
    { start: { id: "1", label: {} } },
    { end: { id: {}, label: null } },
  ])("rejects malformed obligation details %j", async (malformed) => {
    const obligation = {
      id: "x", origin: "manual", kind: "courier", role: null, phase: "open", title: "Test",
      start: null, end: null, isk_in: "0", isk_out: "0", collateral: "0",
      volume_micro_m3: "1", deadline_at_unix_ms: null, items_state: "sealed", items: [],
      appraisal: null, stock: [], evidence_conflict: false, vanished: false,
      reconciliation: "not_required", version: 1,
    };
    const body = { sources: [], imports_enabled: true, reminders_enabled: true, committed_volume_micro_m3: "0" };
    reply(200, { ...body, obligations: [obligation] });
    expect((await fetchObligations()).kind).toBe("ok");
    reply(200, { ...body, obligations: [{ ...obligation, ...malformed }] });
    expect(await fetchObligations()).toEqual({ kind: "unavailable" });
  });

  it("refuses an unknown phase and a missing field", async () => {
    const base = { obligations: [], sources: [], imports_enabled: true, reminders_enabled: true, committed_volume_micro_m3: "0" };
    reply(200, { ...base, committed_volume_micro_m3: 0 });
    expect(await fetchObligations()).toEqual({ kind: "unavailable" });
    reply(200, { ...base, obligations: [{ id: "x", phase: "mystery" }] });
    expect(await fetchObligations()).toEqual({ kind: "unavailable" });
    reply(200, base);
    expect((await fetchObligations()).kind).toBe("ok");
  });
});

describe("finance api", () => {
  const validSale = {
    id: "a".repeat(32),
    origin: "wallet",
    type_id: 34,
    quantity: "40",
    unit_price: "800",
    gross: "32000",
    fees: "1000",
    basis: "20000",
    unknown_quantity: "0",
    status: "realized",
    reason: null,
    profit: "11000",
    category: "gas",
    character_id: "1",
    sold_at_unix_ms: "1700000000000",
    version: 3,
  };
  const baseOverview = {
    sales: [validSale],
    lots: [
      {
        id: "b".repeat(32),
        origin: "manual",
        type_id: 34,
        quantity: "100",
        remaining: "60",
        unit_cost: "500",
        fees: "0",
        category: "unclassified",
        character_id: null,
        acquired_at_unix_ms: "1700000000000",
        version: 1,
      },
    ],
    transfers: [
      {
        id: "c".repeat(32),
        kind: "isk",
        from_character: "1",
        to_character: "2",
        type_id: null,
        quantity: null,
        amount: "50000",
        moved_at_unix_ms: "1700000000000",
      },
    ],
    sources: [
      {
        character_id: "1",
        committed_at_unix_ms: "1700000000000",
        observed_at_unix_ms: "1700000000000",
        skipped_invalid: 0,
        skipped_other: 2,
      },
    ],
    realized_total: "11000",
    unresolved_gross: "0",
    unresolved_sales: 0,
    unsold_cost: "30000",
    unsold_cost_unknown_quantity: "0",
    imports_enabled: true,
  };

  it("fetchFinance reads a valid overview and maps 404/401/5xx/network", async () => {
    const f = vi.fn().mockResolvedValue(reply(200, baseOverview));
    vi.stubGlobal("fetch", f);
    expect(await fetchFinance()).toEqual({ kind: "ok", finance: baseOverview });
    expect(f).toHaveBeenCalledWith("/api/v1/finance", expect.objectContaining({ credentials: "same-origin" }));
    for (const [status, kind] of [
      [404, "off"],
      [401, "signed-out"],
      [503, "unavailable"],
      [500, "unavailable"],
    ] as const) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(status)));
      expect(await fetchFinance()).toEqual({ kind });
    }
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new TypeError("offline")));
    expect(await fetchFinance()).toEqual({ kind: "unavailable" });
  });

  it("fetchFinance rejects malformed or inconsistent sale states", async () => {
    const cases = [
      { ...baseOverview, realized_total: 11000 },
      { ...baseOverview, sales: [{ ...validSale, status: "unresolved", reason: "basis_unknown", profit: "100" }] },
      { ...baseOverview, sales: [{ ...validSale, status: "realized", profit: null }] },
      { ...baseOverview, sales: [{ ...validSale, category: "mining" }] },
      { ...baseOverview, sales: [{ ...validSale, status: "unresolved", reason: "mystery", profit: null }] },
    ];
    for (const bad of cases) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, bad)));
      expect(await fetchFinance()).toEqual({ kind: "unavailable" });
    }
  });

  it("sends CSRF token and handles 200/204, 400 rejected, 409 conflict, and 401 expired", async () => {
    const f = vi.fn().mockResolvedValue(reply(200, { id: "a".repeat(32) }));
    vi.stubGlobal("fetch", f);
    expect(
      await addFinanceLot(
        { type_id: 34, quantity: 100, unit_cost: "5.25", fees: "1", character_id: null, acquired_at_unix_ms: null, category: "gas", note: "" },
        "tok",
      ),
    ).toEqual({ kind: "ok" });
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/finance/lots");
    expect((f.mock.calls[0]?.[1]?.headers as Record<string, string>)["X-CSRF-Token"]).toBe("tok");

    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { id: "a".repeat(32) })));
    expect(
      await addFinanceSale(
        { type_id: 34, quantity: 10, unit_price: "8", fees: null, character_id: null, sold_at_unix_ms: null, category: "unclassified", note: "" },
        "tok",
      ),
    ).toEqual({ kind: "ok" });

    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { id: "a".repeat(32) })));
    expect(
      await addFinanceTransfer(
        { kind: "isk", from_character: "1", to_character: "2", type_id: null, quantity: null, amount: "500", moved_at_unix_ms: null, note: "" },
        "tok",
      ),
    ).toEqual({ kind: "ok" });

    const feeFetch = vi.fn().mockResolvedValue(reply(204));
    vi.stubGlobal("fetch", feeFetch);
    expect(await setFinanceSaleFees("a".repeat(32), "3.20", 3, "tok")).toEqual({ kind: "ok" });
    expect(feeFetch.mock.calls[0]?.[0]).toBe(`/api/v1/finance/sales/${"a".repeat(32)}/fees`);
    expect(JSON.parse(String(feeFetch.mock.calls[0]?.[1]?.body))).toEqual({ fees: "3.20", version: 3 });

    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(409, { error: "conflict" })));
    expect(await classifyFinanceRecord("sales", "a".repeat(32), "hauling", 2, "tok")).toEqual({ kind: "conflict" });

    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(400, { error: "rejected", message: "Imported records cannot be deleted." })));
    expect(await deleteFinanceRecord("lots", "a".repeat(32), "tok")).toEqual({
      kind: "rejected",
      message: "Imported records cannot be deleted.",
    });

    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(401)));
    expect(await deleteFinanceRecord("transfers", "c".repeat(32), "tok")).toEqual({ kind: "expired" });
  });
});
