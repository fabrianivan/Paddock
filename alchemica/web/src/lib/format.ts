import { clsx, type ClassValue } from "clsx";
import { twMerge } from "tailwind-merge";

export const cn = (...v: ClassValue[]) => twMerge(clsx(v));

const usd = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" });
const usdWhole = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 0 });

/** $1,234.56; `exact` keeps cents on big numbers too. Small non-zero amounts never show as $0.00. */
export function money(v: number | null | undefined, exact = false): string {
  const n = v ?? 0;
  if (n > 0 && n < 0.01) return "<$0.01";
  return !exact && n >= 1000 ? usdWhole.format(n) : usd.format(n);
}

export const count = (n: number | null | undefined) => (n ?? 0).toLocaleString("en-US");

export function ago(ts: number | string | null | undefined): string {
  if (!ts) return "never";
  const t = typeof ts === "string" ? Date.parse(ts) / 1000 : ts;
  const s = Math.max(0, Date.now() / 1000 - t);
  if (s < 45) return "just now";
  if (s < 3600) return `${Math.round(s / 60)}m ago`;
  if (s < 86400) return `${Math.round(s / 3600)}h ago`;
  if (s < 86400 * 30) return `${Math.round(s / 86400)}d ago`;
  return new Date(t * 1000).toLocaleDateString(undefined, { month: "short", day: "numeric", year: "numeric" });
}

export const fullTime = (ts: number | null | undefined) => (ts ? new Date(ts * 1000).toLocaleString() : "");
export const clock = (ts: number) => new Date(ts * 1000).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });

export function duration(sec: number): string {
  const s = Math.max(0, Math.round(sec));
  const m = Math.floor(s / 60);
  if (m >= 60) return `${Math.floor(m / 60)}h ${String(m % 60).padStart(2, "0")}m`;
  return m ? `${m}m ${String(s % 60).padStart(2, "0")}s` : `${s}s`;
}

export const statusLabel = (s: string | null | undefined) => (s || "").replace(/_/g, " ");

export function monthName(label: string): string {
  const [y, m] = label.split("-").map(Number);
  return new Date(Date.UTC(y, m - 1, 1)).toLocaleDateString("en-US", { month: "long", year: "numeric", timeZone: "UTC" });
}

export function shiftMonth(label: string, delta: number): string {
  const [y, m] = label.split("-").map(Number);
  const d = new Date(Date.UTC(y, m - 1 + delta, 1));
  return `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, "0")}`;
}

export const thisMonth = () => new Date().toISOString().slice(0, 7);

export const initial = (name: string) => (name.trim()[0] || "?").toUpperCase();

/** A link we may open: http(s) only. */
export const safeUrl = (url: string | null | undefined) => (url && /^https?:\/\//i.test(url) ? url : undefined);

export const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

export const storage = {
  get(key: string): string | null {
    try {
      return window.localStorage.getItem(key);
    } catch {
      return null;
    }
  },
  set(key: string, value: string) {
    try {
      window.localStorage.setItem(key, value);
    } catch {
      /* private mode: fine */
    }
  },
};
