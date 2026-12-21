import AxeBuilder from "@axe-core/playwright";
import { expect, test } from "@playwright/test";
import { api, me, noHorizontalScroll, tripDetail, tripList, tripsApi } from "./helpers";

const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];

async function openTrip(page: import("@playwright/test").Page) {
  await api(page, 200, me);
  await tripsApi(page, tripList, tripDetail);
  await page.goto("/app/logistics/trips");
  await page.getByRole("button", { name: /Jita run/ }).click();
  await expect(page.getByRole("heading", { name: /Jita run/ })).toBeVisible();
}

test("trips: shows a clear notice when the server has logistics off", async ({ page }) => {
  await api(page, 200, me);
  await tripsApi(page);
  await page.goto("/app/logistics/trips");
  await expect(page.getByRole("heading", { name: "Trips" })).toBeVisible();
  await expect(page.getByRole("status")).toContainText("turned off on this server");
});

test("trips: manifest, return shopping list, stale exit and custody history fit the screen", async ({ page }) => {
  await openTrip(page);
  await expect(page.getByRole("table", { name: "Outbound manifest" })).toBeVisible();
  await expect(page.getByRole("region", { name: "Return shopping list" })).toContainText("build A: 30");
  await expect(page.getByText("Stale", { exact: true })).toBeVisible();
  await expect(page.getByRole("table", { name: "Custody history" })).toContainText("Discord");
  await noHorizontalScroll(page);
});

test("trips: a delivery sends the totals and the token, never only a click", async ({ page }) => {
  await openTrip(page);
  let sent: { token?: string; body?: string } = {};
  await page.route("**/api/v1/trip-lines/*/deliver", (route) => {
    sent = { token: route.request().headers()["x-csrf-token"], body: route.request().postData() ?? "" };
    return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(tripDetail) });
  });
  await page.getByLabel("Delivered total for Tritanium", { exact: true }).first().fill("20");
  await page.getByRole("button", { name: "Deliver Tritanium" }).first().click();
  await expect.poll(() => sent.token).toBe(me.csrf_token);
  expect(JSON.parse(sent.body ?? "{}")).toEqual({ expected: 0, target: 20 });
});

test("trips: a form is usable by keyboard", async ({ page }) => {
  await openTrip(page);
  const name = page.getByRole("form", { name: "Add hold" }).getByLabel("Hold name");
  await name.focus();
  await page.keyboard.type("Hauler");
  await page.keyboard.press("Tab");
  await expect(page.getByRole("form", { name: "Add hold" }).getByLabel("Capacity (m³)")).toBeFocused();
});

test("axe: trip list and trip detail", async ({ page }) => {
  await api(page, 200, me);
  await tripsApi(page, tripList, tripDetail);
  await page.goto("/app/logistics/trips");
  await expect(page.getByRole("button", { name: /Jita run/ })).toBeVisible();
  const list = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(list.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
  await page.getByRole("button", { name: /Jita run/ }).click();
  await expect(page.getByRole("heading", { name: /Jita run/ })).toBeVisible();
  const detail = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(detail.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
});
