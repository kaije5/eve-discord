import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { PlannerSettingsSection } from "./PlannerSettings";
import type { Me } from "./api";
import { HUB_A, HUB_B, settings } from "./fixtures/planner";

const me: Me = {
  workspace: { id: "0123456789abcdef0123456789abcdef", created_at_unix_ms: "1765000000000" },
  characters: [{ id: "1", name: "Main Pilot", primary: true }],
  discord_connected: false,
  csrf_token: "c".repeat(64),
};

type Reply = { status: number; body?: unknown };
function server(read: Reply, ...writes: Reply[]) {
  const f = vi.fn(async (_url: string, init?: RequestInit) => {
    const r = init?.method === "PUT" ? writes.shift() : read;
    if (!r) throw new Error("unexpected request");
    return new Response(r.body === undefined ? null : JSON.stringify(r.body), { status: r.status });
  });
  vi.stubGlobal("fetch", f);
  return f;
}
afterEach(() => vi.unstubAllGlobals());
const show = (onExpired = vi.fn()) => render(<PlannerSettingsSection me={me} onExpired={onExpired} />);
const puts = (f: ReturnType<typeof server>) => f.mock.calls.filter((c) => c[1]?.method === "PUT");

describe("build planner settings", () => {
  it("is one category with an information bubble on every option and action", async () => {
    server({ status: 200, body: settings() });
    show();
    const cat = await screen.findByRole("region", { name: "Build planner" });
    expect(within(cat).getByRole("heading", { level: 2, name: "Build planner" })).toBeInTheDocument();
    for (const label of ["facility profile", "trade hubs", "the hub that values your stock", "the hauling rate", "saving these settings"]) {
      expect(within(cat).getByRole("button", { name: `About ${label}` })).toBeInTheDocument();
    }
  });

  it("offers the workspace's own facility profiles and says what the empty choice means", async () => {
    server({ status: 200, body: settings({ facility_profiles: ["Home station", "Second yard"] }) });
    show();
    const select = await screen.findByLabelText("Facility profile");
    expect(within(select).getAllByRole("option").map((o) => o.textContent)).toEqual([
      "No choice: use the only profile, if there is just one",
      "Home station",
      "Second yard",
    ]);
  });

  it("explains a missing facility profile and how to add one", async () => {
    server({ status: 200, body: settings({ facility_profiles: [] }) });
    show();
    expect(await screen.findByText(/You have no facility profile yet/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Open Industry" })).toHaveAttribute("href", "/app/industry");
  });

  it("explains that no hub means no buy prices", async () => {
    server({ status: 200, body: settings({ hubs: [], valuation_hub: null }) });
    show();
    expect(await screen.findByText(/No trade hub is set, so trees have no buy prices/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save build planner settings" })).toBeDisabled();
  });

  it("adds and removes hubs, refusing a bad or repeated id and a ninth hub", async () => {
    server({ status: 200, body: settings({ hubs: [HUB_A], valuation_hub: HUB_A }) });
    show();
    const input = await screen.findByLabelText("Hub station id");
    await userEvent.type(input, "abc");
    await userEvent.click(screen.getByRole("button", { name: "Add hub" }));
    expect(screen.getByText("A hub id is a number, like the station id shown in the market.")).toBeInTheDocument();
    await userEvent.clear(input);
    await userEvent.type(input, HUB_A);
    await userEvent.click(screen.getByRole("button", { name: "Add hub" }));
    expect(screen.getByText("That hub is already in the list.")).toBeInTheDocument();
    for (let i = 1; i <= 7; i++) {
      await userEvent.clear(input);
      await userEvent.type(input, String(60000000 + i));
      await userEvent.click(screen.getByRole("button", { name: "Add hub" }));
    }
    await userEvent.clear(input);
    await userEvent.type(input, "60000099");
    await userEvent.click(screen.getByRole("button", { name: "Add hub" }));
    expect(screen.getByText("At most 8 hubs.")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Remove hub 60000001" }));
    expect(screen.queryByText("Hub 60000001")).toBeNull();
  });

  it("saves every setting in one request and says so", async () => {
    const f = server(
      { status: 200, body: settings({ hubs: [HUB_A, HUB_B], valuation_hub: HUB_A }) },
      { status: 200, body: settings({ hubs: [HUB_A, HUB_B], valuation_hub: HUB_B, hauling_rate: "1250", facility_profile: "Home station" }) },
    );
    show();
    await userEvent.selectOptions(await screen.findByLabelText("Facility profile"), "Home station");
    await userEvent.selectOptions(screen.getByLabelText("Hub that values your stock"), HUB_B);
    await userEvent.type(screen.getByLabelText("Hauling rate, ISK per m³"), "12.5");
    await userEvent.click(screen.getByRole("button", { name: "Save build planner settings" }));
    expect(await screen.findByText("Build planner settings saved.")).toBeInTheDocument();
    expect(JSON.parse(String(puts(f)[0]?.[1]?.body))).toEqual({
      hubs: [HUB_A, HUB_B],
      valuation_hub: HUB_B,
      hauling_rate: "1250",
      facility_profile: "Home station",
    });
  });

  it("refuses a hauling rate that is not ISK with at most two decimals", async () => {
    const f = server({ status: 200, body: settings() });
    show();
    await userEvent.type(await screen.findByLabelText("Hauling rate, ISK per m³"), "1.234");
    await userEvent.click(screen.getByRole("button", { name: "Save build planner settings" }));
    expect(screen.getByText("Enter ISK as a plain number with at most two decimals, like 12.50.")).toBeInTheDocument();
    expect(puts(f)).toHaveLength(0);
  });

  it("shows the server's sentence when it refuses a profile", async () => {
    server({ status: 200, body: settings() }, { status: 400, body: { error: "rejected", message: "That facility profile is not one of yours. Choose one from the list." } });
    show();
    await userEvent.selectOptions(await screen.findByLabelText("Facility profile"), "Home station");
    await userEvent.click(screen.getByRole("button", { name: "Save build planner settings" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("That facility profile is not one of yours. Choose one from the list.");
  });

  it("renders nothing when the module is off, a note when it cannot be read, and expires on 401", async () => {
    server({ status: 404 });
    const { container, unmount } = show();
    await waitFor(() => expect(container).toBeEmptyDOMElement());
    unmount();
    server({ status: 503 });
    const second = show();
    expect(await screen.findByText("Build planner settings could not be read right now. Nothing was changed.")).toBeInTheDocument();
    second.unmount();
    server({ status: 401 });
    const onExpired = vi.fn();
    show(onExpired);
    await waitFor(() => expect(onExpired).toHaveBeenCalled());
  });
});
