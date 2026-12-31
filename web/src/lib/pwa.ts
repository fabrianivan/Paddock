// The installable app: the service worker, the install prompt, and push notifications.
import { useSyncExternalStore } from "react";

// ---- where we're running ------------------------------------------------------------------------

export const isDesktopShell = () => navigator.userAgent.includes("alchemica-desktop");
export const isStandalone = () =>
  window.matchMedia("(display-mode: standalone)").matches || (navigator as Navigator & { standalone?: boolean }).standalone === true;
export const isIOS = () => /iPhone|iPad|iPod/.test(navigator.userAgent) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
export const isSafari = () => /Safari\//.test(navigator.userAgent) && !/Chrome\/|Chromium\/|Edg\//.test(navigator.userAgent);

/** "Chrome on macOS": how a device is named in your list of devices. */
export function deviceLabel(ua = navigator.userAgent): string {
  const browser = /Edg\//.test(ua) ? "Edge" : /Firefox\//.test(ua) ? "Firefox" : /Chrome\//.test(ua) ? "Chrome" : /Safari\//.test(ua) ? "Safari" : "Browser";
  const os = /iPhone|iPad|iPod/.test(ua) ? "iOS" : /Android/.test(ua) ? "Android" : /Mac OS X|Macintosh/.test(ua) ? "macOS" : /Windows/.test(ua) ? "Windows" : /Linux/.test(ua) ? "Linux" : "";
  return os ? `${browser} on ${os}` : browser;
}

// ---- the service worker -------------------------------------------------------------------------

export async function registerServiceWorker(): Promise<ServiceWorkerRegistration | null> {
  if (!("serviceWorker" in navigator) || isDesktopShell()) return null;
  try {
    const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
    window.setInterval(() => void reg.update().catch(() => {}), 30 * 60_000);
    return reg;
  } catch {
    return null; // not a secure context, or blocked: the app works the same, just not offline
  }
}

// ---- "Install the app" --------------------------------------------------------------------------

interface InstallPromptEvent extends Event {
  prompt: () => Promise<void>;
  userChoice: Promise<{ outcome: "accepted" | "dismissed" }>;
}
let deferred: InstallPromptEvent | null = null;
const listeners = new Set<() => void>();
const changed = () => listeners.forEach((fn) => fn());

window.addEventListener("beforeinstallprompt", (e) => {
  e.preventDefault(); // we offer it in the menu instead of the browser's own bar
  deferred = e as InstallPromptEvent;
  changed();
});
window.addEventListener("appinstalled", () => {
  deferred = null;
  changed();
});

export type InstallWay = "prompt" | "ios" | "safari-mac" | null;

function installWay(): InstallWay {
  if (isStandalone() || isDesktopShell()) return null;
  if (deferred) return "prompt";
  if (isIOS()) return "ios";
  if (isSafari()) return "safari-mac";
  return null;
}

export function useInstall(): { way: InstallWay; install: () => Promise<boolean> } {
  const way = useSyncExternalStore(
    (cb) => {
      listeners.add(cb);
      return () => listeners.delete(cb);
    },
    installWay,
    () => null,
  );
  const install = async () => {
    if (!deferred) return false;
    const e = deferred;
    deferred = null;
    await e.prompt();
    const { outcome } = await e.userChoice;
    changed();
    return outcome === "accepted";
  };
  return { way, install };
}

// ---- push notifications ---------------------------------------------------------------------------

export const pushSupported = () => "serviceWorker" in navigator && "PushManager" in window && "Notification" in window && !isDesktopShell();

function keyBytes(base64url: string): Uint8Array<ArrayBuffer> {
  const pad = "=".repeat((4 - (base64url.length % 4)) % 4);
  const raw = atob((base64url + pad).replace(/-/g, "+").replace(/_/g, "/"));
  return Uint8Array.from(raw, (c) => c.charCodeAt(0));
}

export async function sha256Hex(text: string): Promise<string> {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return [...new Uint8Array(digest)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

export async function currentSubscription(): Promise<PushSubscription | null> {
  if (!pushSupported()) return null;
  const reg = await navigator.serviceWorker.getRegistration("/");
  return reg ? reg.pushManager.getSubscription() : null;
}

/** Ask for permission and subscribe this browser. Throws with a reason people can act on. */
export async function subscribe(publicKey: string): Promise<PushSubscription> {
  if (!pushSupported()) throw new Error(isIOS() ? "On iPhone and iPad, add alchemica to your Home Screen first, then turn this on from there." : "This browser can't show notifications.");
  const permission = await Notification.requestPermission();
  if (permission !== "granted") throw new Error("Notifications are blocked for this site. Allow them in your browser's site settings, then try again.");
  const reg = (await navigator.serviceWorker.getRegistration("/")) || (await registerServiceWorker());
  if (!reg) throw new Error("This browser couldn't start alchemica's service worker.");
  await navigator.serviceWorker.ready;
  const existing = await reg.pushManager.getSubscription();
  if (existing) return existing;
  return reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: keyBytes(publicKey) });
}
