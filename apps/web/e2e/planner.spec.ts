import AxeBuilder from "@axe-core/playwright";
import { expect, test, type Page } from "@playwright/test";
import { api, me, noHorizontalScroll, productionApi } from "./helpers";
import { catalogNames, openTrips, settings, summary, tree, TREE_ID } from "../src/fixtures/planner";

const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];
const json = (body: unknown, status = 200) => ({ status, contentType: "application/json", body: JSON.stringify(body) });

async function scan(page: Page) {
  const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
}

async function plannerApi(page: Page, over: { list?: unknown; tree?: unknown } = {}) {
  await api(page, 200, me);
  await productionApi(page);
  await page.route("**/api/v1/planning/trees", (r) => r.fulfill(json(over.list ?? { trees: [summary()] })));
  await page.route(`**/api/v1/planning/trees/${TREE_ID}`, (r) => r.fulfill(json(over.tree ?? tree())));
  await page.route("**/api/v1/planning/open-trips", (r) => r.fulfill(json({ trips: openTrips() })));
  await page.route("**/api/v1/planning/settings", (r) => r.fulfill(json(settings())));
  await page.route("**/api/v1/planning/names?*", (r) => r.fulfill(json(catalogNames())));
  await page.route("**/api/v1/planning/names/search?*", (r) => {
    const q = new URL(r.request().url()).searchParams;
    const hits = q.get("kind") === "station" ? [{ id: "60003760", name: "Jita IV - Moon 4" }, { id: "60008494", name: "Hek VIII - Moon 12" }] : [{ id: "5000", name: "Synthetic Hull" }];
    return r.fulfill(json({ hits }));
  });
}

test("the build planner shows a tree, sets focus, does not scroll sideways and passes axe", async ({ page }) => {
  await plannerApi(page);
  await page.goto("/app/planning/build");
  await expect(page.getByRole("heading", { level: 1, name: "Build planner" })).toBeFocused();
  await expect(page.getByRole("listitem", { name: "Synthetic Hull" })).toBeVisible();
  await expect(page.getByRole("listitem", { name: "Synthetic Hull" })).toContainText("Cheaper to build");
  await expect(page.getByRole("listitem", { name: "Tritanium" })).toContainText("Stale: seen 1 h 30 min ago");
  await expect(page.getByRole("listitem", { name: "Tritanium" })).toContainText("Hek VIII - Moon 12");
  await expect(page.getByRole("listitem", { name: "Rare Part" })).toContainText("No price data");
  await noHorizontalScroll(page);
  await scan(page);
});

test("the build planner with no trees, with the module off and with an unreadable list passes axe", async ({ page }) => {
  await plannerApi(page, { list: { trees: [] } });
  await page.goto("/app/planning/build");
  await expect(page.getByText("No build trees yet.")).toBeVisible();
  await noHorizontalScroll(page);
  await scan(page);
  await page.unroute("**/api/v1/planning/trees");
  await page.route("**/api/v1/planning/trees", (r) => r.fulfill({ status: 503, contentType: "application/json", body: "{}" }));
  await page.goto("/app/planning/build");
  await expect(page.getByRole("alert")).toContainText("Build planner is unavailable right now");
  await scan(page);
  await page.unroute("**/api/v1/planning/trees");
  await page.route("**/api/v1/planning/trees", (r) => r.fulfill({ status: 404, contentType: "application/json", body: '{"error":"not_found"}' }));
  await page.goto("/app/planning/build");
  await expect(page.getByText("Build planner is switched off for this workspace.")).toBeVisible();
  await scan(page);
});

test("the accept dialog traps focus, closes on Escape, hands focus back and passes axe", async ({ page }) => {
  await plannerApi(page);
  await page.goto("/app/planning/build");
  const opener = page.getByRole("button", { name: "Add to trip: Tritanium at Jita IV - Moon 4" });
  await opener.focus();
  await page.keyboard.press("Enter");
  const dialog = page.getByRole("dialog", { name: "Add Tritanium to a trip" });
  await expect(dialog).toBeVisible();
  await expect(dialog).toContainText("What will be created");
  await scan(page);
  for (let i = 0; i < 8; i++) {
    await page.keyboard.press("Tab");
    expect(await dialog.evaluate((d) => d.contains(document.activeElement))).toBe(true);
  }
  await page.keyboard.press("Escape");
  await expect(dialog).toHaveCount(0);
  await expect(opener).toBeFocused();
});

test("accepting sends the token, the trip and its version, and says what was added", async ({ page }) => {
  await plannerApi(page);
  let seen: { token?: string; body?: unknown } = {};
  await page.route(`**/api/v1/planning/trees/${TREE_ID}/nodes/34/accept`, (r) => {
    seen = { token: r.request().headers()["x-csrf-token"], body: r.request().postDataJSON() };
    return r.fulfill(json(tree({ version: 5 })));
  });
  await page.goto("/app/planning/build");
  await page.getByRole("button", { name: "Add to trip: Tritanium at Jita IV - Moon 4" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Add to trip" }).click();
  await expect(page.getByText(/Added 4 × Tritanium to the trip Jita run/)).toBeVisible();
  expect(seen.token).toBe(me.csrf_token);
  expect(seen.body).toEqual({ trip: "t".repeat(32), trip_version: 7 });
});

test("settings: the Build planner category opens its bubbles inline and passes axe", async ({ page }) => {
  await plannerApi(page);
  await page.route("**/api/v1/grants", (r) => r.fulfill(json({ offers: [{ id: "assets", scopes: ["esi-assets.read_assets.v1"] }], grants: [] })));
  await page.goto("/app/settings");
  await expect(page.getByRole("heading", { level: 2, name: "Build planner" })).toBeVisible();
  await page.getByRole("button", { name: "About trade hubs" }).click();
  await expect(page.getByRole("note")).toContainText("market prices");
  await noHorizontalScroll(page);
  await scan(page);
});

test("the build planner with unreadable names shows ids, and still passes axe", async ({ page }) => {
  await plannerApi(page);
  await page.unroute("**/api/v1/planning/names?*");
  await page.route("**/api/v1/planning/names?*", (r) => r.fulfill(json({ error: "unavailable" }, 503)));
  await page.goto("/app/planning/build");
  await expect(page.getByRole("listitem", { name: "Item 34" })).toContainText("Hub 60003760");
  await expect(page.getByRole("alert")).toHaveCount(0);
  await scan(page);
});

test("the build location box searches by name, works by keyboard and passes axe with its list open", async ({ page }) => {
  await plannerApi(page, { list: { trees: [] } });
  await page.goto("/app/planning/build");
  const box = page.getByRole("combobox", { name: "Build location" });
  await box.fill("jita");
  const list = page.getByRole("listbox", { name: "Build location" });
  await expect(list.getByRole("option")).toHaveCount(2);
  await expect(box).toHaveAttribute("aria-expanded", "true");
  await noHorizontalScroll(page);
  await scan(page);
  await page.keyboard.press("ArrowDown");
  await page.keyboard.press("ArrowDown");
  await page.keyboard.press("Enter");
  await expect(box).toHaveValue("Hek VIII - Moon 12");
  await expect(list).toHaveCount(0);
  let sent: unknown;
  await page.route("**/api/v1/planning/trees/preview", (r) => {
    sent = r.request().postDataJSON();
    return r.fulfill(json(tree({ id: null, version: null })));
  });
  await page.getByRole("combobox", { name: "Item" }).fill("5000");
  await page.getByRole("button", { name: "Preview" }).click();
  await expect(page.getByText("Preview: nothing is saved yet.")).toBeVisible();
  expect(sent).toMatchObject({ root_type_id: 5000, location_id: "60008494" });
  await scan(page);
});
