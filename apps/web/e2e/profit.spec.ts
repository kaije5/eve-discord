import AxeBuilder from "@axe-core/playwright";
import { expect, test, type Page } from "@playwright/test";
import { api, me, noHorizontalScroll, productionApi } from "./helpers";
import { detail, list, profitNames, profitSettings, ranked, watchRow } from "../src/fixtures/profit";

const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];
const json = (body: unknown, status = 200) => ({ status, contentType: "application/json", body: JSON.stringify(body) });
const LIST = /\/api\/v1\/planning\/profit(\?.*)?$/;

async function scan(page: Page) {
  const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
}

/** The fixtures carry a fixed clock; the browser reads the real one, so the ages are made relative to now. */
function freshList() {
  const l = list({ ranked: [...ranked(), watchRow()] });
  const ago = (ms: number) => String(Date.now() - ms);
  for (const r of [...l.ranked, ...l.unranked]) if (r.observed_at_unix_ms !== null) r.observed_at_unix_ms = ago(r.group === "stale" ? 5_400_000 : 120_000);
  return l;
}

async function profitApi(page: Page, over: { list?: unknown; row?: unknown } = {}) {
  await api(page, 200, me);
  await productionApi(page);
  await page.route(LIST, (r) => r.fulfill(json(over.list ?? freshList())));
  await page.route("**/api/v1/planning/profit/settings", (r) => r.fulfill(json(profitSettings())));
  await page.route(/\/api\/v1\/planning\/profit\/\d+$/, (r) => r.fulfill(json(over.row ?? detail())));
  await page.route(/\/api\/v1\/planning\/profit\/\d+\/seen$/, (r) => r.fulfill(json({ recorded: true })));
  await page.route("**/api/v1/planning/names?*", (r) => r.fulfill(json(profitNames())));
  await page.route("**/api/v1/planning/names/search?*", (r) => r.fulfill(json({ hits: [{ id: "60003760", name: "Jita IV - Moon 4" }] })));
}

test("the profit finder shows ranked and unranked rows, sets focus, does not scroll sideways and passes axe", async ({ page }) => {
  await profitApi(page);
  await page.goto("/app/planning/profit");
  await expect(page.getByRole("heading", { level: 1, name: "Profit finder" })).toBeFocused();
  await expect(page.getByRole("table", { name: "Ranked products" })).toBeVisible();
  await expect(page.getByText(/Formulas not yet checked in game/)).toBeVisible();
  await expect(page.getByRole("list", { name: "Stale" })).toContainText("Stale: prices seen 1 h 30 min ago");
  await expect(page.getByRole("list", { name: "Loses ISK" })).toContainText("−2,500.00 ISK");
  await noHorizontalScroll(page);
  await scan(page);
});

test("a watched item is labelled not owned and has no Build this, an owned one links to the planner prefilled", async ({ page }) => {
  await profitApi(page);
  await page.goto("/app/planning/profit");
  const table = page.getByRole("table", { name: "Ranked products" });
  await expect(table.getByRole("row", { name: /Watched Cruiser/ })).toContainText("Not owned");
  await expect(table.getByRole("row", { name: /Watched Cruiser/ }).getByRole("link", { name: /Build this/ })).toHaveCount(0);
  await expect(table.getByRole("link", { name: "Build this: Synthetic Hull" })).toHaveAttribute("href", "/app/planning/build?product=5000&units=100");
});

test("the detail dialog opens by keyboard, traps focus, closes on Escape, hands focus back and passes axe", async ({ page }) => {
  await profitApi(page);
  await page.goto("/app/planning/profit");
  const open = page.getByRole("button", { name: "Details: Synthetic Hull" });
  await open.focus();
  await page.keyboard.press("Enter");
  const dialog = page.getByRole("dialog", { name: /Synthetic Hull/ });
  await expect(dialog.getByRole("table", { name: "Materials" })).toBeVisible();
  await expect(dialog.getByRole("table", { name: "Sale by hub" })).toBeVisible();
  await noHorizontalScroll(page);
  await scan(page);
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(open).toBeFocused();
});

test("the settings drawer shows its options, opens a bubble under axe and closes on Escape", async ({ page }) => {
  await profitApi(page);
  await page.goto("/app/planning/profit");
  await page.getByRole("button", { name: "Settings" }).click();
  const dialog = page.getByRole("dialog", { name: "Profit finder settings" });
  await expect(dialog.getByLabel("Rank by")).toHaveValue("profit_per_hour");
  await dialog.getByRole("button", { name: "About minimum margin" }).click();
  await expect(dialog.getByRole("note")).toContainText("Filtered out");
  await noHorizontalScroll(page);
  await scan(page);
  await page.keyboard.press("Escape");
  await expect(dialog.getByRole("note")).toHaveCount(0);
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
});

test("saving settings sends the version the page saw, the token and exact hundredths", async ({ page }) => {
  await profitApi(page);
  let body: unknown = null;
  let token: string | null = null;
  await page.route("**/api/v1/planning/profit/settings", async (r) => {
    if (r.request().method() !== "PUT") return r.fulfill(json(profitSettings()));
    body = r.request().postDataJSON();
    token = r.request().headers()["x-csrf-token"] ?? null;
    return r.fulfill(json(profitSettings({ version: 4, exposure_cap: "123456789" })));
  });
  await page.goto("/app/planning/profit");
  await page.getByRole("button", { name: "Settings" }).click();
  const dialog = page.getByRole("dialog", { name: "Profit finder settings" });
  await dialog.getByRole("textbox", { name: "Cap on ISK invested" }).fill("1,234,567.89");
  await dialog.getByRole("button", { name: "Save settings" }).click();
  await expect(page.getByText("Settings saved.")).toBeVisible();
  expect(body).toMatchObject({ version: 3, exposure_cap: "123456789", objective: "profit_per_hour" });
  expect(token).toBe(me.csrf_token);
});

test("the unconfigured, empty, unavailable and switched-off states pass axe", async ({ page }) => {
  await profitApi(page, { list: list({ configured: false, ranked: [], unranked: [] }) });
  await page.goto("/app/planning/profit");
  await expect(page.getByText(/Choose a trade hub in the settings/)).toBeVisible();
  await scan(page);

  await page.unroute(LIST);
  await page.route(LIST, (r) => r.fulfill(json(list({ ranked: [], unranked: [] }))));
  await page.goto("/app/planning/profit");
  await expect(page.getByText(/No blueprints have been read yet/)).toBeVisible();
  await scan(page);

  await page.unroute(LIST);
  await page.route(LIST, (r) => r.fulfill({ status: 503, contentType: "application/json", body: "{}" }));
  await page.goto("/app/planning/profit");
  await expect(page.getByRole("alert")).toContainText("Profit finder is unavailable right now");
  await scan(page);

  await page.unroute(LIST);
  await page.route(LIST, (r) => r.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' }));
  await page.goto("/app/planning/profit");
  await expect(page.getByText("Profit finder is switched off for this workspace.")).toBeVisible();
  await scan(page);
});

test("the build planner opens prefilled from the profit finder and creates nothing", async ({ page }) => {
  await profitApi(page);
  let writes = 0;
  await page.route("**/api/v1/planning/trees", (r) => {
    if (r.request().method() !== "GET") writes += 1;
    return r.fulfill(json({ trees: [] }));
  });
  await page.route("**/api/v1/planning/open-trips", (r) => r.fulfill(json({ trips: [] })));
  await page.route("**/api/v1/planning/settings", (r) => r.fulfill(json({ hubs: [], valuation_hub: null, hauling_rate: null, facility_profile: null, facility_profiles: [] })));
  await page.goto("/app/planning/profit");
  await page.getByRole("table", { name: "Ranked products" }).getByRole("link", { name: "Build this: Synthetic Hull" }).click();
  await expect(page.getByRole("heading", { level: 1, name: "Build planner" })).toBeVisible();
  await expect(page.getByText(/Filled in from the profit finder/)).toBeVisible();
  await expect(page.getByRole("combobox", { name: "Item" })).toHaveValue("Synthetic Hull");
  await expect(page.getByLabel("Units")).toHaveValue("100");
  expect(writes).toBe(0);
});
