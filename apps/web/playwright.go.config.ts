import { defineConfig } from "@playwright/test";

// G06.2: the same web build, but served by the real Go backend (backend/internal/app,
// TestServeBrowserJourneys) with controlled upstreams (EVE SSO, ESI, Discord). Nothing answers an
// API call here except the Go application. Run with `pnpm e2e:go`; it needs TEST_POSTGRES_URL and
// TEST_REDIS_URL to name throwaway servers (docs/development/testing.md).
//
// The journeys share one server and change its state, so they run one at a time, and each project
// signs in its own pilots.
export default defineConfig({
  testDir: "e2e-go",
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 60_000,
  use: { baseURL: process.env.G062_FULL_URL ?? "http://127.0.0.1:59171" },
  webServer: {
    command: "bash e2e-go/serve.sh",
    url: `${process.env.G062_CONTROL_URL ?? "http://127.0.0.1:59172"}/control/ready`,
    reuseExistingServer: false,
    timeout: 300_000,
    stdout: "pipe",
    stderr: "pipe",
  },
  projects: [
    { name: "desktop", use: { browserName: "chromium", viewport: { width: 1280, height: 800 } } },
    { name: "mobile", use: { browserName: "chromium", viewport: { width: 375, height: 667 }, hasTouch: true } },
  ],
});
