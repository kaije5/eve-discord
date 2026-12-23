import AxeBuilder from "@axe-core/playwright";
import { expect, test, type Page } from "@playwright/test";
import { api, me, noHorizontalScroll, productionApi } from "./helpers";

const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];

async function scan(page: Page) {
  const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
}

test("Today lists the three bands, links to the module and passes axe", async ({ page }) => {
  await api(page, 200, me);
  await productionApi(page);
  await page.goto("/app/");
  await expect(page.getByRole("heading", { name: "Today" })).toBeFocused();
  const now = page.getByRole("region", { name: "Needs you now" });
  await expect(now.getByRole("link", { name: "An extractor on a barren planet stops soon" })).toHaveAttribute("href", "/app/colonies");
  await expect(now).toContainText("Due in 2 h");
  await expect(page.getByRole("region", { name: "Blocked goals" })).toContainText("Two Hulks");
  await expect(page.getByRole("region", { name: "Worth a look" })).toContainText("out of date");
  await noHorizontalScroll(page);
  await scan(page);
});

test("Today: snoozing sends the anti-forgery token and the item moves to Snoozed", async ({ page }) => {
  await api(page, 200, me);
  await productionApi(page);
  let token: string | undefined;
  await page.route("**/api/v1/today/snoozes/*", (route) => {
    token = route.request().headers()["x-csrf-token"];
    return route.fulfill({ status: 204 });
  });
  await page.goto("/app/");
  await page.getByRole("button", { name: /Snooze An extractor/ }).click();
  await expect.poll(() => token).toBe(me.csrf_token);
});

test("Today: nothing to do and a source that could not be read pass axe", async ({ page }) => {
  await api(page, 200, me);
  await productionApi(page, { items: [], snoozed: [], sources: [{ module: "colonies", state: "unavailable" }] });
  await page.goto("/app/");
  await expect(page.getByRole("alert")).toContainText("Colonies could not be read");
  await expect(page.getByText("Nothing is blocked.")).toBeVisible();
  await noHorizontalScroll(page);
  await scan(page);
});

for (const [path, heading, text] of [
  ["/app/industry", "Industry", "Finished, not delivered"],
  ["/app/colonies", "Colonies", "Unknown"],
  ["/app/planning", "Planning", "A pickup was missed."],
] as const) {
  test(`${heading} page renders and passes axe`, async ({ page }) => {
    await api(page, 200, me);
    await productionApi(page);
    await page.goto(path);
    await expect(page.getByRole("heading", { level: 1, name: heading })).toBeFocused();
    await expect(page.getByText(text).first()).toBeVisible();
    await noHorizontalScroll(page);
    await scan(page);
  });
}

test("Settings: categories, bubbles open inline and pass axe", async ({ page }) => {
  await api(page, 200, me, { offers: [{ id: "assets", scopes: ["esi-assets.read_assets.v1"] }], grants: [] });
  await page.goto("/app/settings");
  for (const name of ["Account", "EVE access", "Notifications"]) {
    await expect(page.getByRole("heading", { level: 2, name })).toBeVisible();
  }
  const bubble = page.getByRole("button", { name: "About signing out" });
  await bubble.click();
  await expect(page.getByRole("note")).toContainText("Ends this session");
  await noHorizontalScroll(page);
  await scan(page);
  await page.keyboard.press("Escape");
  await expect(page.getByRole("note")).toHaveCount(0);
  await expect(bubble).toBeFocused();
});
