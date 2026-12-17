import react from "@vitejs/plugin-react";
import { defineConfig } from "vitest/config";

// The app lives under /app/ on the companion's origin; the API is /api/v1 on the same origin.
export default defineConfig({
  base: "/app/",
  plugins: [react()],
  build: { outDir: "dist", sourcemap: false, target: "es2022" },
  test: {
    environment: "jsdom",
    globals: true,
    setupFiles: ["./src/test-setup.ts"],
    include: ["src/**/*.test.{ts,tsx}"],
  },
});
