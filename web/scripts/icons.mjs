// Renders the app icons from src/assets/icon.svg with the local Chrome (Playwright):
// PWA icons, Apple touch icon, a maskable icon, a notification badge, and the 1024 px source
// for the desktop app (`tauri icon` makes .icns / .ico from it).
import { chromium } from "@playwright/test";
import { readFileSync, mkdirSync } from "node:fs";

const svg = readFileSync(new URL("../src/assets/icon.svg", import.meta.url), "utf8");
const out = (p) => new URL(`../${p}`, import.meta.url).pathname;
mkdirSync(out("public/icons"), { recursive: true });
mkdirSync(out("../desktop/src-tauri/icons"), { recursive: true });

const browser = await chromium.launch({ channel: "chrome" });
const page = await browser.newPage();
async function render(file, size, { pad = 0, bg = "transparent", mono = false } = {}) {
  const inner = size - pad * 2;
  const art = mono
    ? `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="${inner}" height="${inner}"><path d="M26 14h12M28 14v12L17.5 44.5A4 4 0 0 0 21 50.5h22a4 4 0 0 0 3.5-6L36 26V14" fill="none" stroke="#000" stroke-width="4.5" stroke-linecap="round" stroke-linejoin="round"/></svg>`
    : svg.replace("<svg ", `<svg width="${inner}" height="${inner}" `);
  await page.setViewportSize({ width: size, height: size });
  await page.setContent(`<html><body style="margin:0;background:${bg};display:grid;place-items:center;width:${size}px;height:${size}px">${art}</body></html>`);
  await page.screenshot({ path: out(file), omitBackground: bg === "transparent" });
}
await render("public/icons/icon-192.png", 192);
await render("public/icons/icon-512.png", 512);
await render("public/icons/maskable-512.png", 512, { pad: 72, bg: "#5b3be0" }); // the safe zone: 80% circle
await render("public/icons/apple-touch-icon.png", 180, { pad: 0, bg: "#ffffff" });
await render("public/icons/badge-96.png", 96, { pad: 8, mono: true }); // Android status bar: one color
await render("../desktop/src-tauri/app-icon.png", 1024, { pad: 64 });
await browser.close();
console.log("icons written");
