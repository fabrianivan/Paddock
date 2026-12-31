// End-to-end tests against the group demo (dev/demo_group.py): real server, stand-in Jira,
// GitHub and sign-in, dry-run agent. Uses the Chrome already on the machine.
import { defineConfig, devices } from "@playwright/test";

const BASE = process.env.ALCHEMICA_E2E_URL ?? "http://127.0.0.1:21399";
const sizes = { phone: { width: 375, height: 812 }, pane: { width: 636, height: 900 }, desktop: { width: 1440, height: 900 } };

export default defineConfig({
  testDir: "./e2e",
  timeout: 60_000,
  fullyParallel: false,
  workers: 1,
  reporter: [["list"]],
  use: { baseURL: BASE, channel: "chrome", trace: "retain-on-failure" },
  projects: Object.entries(sizes).flatMap(([name, viewport]) =>
    (["light", "dark"] as const).map((colorScheme) => ({
      name: `${name}-${colorScheme}`,
      use: { ...devices["Desktop Chrome"], channel: "chrome", viewport, colorScheme },
    })),
  ),
  webServer: process.env.ALCHEMICA_E2E_URL
    ? undefined
    : { command: "../.venv/bin/python ../dev/demo_group.py ..", url: `${BASE}/api/health`, reuseExistingServer: true, timeout: 60_000 },
});
