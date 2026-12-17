import { defineConfig } from "@playwright/test";

// Runs against the production build (`pnpm build`) served by `vite preview`. The API is answered
// by the tests themselves; the real server side is covered by the Rust tests.
export default defineConfig({
  testDir: "e2e",
  fullyParallel: true,
  retries: 0,
  use: { baseURL: "http://127.0.0.1:4173" },
  webServer: {
    command: "pnpm preview",
    url: "http://127.0.0.1:4173/app/",
    reuseExistingServer: false,
  },
  projects: [
    { name: "desktop", use: { browserName: "chromium", viewport: { width: 1280, height: 800 } } },
    { name: "mobile", use: { browserName: "chromium", viewport: { width: 375, height: 667 }, hasTouch: true } },
  ],
});
