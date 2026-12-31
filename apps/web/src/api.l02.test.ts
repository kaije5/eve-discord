import { afterEach, describe, expect, it, vi } from "vitest";
import {
  deliverPlan,
  fetchColonies,
  fetchIndustry,
  fetchPlanning,
  fetchToday,
  replanLine,
  snoozeItem,
  unsnoozeItem,
} from "./api";

const reply = (status: number, body?: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status });

afterEach(() => vi.unstubAllGlobals());

const item = {
  key: "colonies:extractor:1:2:3",
  source: "colonies",
  band: "needs_now",
  due_unix_ms: "1800000000000",
  title: "An extractor stops soon",
  detail: null,
  link: "/app/colonies",
  observed_at_unix_ms: null,
};

describe("fetchToday", () => {
  it("returns validated items, snoozed items and source states", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        reply(200, { items: [item], snoozed: [], sources: [{ module: "contracts", state: "unavailable" }] }),
      ),
    );
    const result = await fetchToday();
    expect(result.kind).toBe("ok");
    if (result.kind === "ok") {
      expect(result.today.items[0]?.band).toBe("needs_now");
      expect(result.today.sources[0]).toEqual({ module: "contracts", state: "unavailable" });
    }
  });

  it("maps 404 to off, 401 to signed-out and a malformed body to unavailable", async () => {
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(404)));
    expect(await fetchToday()).toEqual({ kind: "off" });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(401)));
    expect(await fetchToday()).toEqual({ kind: "signed-out" });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { items: [{ ...item, band: "urgent" }], snoozed: [], sources: [] })));
    expect(await fetchToday()).toEqual({ kind: "unavailable" });
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new Error("offline")));
    expect(await fetchToday()).toEqual({ kind: "unavailable" });
  });
});

describe("snooze", () => {
  it("encodes the key, sends the token and reports a conflict", async () => {
    const f = vi.fn().mockResolvedValue(reply(200, {}));
    vi.stubGlobal("fetch", f);
    expect(await snoozeItem("colonies:extractor:1:2:3", "tok")).toEqual({ kind: "ok" });
    expect(f.mock.calls[0]?.[0]).toBe("/api/v1/today/snoozes/colonies%3Aextractor%3A1%3A2%3A3");
    expect(f.mock.calls[0]?.[1]).toMatchObject({ method: "PUT", headers: { "X-CSRF-Token": "tok" } });
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(409, { error: "too_many" })));
    expect(await snoozeItem("k", "tok")).toEqual({ kind: "conflict" });
    const d = vi.fn().mockResolvedValue(reply(200, {}));
    vi.stubGlobal("fetch", d);
    expect(await unsnoozeItem("k:1", "tok")).toEqual({ kind: "ok" });
    expect(d.mock.calls[0]?.[1]).toMatchObject({ method: "DELETE" });
  });
});

describe("module pages", () => {
  it("validates the industry overview and sends the delivered quantity", async () => {
    const body = {
      plans_enabled: true,
      blueprints: [],
      plans: [
        {
          id: "a".repeat(32), name: "Hulk hull", blueprint_id: "b".repeat(32), product_type_id: 22544, runs: "2",
          status: "finished", ends_at_unix_ms: "1700000000000", install_fee: null, expected_output: "2",
          delivered_output: null, inputs: [], version: 4,
        },
      ],
    };
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, body)));
    const r = await fetchIndustry();
    expect(r.kind).toBe("ok");
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { ...body, plans: [{ status: "nope" }] })));
    expect(await fetchIndustry()).toEqual({ kind: "unavailable" });
    const f = vi.fn().mockResolvedValue(reply(200, {}));
    vi.stubGlobal("fetch", f);
    expect(await deliverPlan("a".repeat(32), 2, "tok")).toEqual({ kind: "ok" });
    expect(JSON.parse(String(f.mock.calls[0]?.[1]?.body))).toEqual({ quantity: 2 });
  });

  it("keeps an unknown colony quantity as null", async () => {
    const body = {
      colonies: [
        {
          character_id: "1", planet_id: "2", planet_type: "barren", last_update_unix_ms: "1", observed_at_unix_ms: "2",
          pins: [{ pin_id: "9", type_id: 2848, expiry_unix_ms: null }],
          flags: [{ kind: "unrouted_extractor" }],
          expected: [{ pin_id: "9", type_id: 2268, kind: "extraction", amount: null, basis: "unknown", until_unix_ms: null }],
        },
      ],
      pickups: [],
    };
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, body)));
    const r = await fetchColonies();
    expect(r.kind === "ok" && r.colonies.colonies[0]?.expected[0]?.amount).toBeNull();
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(404)));
    expect(await fetchColonies()).toEqual({ kind: "off" });
  });

  it("validates planning goals and sends the replan choice", async () => {
    const goal = {
      id: "a".repeat(32), name: "Two Hulks", product_type_id: 22544, units: "2", state: "active", version: 7,
      plan_id: null, inputs_consumed: false, delivered_output: null, surplus_exportable: "0", exported: "0",
      lines: [{ line_no: 1, revision: 2, type_id: 34, quantity: "10", policy: "wait", received: "0", needed_now: "1", expected_locally: "2", still_to_buy: "7", to_build: "0", blocked: true }],
      suggestions: [], exceptions: [{ line_no: 1, kind: "missed_pickup" }],
    };
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue(reply(200, { suggestions_enabled: true, goals: [goal] })));
    const r = await fetchPlanning();
    expect(r.kind === "ok" && r.planning.goals[0]?.exceptions[0]?.kind).toBe("missed_pickup");
    const f = vi.fn().mockResolvedValue(reply(200, {}));
    vi.stubGlobal("fetch", f);
    expect(await replanLine("a".repeat(32), 1, 7, "buy", "tok")).toEqual({ kind: "ok" });
    expect(f.mock.calls[0]?.[0]).toBe(`/api/v1/planning/goals/${"a".repeat(32)}/lines/1/replan`);
    expect(JSON.parse(String(f.mock.calls[0]?.[1]?.body))).toEqual({ version: 7, policy: "buy" });
  });
});
