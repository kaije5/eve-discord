import { afterEach, describe, expect, it, vi } from "vitest";
import {
  dismissRow,
  fetchProfitList,
  fetchProfitRow,
  fetchProfitSettings,
  hideBlueprint,
  markSeen,
  restoreRow,
  saveProfitSettings,
  unhideBlueprint,
  unwatchItem,
  watchItem,
  type ProfitSettingsBody,
} from "./api";
import { complete, detail, list, profitSettings, row, signed, unknown, unknownSigned, watchRow } from "./fixtures/profit";

const reply = (status: number, body?: unknown) => new Response(body === undefined ? null : JSON.stringify(body), { status });
const stub = (...answers: Response[]) => {
  const f = vi.fn(async (_url: string, _init?: RequestInit) => (answers.length > 1 ? (answers.shift() as Response) : (answers[0] as Response)));
  vi.stubGlobal("fetch", f);
  return f;
};
afterEach(() => vi.unstubAllGlobals());
const csrf = "c".repeat(64);

describe("the profit list", () => {
  it("validates a list and keeps the server's order", async () => {
    const f = stub(reply(200, list()));
    const r = await fetchProfitList();
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/planning/profit");
    expect(r.kind).toBe("ok");
    if (r.kind === "ok") expect(r.list.ranked.map((x) => x.product_id)).toEqual([5000, 5300]);
  });

  it("refuses a row whose borrowed character is not a place id", async () => {
    stub(reply(200, list({ ranked: [watchRow({ borrowed_from_character_id: "abc" })], unranked: [] })));
    expect((await fetchProfitList()).kind).toBe("unavailable");
  });

  it("sends the objective and basis of this view as query parameters only when given", async () => {
    const f = stub(reply(200, list()));
    await fetchProfitList({ objective: "margin" });
    await fetchProfitList({ objective: "margin", basis: "listed" });
    await fetchProfitList({ basis: "instant" });
    expect(f.mock.calls.map((c) => c[0])).toEqual([
      "/api/v1/planning/profit?objective=margin",
      "/api/v1/planning/profit?objective=margin&basis=listed",
      "/api/v1/planning/profit?basis=instant",
    ]);
  });

  it("answers off for 404, signed-out for 401 and unavailable for anything else", async () => {
    stub(reply(404));
    expect((await fetchProfitList()).kind).toBe("off");
    stub(reply(401));
    expect((await fetchProfitList()).kind).toBe("signed-out");
    stub(reply(503));
    expect((await fetchProfitList()).kind).toBe("unavailable");
    const f = vi.fn(async () => {
      throw new Error("network");
    });
    vi.stubGlobal("fetch", f);
    expect((await fetchProfitList()).kind).toBe("unavailable");
  });

  it("refuses an answer whose figure contradicts its state", async () => {
    const bad = (mutate: (l: ReturnType<typeof list>) => void) => {
      const l = list();
      mutate(l);
      stub(reply(200, l));
      return fetchProfitList();
    };
    // Complete with no total; unknown with an amount; partial with a total; an unknown signed with an amount.
    expect((await bad((l) => (l.ranked[0]!.invested = { ...complete("1"), total: null }))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.materials = { ...unknown("no_price"), total: "5" }))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.install = { state: "partial", total: "5", priced: "5", unpriced: "1", fresh: true, reasons: [] }))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.profit = { ...unknownSigned(), amount: "0" }))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.profit = { ...signed("5"), amount: null }))).kind).toBe("unavailable");
  });

  it("refuses unknown reasons, groups and malformed numbers, and a watched row that can build", async () => {
    const bad = (mutate: (l: ReturnType<typeof list>) => void) => {
      const l = list();
      mutate(l);
      stub(reply(200, l));
      return fetchProfitList();
    };
    expect((await bad((l) => (l.ranked[0]!.reasons = ["no_such_reason" as never]))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.group = "elsewhere" as never))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.units = "12.5"))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.rank_value = "abc"))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked[0]!.limit = "everything" as never))).kind).toBe("unavailable");
    expect((await bad((l) => (l.ranked = [{ ...watchRow(), can_build: true }]))).kind).toBe("unavailable");
    expect((await bad((l) => (l.objective = "luck" as never))).kind).toBe("unavailable");
  });

  it("accepts a negative profit, a partial profit and an unknown metric with its reason", async () => {
    const l = list();
    l.ranked[0]!.profit = signed("-250000");
    l.ranked[0]!.figures.profit_per_m3 = { value: null, reason: "no_volume" };
    stub(reply(200, l));
    expect((await fetchProfitList()).kind).toBe("ok");
  });
});

describe("one row", () => {
  it("validates the detail with its lines, hubs, realized sale and last seen", async () => {
    const f = stub(reply(200, detail()));
    const r = await fetchProfitRow(5000);
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/planning/profit/5000");
    expect(r.kind).toBe("ok");
    if (r.kind === "ok") expect(r.row.lines).toHaveLength(2);
  });

  it("answers not-found for 404 and refuses a detail without its extra members", async () => {
    stub(reply(404));
    expect((await fetchProfitRow(5000)).kind).toBe("not-found");
    stub(reply(200, row()));
    expect((await fetchProfitRow(5000)).kind).toBe("unavailable");
    stub(reply(200, detail({ realized: { units: "x", gross: "1", profit: "1", margin_bp: null, sold_at_unix_ms: "1" } })));
    expect((await fetchProfitRow(5000)).kind).toBe("unavailable");
  });
});

describe("the settings", () => {
  it("validates settings with their lists", async () => {
    const f = stub(reply(200, profitSettings()));
    const r = await fetchProfitSettings();
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/planning/profit/settings");
    expect(r.kind).toBe("ok");
    if (r.kind === "ok") expect(r.settings.hidden).toEqual([7001]);
  });

  it("refuses settings with a bad exposure cap or a bad hub", async () => {
    stub(reply(200, { ...profitSettings(), exposure_cap: "12.5" }));
    expect((await fetchProfitSettings()).kind).toBe("unavailable");
    stub(reply(200, { ...profitSettings(), hubs: ["abc"] }));
    expect((await fetchProfitSettings()).kind).toBe("unavailable");
  });

  it("refuses settings or rows with a bad borrowed or fee character", async () => {
    stub(reply(200, { ...profitSettings(), fee_character_id: "0abc" }));
    expect((await fetchProfitSettings()).kind).toBe("unavailable");
    stub(reply(200, { ...profitSettings(), fee_character_id: 5 }));
    expect((await fetchProfitSettings()).kind).toBe("unavailable");
  });

  it("sends the whole settings with the version and the token, and returns the saved ones", async () => {
    const body: ProfitSettingsBody = {
      objective: "margin",
      basis: "listed",
      batch_runs: 25,
      hubs: ["60003760"],
      valuation_hub: "60003760",
      build: { source: "manual", location_id: "60008494" },
      facility_profile: null,
      min_margin_bp: 525,
      exposure_cap: "123456789",
      fee_character_id: "90000002",
      version: 3,
    };
    const f = stub(reply(200, profitSettings({ version: 4 })));
    const r = await saveProfitSettings(body, csrf);
    expect(r.kind).toBe("ok");
    const init = f.mock.calls[0]?.[1] as RequestInit;
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/planning/profit/settings");
    expect(init.method).toBe("PUT");
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe(csrf);
    expect(JSON.parse(String(init.body))).toEqual(body);
  });
});

describe("writes", () => {
  it("watch sends the product with its assumed ME and TE, and unwatch the id in the path", async () => {
    const f = stub(reply(200, { watchlist: [], hidden: [] }), reply(200, { watchlist: [], hidden: [] }));
    expect((await watchItem(6000, 2, 4, csrf)).kind).toBe("ok");
    expect((await unwatchItem(6000, csrf)).kind).toBe("ok");
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/planning/profit/watch");
    expect(JSON.parse(String((f.mock.calls[0]?.[1] as RequestInit).body))).toEqual({ product_id: 6000, assumed_me: 2, assumed_te: 4 });
    expect((f.mock.calls[1]?.[1] as RequestInit).method).toBe("DELETE");
    expect(f.mock.calls[1]?.[0]).toBe("/api/v1/planning/profit/watch/6000");
    expect((f.mock.calls[1]?.[1] as RequestInit).body).toBeUndefined();
  });

  it("hide, unhide, dismiss, restore and seen use their routes and the token", async () => {
    const f = stub(reply(200, { watchlist: [], hidden: [] }), reply(200, { watchlist: [], hidden: [] }), reply(200, {}), reply(200, {}), reply(200, { recorded: true }));
    await hideBlueprint(5001, csrf);
    await unhideBlueprint(5001, csrf);
    await dismissRow(5000, csrf);
    await restoreRow(5000, csrf);
    const seen = await markSeen(5000, csrf);
    expect(seen).toEqual({ kind: "ok", value: { recorded: true } });
    expect(f.mock.calls.map((c) => `${(c[1] as RequestInit).method} ${c[0]}`)).toEqual([
      "POST /api/v1/planning/profit/hidden",
      "DELETE /api/v1/planning/profit/hidden/5001",
      "POST /api/v1/planning/profit/dismissed",
      "DELETE /api/v1/planning/profit/dismissed/5000",
      "POST /api/v1/planning/profit/5000/seen",
    ]);
    for (const c of f.mock.calls) expect(((c[1] as RequestInit).headers as Record<string, string>)["X-CSRF-Token"]).toBe(csrf);
    expect(JSON.parse(String((f.mock.calls[0]?.[1] as RequestInit).body))).toEqual({ blueprint_id: 5001 });
    expect(JSON.parse(String((f.mock.calls[2]?.[1] as RequestInit).body))).toEqual({ product_id: 5000 });
  });

  it("maps the server's stable answers to kinds, and anything else to failed", async () => {
    stub(reply(401));
    expect((await dismissRow(1, csrf)).kind).toBe("expired");
    stub(reply(404, { error: "not_found" }));
    expect((await dismissRow(1, csrf)).kind).toBe("not-found");
    stub(reply(409, { error: "profit_limit" }));
    expect((await watchItem(1, 0, 0, csrf)).kind).toBe("limit");
    stub(reply(409, { error: "conflict" }));
    expect((await saveProfitSettings({} as ProfitSettingsBody, csrf)).kind).toBe("conflict");
    stub(reply(400, { error: "invalid_watch", message: "No recipe." }));
    expect(await watchItem(1, 0, 0, csrf)).toEqual({ kind: "invalid", message: "No recipe." });
    stub(reply(400, { error: "rejected", message: "Nope." }));
    expect(await saveProfitSettings({} as ProfitSettingsBody, csrf)).toEqual({ kind: "invalid", message: "Nope." });
    stub(reply(403, { error: "forbidden" }));
    expect((await dismissRow(1, csrf)).kind).toBe("failed");
    stub(reply(500));
    expect((await dismissRow(1, csrf)).kind).toBe("failed");
    stub(reply(200, { watchlist: "no" }));
    expect((await watchItem(1, 0, 0, csrf)).kind).toBe("failed");
    vi.stubGlobal("fetch", vi.fn(async () => Promise.reject(new Error("down"))));
    expect((await dismissRow(1, csrf)).kind).toBe("failed");
  });
});
