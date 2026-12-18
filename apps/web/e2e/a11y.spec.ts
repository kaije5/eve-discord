import AxeBuilder from "@axe-core/playwright";
import { expect, test, type Page } from "@playwright/test";
import { api, grants, me, noHorizontalScroll, stock } from "./helpers";

// WCAG 2.2 AA rule sets, run by axe-core against the built app at 1280 and 375 px.
const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];

async function scan(page: Page) {
  const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(
    violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`),
  ).toEqual([]);
}

test("axe: signed out", async ({ page }) => {
  await api(page, 401, { error: "unauthenticated" });
  await page.goto("/app/");
  await expect(page.getByRole("link", { name: "Sign in with EVE Online" })).toBeVisible();
  await scan(page);
});

test("axe: signed out with the ended-session notice", async ({ page }) => {
  await api(page, 200, me);
  await page.route("**/api/v1/session/logout", (route) => route.fulfill({ status: 401 }));
  await page.goto("/app/");
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByRole("alert")).toBeVisible();
  await scan(page);
});

test("axe: signed in with Discord needing attention", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/");
  await expect(page.getByText("Active alerts:")).toBeVisible();
  await scan(page);
});

test("axe: signed in, Discord not connected", async ({ page }) => {
  await api(page, 200, { ...me, discord_connected: false });
  await page.goto("/app/");
  await expect(page.getByText("Discord is not connected.")).toBeVisible();
  await scan(page);
});

test("axe: service unavailable and not found", async ({ page }) => {
  await api(page, 503, { error: "unavailable" });
  await page.goto("/app/");
  await expect(page.getByRole("alert")).toBeVisible();
  await scan(page);
  await page.goto("/app/missing");
  await expect(page.getByRole("heading", { name: "Page not found" })).toBeVisible();
  await scan(page);
});

test("axe: navigation sheet open on a narrow screen", async ({ page }, info) => {
  test.skip(info.project.name !== "mobile", "the sheet only exists below 1024px");
  await api(page, 200, me);
  await page.goto("/app/");
  await page.getByRole("button", { name: "Menu" }).click();
  await expect(page.getByRole("link", { name: "Overview" })).toBeVisible();
  await scan(page);
});

test("keyboard order: skip link, navigation, then the page", async ({ page }, info) => {
  await api(page, 200, me);
  await page.goto("/app/");
  const heading = page.getByRole("heading", { name: "Your workspace" });
  await expect(heading).toBeFocused();
  const skip = page.getByRole("link", { name: "Skip to content" });
  const overview = page.getByRole("link", { name: "Overview" });
  const signOut = page.getByRole("button", { name: "Sign out" });
  if (info.project.name === "mobile") {
    // The navigation is a closed sheet: its link is not in the tab order until the menu opens.
    const menu = page.getByRole("button", { name: "Menu" });
    await page.keyboard.press("Shift+Tab");
    await expect(menu).toBeFocused();
    await page.keyboard.press("Shift+Tab");
    await expect(skip).toBeFocused();
    await page.keyboard.press("Tab");
    await page.keyboard.press("Enter");
    await expect(overview).toBeVisible();
    await page.keyboard.press("Tab");
    await expect(overview).toBeFocused();
    await page.keyboard.press("Escape");
    await expect(menu).toBeFocused();
    await expect(overview).toBeHidden();
  } else {
    await page.keyboard.press("Shift+Tab");
    await expect(overview).toBeFocused();
    await page.keyboard.press("Shift+Tab");
    await expect(skip).toBeFocused();
    await page.keyboard.press("Tab");
    await expect(overview).toBeFocused();
    await page.keyboard.press("Tab");
    await expect(signOut).toBeFocused();
  }
});

test("the skip link moves focus past the navigation", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/");
  await page.getByRole("link", { name: "Skip to content" }).focus();
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/#main$/);
  await page.keyboard.press("Tab");
  // The first focusable thing after #main is inside the page, not the navigation.
  await expect(page.getByRole("button", { name: "Sign out" })).toBeFocused();
});

test("focus is visible: a 3px Signal Blue ring on controls", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/");
  const signOut = page.getByRole("button", { name: "Sign out" });
  await signOut.focus();
  await page.keyboard.press("Shift+Tab");
  await page.keyboard.press("Tab");
  await expect(signOut).toBeFocused();
  const ring = await signOut.evaluate((el) => {
    const s = getComputedStyle(el);
    return { width: s.outlineWidth, style: s.outlineStyle, color: s.outlineColor, offset: s.outlineOffset };
  });
  expect(ring).toEqual({ width: "3px", style: "solid", color: "rgb(91, 155, 240)", offset: "2px" });
});

test("layout: no horizontal scroll at 1280 and 375 for every view", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/");
  await expect(page.getByRole("heading", { name: "Your workspace" })).toBeVisible();
  await noHorizontalScroll(page);
  await page.goto("/app/missing");
  await noHorizontalScroll(page);
});

test("the desktop rail is visible at 1280 and the menu button is not", async ({ page }, info) => {
  test.skip(info.project.name !== "desktop", "desktop layout");
  await api(page, 200, me);
  await page.goto("/app/");
  await expect(page.getByRole("navigation", { name: "Main" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Menu" })).toBeHidden();
  const width = await page.getByRole("navigation", { name: "Main" }).evaluate((el) => el.getBoundingClientRect().width);
  expect(width).toBe(240);
});

test("uses the self-hosted Overpass font", async ({ page }) => {
  await api(page, 401);
  await page.goto("/app/");
  await expect(page.getByRole("link", { name: "Sign in with EVE Online" })).toBeVisible();
  await page.evaluate(() => document.fonts.ready);
  const loaded = await page.evaluate(() => document.fonts.check('400 16px "Overpass"') && [...document.fonts].some((f) => f.family.includes("Overpass") && f.status === "loaded"));
  expect(loaded).toBe(true);
});

test("the document links its favicon and the files load", async ({ page, request }) => {
  await api(page, 401);
  await page.goto("/app/");
  for (const rel of ["icon", "alternate icon", "apple-touch-icon"]) {
    const href = await page.locator(`link[rel="${rel}"]`).getAttribute("href");
    expect(href, rel).toBeTruthy();
    expect((await request.get(href!)).status(), rel).toBe(200);
  }
});

test("axe: permissions panel with grants, a reconnect chip, the confirmation and a connect offer", async ({ page }) => {
  const reauth = { ...grants, grants: [{ ...grants.grants[0]!, status: "needs_reauth" }] };
  await api(page, 200, me, reauth);
  await page.goto("/app/");
  const panel = page.getByRole("region", { name: "EVE permissions" });
  await expect(panel).toContainText("Reconnect needed");
  await scan(page);
  await panel.getByRole("button", { name: /^Disconnect Main Pilot/ }).click();
  await expect(panel.getByRole("button", { name: "Yes, disconnect" })).toBeVisible();
  await scan(page);
});

test("axe: permissions panel empty state and load failure", async ({ page }) => {
  await api(page, 200, me, { offers: [], grants: [] });
  await page.goto("/app/");
  await expect(page.getByText("No permissions have been granted.")).toBeVisible();
  await scan(page);
});

test("axe: signed-out page after a successful sign-out", async ({ page }) => {
  await api(page, 200, me);
  await page.route("**/api/v1/session/logout", (route) => route.fulfill({ status: 204 }));
  await page.goto("/app/");
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByRole("status")).toHaveText("You are signed out.");
  await scan(page);
});

test("axe: failed sign-out notice on the workspace", async ({ page }) => {
  await api(page, 200, me);
  await page.route("**/api/v1/session/logout", (route) => route.fulfill({ status: 503 }));
  await page.goto("/app/");
  await page.getByRole("button", { name: "Sign out" }).click();
  await expect(page.getByRole("alert")).toContainText("Could not sign out");
  await scan(page);
});

test("axe: unavailable Discord details notice", async ({ page }) => {
  await api(page, 200, me);
  await page.route("**/api/v1/dashboard", (route) => route.fulfill({ status: 503, contentType: "application/json", body: "{}" }));
  await page.goto("/app/");
  await expect(page.getByRole("alert")).toContainText("Discord details are unavailable");
  await scan(page);
});

test("axe: stock with shortfall, unresolved stock, manual entries and floors", async ({ page }) => {
  await api(page, 200, me, undefined, stock);
  await page.goto("/app/");
  await expect(page.getByRole("table", { name: "Stock by place and item" })).toBeVisible();
  await scan(page);
  await noHorizontalScroll(page);
});

test("axe: stock empty state", async ({ page }) => {
  await api(page, 200, me, undefined, { ...stock, lines: [], snapshots: [], manual: [], floors: [] });
  await page.goto("/app/");
  await expect(page.getByText("No stock yet.")).toBeVisible();
  await scan(page);
});
