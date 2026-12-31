import { expect, test, type Page } from "@playwright/test";

const signIn = (page: Page, who: string, next = "/") => page.goto(`/demo-login?who=${who}&next=${encodeURIComponent(next)}`);

// every page: no CSP violations or script errors, and nothing wider than the screen
function watchConsole(page: Page) {
  const errors: string[] = [];
  page.on("console", (m) => m.type() === "error" && !m.text().includes("ERR_INCOMPLETE_CHUNKED_ENCODING") && errors.push(m.text()));
  page.on("pageerror", (e) => errors.push(String(e)));
  return errors;
}
async function fitsTheScreen(page: Page) {
  const [sw, w] = await page.evaluate(() => [document.documentElement.scrollWidth, window.innerWidth]);
  expect(sw).toBeLessThanOrEqual(w);
}

test("signed out: the sign-in page", async ({ page }) => {
  const errors = watchConsole(page);
  await page.goto("/");
  await expect(page.getByRole("link", { name: /Sign in with/ })).toBeVisible();
  await fitsTheScreen(page);
  expect(errors).toEqual([]);
});

test("build a ticket, follow it live, approve it", async ({ page }, info) => {
  const errors = watchConsole(page);
  const phone = (page.viewportSize()?.width ?? 1000) < 768;
  await signIn(page, "alice@alchemica.demo");
  await expect(page.getByRole("heading", { name: "Your work" })).toBeVisible();
  await fitsTheScreen(page);

  // a fresh ad-hoc task through the command bar, so every run starts its own job
  const bar = page.getByRole("textbox", { name: "Tell alchemica what to do" });
  await bar.fill(`task api: e2e ${info.project.name} ${Date.now()}`);
  await bar.press("Enter");
  await expect(page).toHaveURL(/\/jobs\/[0-9a-f]+$/);
  await expect(page.getByRole("button", { name: /Approve & open a PR/ })).toBeVisible({ timeout: 45_000 });
  await expect(page.getByText("Changes ready")).toBeVisible();

  await page.getByRole("tab", { name: /Changes/ }).click();
  await expect(page.getByText(/file(s)? changed/)).toBeVisible();
  await page.getByRole("tab", { name: "Activity" }).click();

  await page.getByRole("button", { name: /Approve & open a PR/ }).click();
  await expect(page.getByRole("link", { name: /Pull request/ }).first()).toBeVisible({ timeout: 30_000 });
  await fitsTheScreen(page);

  if (phone) {
    await page.getByRole("button", { name: "Back" }).click();
    await expect(page).toHaveURL(/\/$/);
  }
  expect(errors).toEqual([]);
});

test("settings: notifications and automatic starts", async ({ page }) => {
  const errors = watchConsole(page);
  await signIn(page, "gina@alchemica.demo", "/settings");
  for (const name of ["Profile", "Connected accounts", "This month", "Notifications & automation", "Sessions"]) {
    await expect(page.getByRole("heading", { name })).toBeVisible();
  }
  const auto = page.getByRole("switch", { name: /Start jobs for me automatically/ });
  const before = await auto.isChecked();
  page.once("dialog", (d) => d.accept());
  await auto.click({ force: true });
  await expect(page.getByRole("status").filter({ hasText: "Saved" })).toBeVisible();
  expect(await auto.isChecked()).toBe(!before);
  if (!before) await auto.click({ force: true }); // back as it was
  await fitsTheScreen(page);
  expect(errors).toEqual([]);
});

test("admin: every tab", async ({ page }) => {
  const errors = watchConsole(page);
  await signIn(page, "gina@alchemica.demo", "/admin");
  await expect(page.getByText(/Spent in/)).toBeVisible();
  for (const [tab, check] of [
    ["People", "Everyone who has signed in"],
    ["Jobs", "Every job in the companies"],
    ["Audit log", "Who did what"],
    ["Integrations", "Recent webhook deliveries"],
  ] as const) {
    await page.getByRole("tab", { name: tab }).click();
    await expect(page.getByText(check).first()).toBeVisible();
    await fitsTheScreen(page);
  }
  await page.goBack();
  await expect(page).toHaveURL(/\/admin\/audit$/);
  expect(errors).toEqual([]);
});

test("someone who isn't an admin can't open the admin page", async ({ page }) => {
  await signIn(page, "alice@alchemica.demo", "/admin");
  await expect(page).toHaveURL(/\/$/);
});

test("installable: manifest, service worker, offline page", async ({ page }) => {
  const errors = watchConsole(page);
  await signIn(page, "alice@alchemica.demo");
  await expect(page.getByRole("heading", { name: "Your work" })).toBeVisible();
  const manifest = await page.evaluate(async () => {
    const link = document.querySelector<HTMLLinkElement>('link[rel="manifest"]')!.href;
    return (await fetch(link)).json();
  });
  expect(manifest).toMatchObject({ start_url: "/", scope: "/", display: "standalone" });
  const scope = await page.evaluate(async () => (await navigator.serviceWorker.ready).scope);
  expect(new URL(scope).pathname).toBe("/");
  const offline = await page.request.get("/static/app/offline.html");
  expect(offline.ok()).toBeTruthy();
  // this page's build is the server's build: no "reload" banner
  await expect(page.getByText("alchemica was updated")).toHaveCount(0);
  expect(errors).toEqual([]);
});
