import AxeBuilder from "@axe-core/playwright";
import { expect, test } from "@playwright/test";
import { api, finance, me, noHorizontalScroll } from "./helpers";

const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];

test("finance: navigates from menubar, separates realized and unresolved sales, no horizontal scroll", async ({
  page,
}, info) => {
  await api(page, 200, me, undefined, undefined, undefined, finance);
  await page.goto("/app/settings");
  await expect(page.getByRole("heading", { name: "Settings" })).toBeVisible();

  if (info.project.name === "mobile") {
    await page.getByRole("button", { name: "Menu" }).click();
    await page.getByRole("link", { name: "Finance" }).click();
  } else {
    await page.getByRole("link", { name: "Finance" }).click();
  }

  await expect(page).toHaveURL(/\/app\/finance$/);
  const heading = page.getByRole("heading", { level: 1, name: "Finance" });
  await expect(heading).toBeVisible();
  await expect(heading).toBeFocused();

  const unresolved = page.getByRole("table", { name: "Unresolved sales" });
  await expect(unresolved).toContainText("Fees unreconciled");
  await expect(unresolved).toContainText("1,000.00 ISK");

  const realized = page.getByRole("table", { name: "Realized sales" });
  await expect(realized).toContainText("Realized");
  await expect(realized).toContainText("110.00 ISK");
  await expect(realized).toContainText("Imported from wallet");

  await expect(page.getByRole("table", { name: "Purchases" })).toContainText("60 / 100");
  await expect(page.getByRole("table", { name: "Transfers" })).toContainText("500,000.00 ISK");
  await noHorizontalScroll(page);
});

test("finance: shows a clear notice when the module is off (404)", async ({ page }) => {
  await api(page, 200, me);
  await page.goto("/app/finance");
  await expect(page.getByRole("heading", { level: 1, name: "Finance" })).toBeVisible();
  await expect(page.getByRole("status")).toContainText("turned off on this server");
  await noHorizontalScroll(page);
});

test("finance: fee update sends CSRF token and version, and handles 409 conflict", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, undefined, finance);
  let sent: { token?: string; body?: string } = {};
  await page.route("**/api/v1/finance/sales/*/fees", (route) => {
    sent = { token: route.request().headers()["x-csrf-token"], body: route.request().postData() ?? "" };
    return route.fulfill({ status: 409, contentType: "application/json", body: '{"error":"conflict"}' });
  });

  await page.goto("/app/finance");
  const unresolved = page.getByRole("table", { name: "Unresolved sales" });
  await unresolved.getByRole("button", { name: /enter fees for sale of type 35/i }).click();
  await unresolved.getByLabel(/fees \(isk\) for sale of type 35/i).fill("3.20");
  await unresolved.getByRole("button", { name: "Save fees" }).click();

  await expect.poll(() => sent.token).toBe(me.csrf_token);
  expect(JSON.parse(sent.body ?? "{}")).toEqual({ fees: "3.20", version: 1 });
  await expect(page.getByRole("alert")).toContainText("That record changed");
});

test("finance: manual sale form validates in the browser and submits with CSRF token", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, undefined, finance);
  let sent: { token?: string; body?: string } | undefined;
  await page.route("**/api/v1/finance/sales", (route) => {
    sent = { token: route.request().headers()["x-csrf-token"], body: route.request().postData() ?? "" };
    return route.fulfill({ status: 200, contentType: "application/json", body: '{"id":"11111111111111111111111111111111"}' });
  });

  await page.goto("/app/finance");
  const form = page.getByRole("form", { name: "Add a manual sale" });
  await form.getByRole("button", { name: "Add sale" }).click();
  await expect(form.getByRole("alert")).toContainText("type id");
  expect(sent).toBeUndefined();

  await form.getByLabel("Item type id").fill("34");
  await form.getByLabel("Quantity").fill("25");
  await form.getByLabel("Unit price (ISK)").fill("9.75");
  await form.getByRole("button", { name: "Add sale" }).click();

  await expect.poll(() => sent).toBeDefined();
  expect(sent?.token).toBe(me.csrf_token);
  expect(JSON.parse(sent?.body ?? "{}")).toMatchObject({
    type_id: 34,
    quantity: 25,
    unit_price: "9.75",
    fees: null,
  });
});

test("axe: finance page with realized, unresolved, purchases, transfers and forms", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, undefined, finance);
  await page.goto("/app/finance");
  await expect(page.getByRole("table", { name: "Realized sales" })).toBeVisible();
  const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
});

test("axe: finance empty state with imports off", async ({ page }) => {
  await api(page, 200, me, undefined, undefined, undefined, {
    ...finance,
    sales: [],
    lots: [],
    transfers: [],
    sources: [],
    realized_total: "0",
    unresolved_gross: "0",
    unresolved_sales: 0,
    unsold_cost: "0",
    unsold_cost_unknown_quantity: "0",
    imports_enabled: false,
  });
  await page.goto("/app/finance");
  await expect(page.getByText(/wallet imports are switched off/i)).toBeVisible();
  const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
});
