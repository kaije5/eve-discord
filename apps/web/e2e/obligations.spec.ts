import AxeBuilder from "@axe-core/playwright";
import { expect, test } from "@playwright/test";
import { api, me, noHorizontalScroll, obligations } from "./helpers";

test("obligations: words for state, estimate limits and manual review, in a screen-width table", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, obligations);
  await page.goto("/app/logistics/obligations");
  const table = page.getByRole("table", { name: "Obligations" });
  await expect(table.locator("tbody tr")).toHaveCount(2);
  await expect(table).toContainText("In progress");
  await expect(table).toContainText("Acceptance records disagree");
  await expect(table).toContainText("You pay 1,234,567.89 ISK");
  await expect(table).toContainText("Priced 30 of 100");
  await expect(table).toContainText("Sealed package");
  await expect(page.getByText("Reminders are switched off.")).toBeVisible();
  await expect(page.getByText(/nothing is transferred for you/i)).toBeVisible();
  await noHorizontalScroll(page);
});

test("obligations: shows a clear notice when the module is off", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/logistics/obligations");
  await expect(page.getByRole("heading", { name: "Contracts and obligations" })).toBeVisible();
  await expect(page.getByRole("status")).toContainText("turned off on this server");
});

test("obligations: review is sent with the token and the version that was shown", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, obligations);
  let sent: { token?: string; body?: string } = {};
  await page.route("**/api/v1/obligations/*/acknowledge", (route) => {
    sent = { token: route.request().headers()["x-csrf-token"], body: route.request().postData() ?? "" };
    return route.fulfill({ status: 204 });
  });
  await page.goto("/app/logistics/obligations");
  await page.getByRole("button", { name: "Mark reviewed: hand-off" }).click();
  await expect.poll(() => sent.token).toBe(me.csrf_token);
  expect(JSON.parse(sent.body ?? "{}")).toEqual({ version: 2 });
});

test("obligations: the form is checked in the browser, then sent, and works by keyboard", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, obligations);
  let sent: string | undefined;
  await page.route("**/api/v1/obligations/manual", (route) => {
    sent = route.request().postData() ?? "";
    return route.fulfill({ status: 200, contentType: "application/json", body: "{}" });
  });
  await page.goto("/app/logistics/obligations");
  const form = page.getByRole("form", { name: "Add a manual obligation" });
  await form.getByRole("button", { name: "Add obligation" }).click();
  await expect(form.getByRole("alert")).toContainText("title");
  expect(sent).toBeUndefined();
  await form.getByLabel("Title").focus();
  await page.keyboard.type("freight");
  await form.getByLabel("Volume (m³)").fill("100");
  await form.getByRole("button", { name: "Add obligation" }).click();
  await expect.poll(() => sent).toBeDefined();
  expect(JSON.parse(sent ?? "{}")).toMatchObject({ kind: "courier", title: "freight", volume_m3: "100" });
});

test("axe: obligations with data and the form", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, obligations);
  await page.goto("/app/logistics/obligations");
  await expect(page.getByRole("table", { name: "Obligations" })).toBeVisible();
  const { violations } = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"])
    .analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
});

test("axe: the item exchange form with an item row", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, { ...obligations, obligations: [] });
  await page.goto("/app/logistics/obligations");
  await page.getByLabel("Kind").selectOption("item_exchange");
  await expect(page.getByLabel("Item type id 1")).toBeVisible();
  const { violations } = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"])
    .analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
});
