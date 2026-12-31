/// <reference types="vitest/config" />
import { fileURLToPath } from "node:url";
import tailwind from "@tailwindcss/vite";
import react from "@vitejs/plugin-react";
import { defineConfig, type Plugin } from "vite";

const here = (p: string) => fileURLToPath(new URL(p, import.meta.url));
// `npm run dev` talks to a running alchemica (the demo by default: .claude/launch.json)
const backend = process.env.ALCHEMICA_DEV_BACKEND ?? "http://127.0.0.1:21399";

// One id per build: the server reports it (build.json), and an open app compares it with its own
// to offer a reload after an upgrade.
const BUILD_ID = `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
const buildInfo = (): Plugin => ({
  name: "alchemica-build-info",
  apply: "build",
  generateBundle() {
    this.emitFile({ type: "asset", fileName: "build.json", source: JSON.stringify({ id: BUILD_ID }) });
  },
});

export default defineConfig(({ command }) => ({
  plugins: [react(), tailwind(), buildInfo()],
  define: { __BUILD_ID__: JSON.stringify(command === "build" ? BUILD_ID : "dev") },
  // built files are served by alchemica under /static/app/
  base: command === "build" ? "/static/app/" : "/",
  resolve: { alias: { "@": here("./src") } },
  build: {
    outDir: here("../alchemica/static/app"),
    emptyOutDir: true,
    rollupOptions: { input: { app: here("./index.html"), login: here("./login.html"), handoff: here("./handoff.html"), offline: here("./offline.html") } },
  },
  server: {
    port: 5173,
    proxy: Object.fromEntries(["/api", "/auth", "/connect", "/demo-login"].map((p) => [p, { target: backend }])),
  },
  test: { environment: "jsdom", include: ["src/**/*.test.{ts,tsx}"] },
}));
