import AxeBuilder from "@axe-core/playwright";
import { expect, type APIRequestContext, type Browser, type BrowserContext, type Page, type TestInfo } from "@playwright/test";

// What the Go side of the journeys offers (backend/internal/app/browser_journeys_test.go). The
// control server does only what an upstream would do (who signs in next, what EVE says) and counts
// rows to prove an effect; every browser action goes through the real routes.
export const FULL = process.env.G062_FULL_URL ?? "http://127.0.0.1:59171";
export const OFF = process.env.G062_OFF_URL ?? "http://127.0.0.1:59173";
export const CONTROL = process.env.G062_CONTROL_URL ?? "http://127.0.0.1:59172";

export type World = "full" | "off";
const base = (w: World) => (w === "full" ? FULL : OFF);

/** Each project signs in its own pilots, so the two viewports never share a workspace. */
export function pilotId(info: TestInfo, n: number): number {
  return (info.project.name === "mobile" ? 92_000_000 : 91_000_000) + n + info.repeatEachIndex * 1000;
}

export const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"];

export async function expectNoAxeViolations(page: Page) {
  const { violations } = await new AxeBuilder({ page }).withTags(TAGS).analyze();
  expect(violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(" ")).join(", ")}`)).toEqual([]);
}

export async function seed(request: APIRequestContext, world: World, scenario: string, workspace: string, character: number) {
  const r = await request.post(`${CONTROL}/control/seed?world=${world}`, { data: { scenario, workspace, character } });
  expect(r.status(), await r.text()).toBe(200);
}

export async function count(request: APIRequestContext, world: World, table: string, workspace: string): Promise<number> {
  const r = await request.get(`${CONTROL}/control/count?world=${world}&table=${table}&workspace=${workspace}`);
  expect(r.status(), await r.text()).toBe(200);
  return ((await r.json()) as { count: number }).count;
}

export type Me = {
  workspace: { id: string };
  characters: { id: string; name: string }[];
  csrf_token: string;
  modules: Record<string, boolean>;
};

/** A browser of its own: cookies are per host, not per port, so each world and pilot gets a context. */
export async function newBrowser(browser: Browser, world: World, info: TestInfo): Promise<{ context: BrowserContext; page: Page }> {
  const context = await browser.newContext({
    baseURL: base(world),
    viewport: info.project.use.viewport ?? undefined,
    hasTouch: info.project.use.hasTouch,
  });
  return { context, page: await context.newPage() };
}

/** The whole browser sign-in: the SSO link on the welcome page, the controlled EVE login, the callback. */
export async function signIn(page: Page, request: APIRequestContext, world: World, character: number, name: string): Promise<Me> {
  const next = await request.post(`${CONTROL}/control/next-login?world=${world}`, { data: { character, name } });
  expect(next.status()).toBe(200);
  await page.goto(`${base(world)}/app/`);
  await page.getByRole("link", { name: "Sign in with EVE Online" }).click();
  await expect(page.getByRole("heading", { level: 1, name: "Today" })).toBeVisible();
  return me(page);
}

export async function me(page: Page): Promise<Me> {
  return page.evaluate(async () => (await (await fetch("/api/v1/me", { credentials: "same-origin" })).json()) as Me);
}

/** One same-origin call the way the page makes it: cookie, Origin (the browser adds it) and the anti-forgery token. */
export async function call(page: Page, csrf: string, method: string, path: string, body?: unknown): Promise<{ status: number; text: string }> {
  return page.evaluate(
    async ([m, p, b, token]) => {
      const r = await fetch(p as string, {
        method: m as string,
        credentials: "same-origin",
        headers: { "X-CSRF-Token": token as string, ...(b ? { "Content-Type": "application/json" } : {}) },
        body: b ? (b as string) : undefined,
      });
      return { status: r.status, text: await r.text() };
    },
    [method, path, body === undefined ? "" : JSON.stringify(body), csrf],
  );
}

export async function noHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBeLessThanOrEqual(0);
}

/** On a phone the module links sit behind the Menu button. */
export async function goTo(page: Page, info: TestInfo, link: string) {
  if (info.project.name === "mobile") await page.getByRole("button", { name: "Menu" }).click();
  await page.getByRole("link", { name: link, exact: true }).first().click();
}

/**
 * The page only follows an https consent address, and the controlled EVE login is plain http on
 * loopback. This changes the transport and nothing else: the real response of the Go backend is
 * passed on with its address made https, and the browser's request to that address is answered by
 * the controlled login over http (its redirect back to the application is passed on untouched).
 */
export async function followConsentOverLoopback(page: Page) {
  await page.route("**/api/v1/grants", async (route) => {
    if (route.request().method() !== "POST") return route.continue();
    const res = await route.fetch();
    const body = (await res.json()) as { authorize_url?: string };
    await route.fulfill({ response: res, json: { ...body, authorize_url: body.authorize_url?.replace("http://", "https://") } });
  });
  await page.route("https://127.0.0.1:*/**", async (route) => {
    const res = await route.fetch({ url: route.request().url().replace("https://", "http://"), maxRedirects: 0 });
    await route.fulfill({ response: res });
  });
}
