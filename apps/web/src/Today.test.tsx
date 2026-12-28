import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ageWords, dueWords } from "./format";
import { TodayPage } from "./Today";
import type { Me, Today, TodayItem } from "./api";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [{ id: "1", name: "Main Pilot", primary: true }],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

const NOW = 1_800_000_000_000;
const HOUR = 3_600_000;

function item(over: Partial<TodayItem>): TodayItem {
  return {
    key: "colonies:extractor:1:2:3",
    source: "colonies",
    band: "needs_now",
    due_unix_ms: String(NOW + 2 * HOUR),
    title: "An extractor on a barren planet stops soon",
    detail: "Restart its program in game.",
    link: "/app/colonies",
    observed_at_unix_ms: String(NOW - HOUR),
    ...over,
  };
}

function today(over: Partial<Today> = {}): Today {
  return { items: [], snoozed: [], sources: [{ module: "colonies", state: "ok" }], ...over };
}

type Step = { status: number; body?: unknown };
function script(steps: Step[]) {
  const f = vi.fn(async (_url: string, _init?: RequestInit) => {
    const next = steps.length > 1 ? steps.shift() : steps[0];
    if (!next) throw new Error("unexpected request");
    return new Response(next.body === undefined ? null : JSON.stringify(next.body), { status: next.status });
  });
  vi.stubGlobal("fetch", f);
  return f;
}

function page(onExpired = vi.fn()) {
  render(<TodayPage me={me} onExpired={onExpired} headingRef={() => {}} now={() => NOW} />);
  return onExpired;
}

afterEach(() => vi.unstubAllGlobals());

describe("dueWords and ageWords", () => {
  it("say how far away a time is, in plain units", () => {
    expect(dueWords(NOW + 2 * HOUR, NOW)).toBe("Due in 2 h");
    expect(dueWords(NOW + 90 * 60_000, NOW)).toBe("Due in 1 h 30 min");
    expect(dueWords(NOW + 20 * 60_000, NOW)).toBe("Due in 20 min");
    expect(dueWords(NOW - 3 * HOUR, NOW)).toBe("Overdue by 3 h");
    expect(dueWords(NOW + 3 * 24 * HOUR, NOW)).toBe("Due in 3 d");
    expect(dueWords(NOW + 5_000, NOW)).toBe("Due now");
    // 1 h 59 min 40 s rounds up to the next hour, never to "1 h 60 min".
    expect(dueWords(NOW + 2 * HOUR - 20_000, NOW)).toBe("Due in 2 h");
  });
  it("says how old data is", () => {
    expect(ageWords(NOW - HOUR, NOW)).toBe("Read 1 h ago");
    expect(ageWords(NOW - 10_000, NOW)).toBe("Read just now");
    expect(ageWords(NOW - 5 * 24 * HOUR, NOW)).toBe("Read 5 d ago");
  });
});

describe("TodayPage", () => {
  it("shows a loading status first", () => {
    script([{ status: 200, body: today() }]);
    page();
    expect(screen.getByRole("status")).toHaveTextContent(/loading/i);
  });

  it("lists the three bands in order with a link, due time, source and data age", async () => {
    script([
      {
        status: 200,
        body: today({
          items: [
            item({}),
            item({ key: "planning:g:1:missed", source: "planning", band: "blocked", title: "Two Hulks", due_unix_ms: null, detail: null, observed_at_unix_ms: null, link: "/app/planning" }),
            item({ key: "grants:sync:x:assets", source: "grants", band: "worth_a_look", title: "The assets data is out of date", due_unix_ms: null, link: "/app/settings" }),
          ],
        }),
      },
    ]);
    page();
    expect(await screen.findByRole("region", { name: "Needs you now" })).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 1, name: "Today" })).toBeInTheDocument();
    const headings = screen.getAllByRole("heading", { level: 2 }).map((h) => h.textContent);
    expect(headings.slice(0, 3)).toEqual(["Needs you now", "Blocked goals", "Worth a look"]);
    const needs = screen.getByRole("region", { name: "Needs you now" });
    const link = within(needs).getByRole("link", { name: /extractor on a barren planet/i });
    expect(link).toHaveAttribute("href", "/app/colonies");
    expect(needs).toHaveTextContent("Due in 2 h");
    expect(needs).toHaveTextContent("Colonies");
    expect(needs).toHaveTextContent("Read 1 h ago");
    expect(needs).toHaveTextContent("Restart its program in game.");
    expect(within(screen.getByRole("region", { name: "Blocked goals" })).getByRole("link", { name: "Two Hulks" })).toBeInTheDocument();
  });

  it("says plainly when nothing needs the pilot and keeps the bands", async () => {
    script([{ status: 200, body: today() }]);
    page();
    expect(await screen.findByText(/nothing needs you right now/i)).toBeInTheDocument();
    expect(screen.getByRole("region", { name: "Blocked goals" })).toHaveTextContent(/nothing is blocked/i);
  });

  it("names a module that could not be read instead of hiding that items may be missing", async () => {
    script([{ status: 200, body: today({ sources: [{ module: "contracts", state: "unavailable" }, { module: "colonies", state: "ok" }] }) }]);
    page();
    expect(await screen.findByRole("alert")).toHaveTextContent(/contracts could not be read.*missing/i);
  });

  it("snoozes an item with the token, then shows it under Snoozed with a way back", async () => {
    const user = userEvent.setup();
    const f = script([
      { status: 200, body: today({ items: [item({})] }) },
      { status: 200, body: {} },
      { status: 200, body: today({ snoozed: [item({})] }) },
      { status: 200, body: {} },
      { status: 200, body: today({ items: [item({})] }) },
    ]);
    page();
    await user.click(await screen.findByRole("button", { name: /snooze an extractor/i }));
    const put = f.mock.calls.find(([, init]) => init?.method === "PUT");
    expect(put?.[0]).toBe("/api/v1/today/snoozes/colonies%3Aextractor%3A1%3A2%3A3");
    expect(put?.[1]?.headers).toMatchObject({ "X-CSRF-Token": "c".repeat(64) });
    const snoozed = await screen.findByText(/snoozed \(1\)/i);
    await user.click(snoozed);
    await user.click(screen.getByRole("button", { name: /^show again: /i }));
    expect(await screen.findByRole("link", { name: /extractor on a barren planet/i })).toBeInTheDocument();
  });

  it("explains a refused snooze in words", async () => {
    const user = userEvent.setup();
    script([
      { status: 200, body: today({ items: [item({})] }) },
      { status: 409, body: { error: "too_many" } },
      { status: 200, body: today({ items: [item({})] }) },
    ]);
    page();
    await user.click(await screen.findByRole("button", { name: /snooze/i }));
    expect(await screen.findByRole("alert")).toHaveTextContent(/too many snoozed/i);
  });

  it("shows a notice when the module is off, an alert when unavailable, and signs out on 401", async () => {
    script([{ status: 404 }]);
    page();
    expect(await screen.findByText(/today is switched off/i)).toBeInTheDocument();
    vi.unstubAllGlobals();
    script([{ status: 500 }]);
    const { unmount } = render(<TodayPage me={me} onExpired={() => {}} headingRef={() => {}} now={() => NOW} />);
    expect((await screen.findAllByRole("alert"))[0]).toHaveTextContent(/today is unavailable/i);
    unmount();
    vi.unstubAllGlobals();
    script([{ status: 401 }]);
    const onExpired = page();
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });
});
