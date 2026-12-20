import { expect, test } from "@playwright/test";
import { api, me, noHorizontalScroll, stock } from "./helpers";

test("stock: figures, words for shortfall and unresolved, and a screen-width table", async ({ page }) => {
  await api(page, 200, me, undefined, stock);
  await page.goto("/app/logistics/stock");
  const table = page.getByRole("table", { name: "Stock by place and item" });
  await expect(table.locator("tbody tr")).toHaveCount(2);
  await expect(table).toContainText("Short by 500");
  await expect(table).toContainText("40 unresolved");
  await expect(table).toContainText("Unknown place 1030000000001");
  await noHorizontalScroll(page);
});

test("stock: a manual entry is validated in the browser, then sent with the token", async ({ page }) => {
  await api(page, 200, me, undefined, stock);
  let sent: { token?: string; body?: string } = {};
  await page.route("**/api/v1/stock/manual", (route) => {
    sent = { token: route.request().headers()["x-csrf-token"], body: route.request().postData() ?? "" };
    return route.fulfill({ status: 200, contentType: "application/json", body: "{}" });
  });
  await page.goto("/app/logistics/stock");
  const form = page.getByRole("form", { name: "Add manual stock" });
  await form.getByLabel("Place id").fill("60003760");
  await form.getByLabel("Item type id").fill("34");
  await form.getByLabel("Quantity").fill("0");
  await form.getByRole("button", { name: "Add manual stock" }).click();
  await expect(form.getByRole("alert")).toContainText("whole number");
  expect(sent.token).toBeUndefined();
  await form.getByLabel("Quantity").fill("12");
  await form.getByRole("button", { name: "Add manual stock" }).click();
  await expect.poll(() => sent.token).toBe(me.csrf_token);
  expect(JSON.parse(sent.body ?? "{}")).toEqual({ location_id: "60003760", type_id: 34, quantity: 12 });
});

test("stock: the form is reachable and usable by keyboard", async ({ page }) => {
  await api(page, 200, me, undefined, stock);
  await page.goto("/app/logistics/stock");
  const place = page.getByRole("form", { name: "Add manual stock" }).getByLabel("Place id");
  await place.focus();
  await page.keyboard.type("60003760");
  await page.keyboard.press("Tab");
  await expect(page.getByRole("form", { name: "Add manual stock" }).getByLabel("Item type id")).toBeFocused();
});
