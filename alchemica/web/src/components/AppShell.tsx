// The frame around every page: header, account menu, and the banners that matter everywhere.
import { useQuery } from "@tanstack/react-query";
import { CircleExclamationPoint, Download, LogOut, RefreshCw, Settings, Shield, Smartphone, WifiOff, X } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { useAccounts, useConfig, useMe, useWorkspaces } from "@/data";
import { api, onConnectionChange, postForm } from "@/lib/api";
import { useInstall } from "@/lib/pwa";
import { cn, money, storage } from "@/lib/format";
import { Link, useLocation } from "@/lib/router";
import type { Me } from "@/lib/types";
import { Avatar } from "./bits";
import { Menu, menuItemClass } from "./Menu";
import { Dialog } from "./ui";
import icon from "@/assets/icon.svg";

export function roleText(me: Me, names: Map<string, { name: string }>): string {
  if (me.mode !== "group") return "Personal mode";
  if (me.user.is_group_admin) return "Group admin";
  const roles = Object.entries(me.user.memberships || {});
  const admin = roles.filter(([, r]) => r === "admin").map(([ws]) => names.get(ws.toLowerCase())?.name || ws);
  if (admin.length) return `Admin · ${admin.join(", ")}`;
  return roles.length ? `Member of ${roles.length} ${roles.length === 1 ? "company" : "companies"}` : "Not in a company yet";
}

export async function signOut() {
  await postForm("/auth/logout");
  window.location.assign("/");
}

function InstallHelp({ way, onClose }: { way: "ios" | "safari-mac" | null; onClose: () => void }) {
  return (
    <Dialog open={way !== null} onClose={onClose} title="Install alchemica">
      {way === "ios" ? (
        <ol className="list-decimal space-y-2 pl-5 text-sm">
          <li>Tap the <b>Share</b> button in Safari's toolbar.</li>
          <li>Choose <b>Add to Home Screen</b>, then <b>Add</b>.</li>
          <li>Open alchemica from your Home Screen. To get notifications, turn them on in its Settings.</li>
        </ol>
      ) : (
        <ol className="list-decimal space-y-2 pl-5 text-sm">
          <li>In Safari's menu bar, choose <b>File → Add to Dock</b>.</li>
          <li>Open alchemica from the Dock: it runs in its own window.</li>
        </ol>
      )}
    </Dialog>
  );
}

function UserMenu() {
  const { data: me } = useMe();
  const { way, install } = useInstall();
  const [help, setHelp] = useState<"ios" | "safari-mac" | null>(null);
  const names = useWorkspaces();
  const group = me?.mode === "group";
  const { data: accounts } = useAccounts(group);
  if (!me) return null;
  const name = group ? me.user.name || me.user.email || "You" : "You";
  const onInstall = async (close: () => void) => {
    close();
    if (way === "prompt") await install();
    else setHelp(way);
  };
  const attention = group && Object.values(accounts || {}).some((a) => !a.connected || a.status !== "ok");
  return (
    <>
    <Menu
      triggerLabel={`Account: ${name}`}
      trigger={
        <span className="relative">
          <Avatar name={name} />
          {attention && <span className="absolute -top-0.5 -right-0.5 size-2.5 rounded-full bg-warn ring-2 ring-surface" aria-hidden />}
        </span>
      }
    >
      {(close) => (
        <>
          <div className="flex items-center gap-3 border-b border-line px-3.5 pt-2 pb-3">
            <Avatar name={name} size="lg" />
            <div className="min-w-0">
              <p className="truncate text-sm font-semibold">{name}</p>
              {group && me.user.email && <p className="truncate text-[13px] text-muted">{me.user.email}</p>}
              <p className="mt-0.5 text-xs text-accent">{roleText(me, names)}</p>
            </div>
          </div>
          <div className="py-1">
            <Link to="/settings" role="menuitem" className={menuItemClass} onClick={close}>
              <Settings /> <span className="flex-1">Settings</span>
              {attention ? <span className="text-xs text-warn">Reconnect an account</span> : <span className="text-xs text-muted">Accounts, usage</span>}
            </Link>
            {me.is_admin && (
              <Link to="/admin" role="menuitem" className={menuItemClass} onClick={close}>
                <Shield /> <span className="flex-1">Admin</span> <span className="text-xs text-muted">Spend, people, audit</span>
              </Link>
            )}
            {way && (
              <button type="button" role="menuitem" className={menuItemClass} onClick={() => onInstall(close)}>
                {way === "ios" ? <Smartphone /> : <Download />} <span className="flex-1">Install the app</span>
                <span className="text-xs text-muted">{way === "ios" ? "Home Screen" : "Own window"}</span>
              </button>
            )}
            {group && (
              <button type="button" role="menuitem" className={menuItemClass} onClick={signOut}>
                <LogOut /> Sign out
              </button>
            )}
          </div>
        </>
      )}
    </Menu>
    <InstallHelp way={help} onClose={() => setHelp(null)} />
    </>
  );
}

function NavLink({ to, children, active }: { to: string; children: ReactNode; active: boolean }) {
  return (
    <Link
      to={to}
      aria-current={active ? "page" : undefined}
      className={cn("rounded-md px-2.5 py-1.5 text-sm font-medium whitespace-nowrap", active ? "bg-surface-2 text-fg" : "text-muted hover:text-fg")}
    >
      {children}
    </Link>
  );
}

export function Header({ live, children }: { live?: "open" | "connecting" | "retrying"; children?: ReactNode }) {
  const { data: config } = useConfig();
  const { data: me } = useMe();
  const { pathname } = useLocation();
  const title = config?.title || "alchemica";
  return (
    <header className="sticky top-0 z-30 border-b border-line bg-surface/90 backdrop-blur supports-[backdrop-filter]:bg-surface/75">
      <div className="mx-auto flex h-14 max-w-[1600px] items-center gap-3 px-4 sm:px-6">
        <Link to="/" className="flex min-w-0 items-center gap-2.5" aria-label={`${title}: dashboard`}>
          <img src={icon} alt="" className="size-7 shrink-0" />
          <span className="truncate font-semibold tracking-tight max-sm:hidden">{title}</span>
        </Link>
        <nav aria-label="Main" className="ml-2 flex items-center gap-1">
          <NavLink to="/" active={pathname === "/" || pathname.startsWith("/jobs")}>Dashboard</NavLink>
          {me?.is_admin && <NavLink to="/admin" active={pathname.startsWith("/admin")}>Admin</NavLink>}
          <NavLink to="/settings" active={pathname === "/settings"}>Settings</NavLink>
        </nav>
        <div className="flex min-w-0 flex-1 items-center justify-end gap-3">
          {children}
          {live && (
            <span
              className={cn("size-2 shrink-0 rounded-full", live === "open" ? "bg-ok" : "bg-line-strong animate-pulse")}
              title={live === "open" ? "Live: changes appear as they happen" : "Reconnecting…"}
              role="status"
              aria-label={live === "open" ? "Live updates on" : "Reconnecting to live updates"}
            />
          )}
          <UserMenu />
        </div>
      </div>
    </header>
  );
}

function Banner({ tone, children, onDismiss }: { tone: "warn" | "bad" | "info"; children: ReactNode; onDismiss?: () => void }) {
  const styles = { warn: "bg-warn-soft text-warn border-warn/25", bad: "bg-bad-soft text-bad border-bad/25", info: "bg-info-soft text-info border-info/25" };
  return (
    <div className={cn("border-b", styles[tone])} role={tone === "bad" ? "alert" : "status"}>
      <div className="mx-auto flex max-w-[1600px] items-center gap-3 px-4 py-2 text-[13px] sm:px-6">
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-3 gap-y-1">{children}</div>
        {onDismiss && (
          <button type="button" className="rounded p-1 hover:bg-black/5" aria-label="Dismiss" onClick={onDismiss}>
            <X className="size-4" />
          </button>
        )}
      </div>
    </div>
  );
}

export function OfflineBanner() {
  const [offline, setOffline] = useState(false);
  useEffect(() => onConnectionChange(setOffline), []);
  if (!offline) return null;
  return (
    <Banner tone="bad">
      <WifiOff className="size-4 shrink-0" aria-hidden />
      <span>Can't reach alchemica. Showing what was loaded; retrying…</span>
    </Banner>
  );
}

/** The budget you're closest to (or past): used up can't be dismissed, a warning can. */
export function BudgetBanner() {
  const { data: me } = useMe();
  const [, rerender] = useState(0);
  const list = me?.budgets || [];
  const share = (b: { spent_usd: number; limit_usd: number }) => b.spent_usd / b.limit_usd;
  const worst = list.find((b) => b.state === "over") || list.filter((b) => b.state === "warn").sort((a, b) => share(b) - share(a))[0];
  if (!worst) return null;
  const key = `alchemica.budget.${worst.scope}.${worst.state}.${new Date().toISOString().slice(0, 7)}`;
  if (worst.state === "warn" && storage.get(key)) return null;
  return (
    <Banner tone={worst.state === "over" ? "bad" : "warn"} onDismiss={worst.state === "warn" ? () => (storage.set(key, "1"), rerender((n) => n + 1)) : undefined}>
      <CircleExclamationPoint className="size-4 shrink-0" aria-hidden />
      <span className="min-w-0">
        {worst.state === "over"
          ? `${worst.label} is used up (${money(worst.spent_usd)} of ${money(worst.limit_usd)}). New jobs and follow-ups wait until a group admin raises it, or the month resets on the 1st.`
          : `${worst.label}: ${money(worst.spent_usd)} of ${money(worst.limit_usd)} used (${Math.round(share(worst) * 100)}%).`}
      </span>
      <Link to="/settings#usage" className="font-medium underline underline-offset-2">
        Details
      </Link>
    </Banner>
  );
}

/** Group mode: connect (or reconnect) your own Atlassian and GitHub accounts. */
export function AccountsBanner() {
  const { data: me } = useMe();
  const group = me?.mode === "group";
  const { data: accounts } = useAccounts(group);
  if (!group || !accounts) return null;
  const todo = Object.entries(accounts).filter(([, a]) => !a.connected || a.status !== "ok");
  if (!todo.length) return null;
  const broken = todo.filter(([, a]) => a.connected);
  return (
    <Banner tone={broken.length ? "warn" : "info"}>
      <span className="min-w-0">
        {broken.length
          ? `Your ${broken.map(([, a]) => a.label).join(" and ")} connection expired. Reconnect so alchemica can keep working for you.`
          : "Connect your own accounts so alchemica can see your tickets and build them as you. It only ever acts with your access."}
      </span>
      {todo.map(([key, a]) => (
        <a key={key} href={a.connect_url} className="rounded-md bg-surface px-2.5 py-1 font-medium text-fg shadow-xs ring-1 ring-line hover:bg-surface-2">
          {a.connected ? `Reconnect ${a.label}` : `Connect ${a.label}`}
        </a>
      ))}
    </Banner>
  );
}

/** After an upgrade, a page that's still open runs the old app: offer a reload. */
export function UpdateBanner() {
  const { data } = useQuery({ queryKey: ["health"], queryFn: () => api.get<{ app: string }>("/health"), refetchInterval: 5 * 60_000, refetchOnWindowFocus: true });
  if (__BUILD_ID__ === "dev" || !data?.app || data.app === __BUILD_ID__) return null;
  return (
    <Banner tone="info">
      <RefreshCw className="size-4 shrink-0" aria-hidden />
      <span>alchemica was updated.</span>
      <button type="button" className="font-medium underline underline-offset-2" onClick={() => window.location.reload()}>
        Reload to get the new version
      </button>
    </Banner>
  );
}

export function PageShell({ children, live, headerExtra }: { children: ReactNode; live?: "open" | "connecting" | "retrying"; headerExtra?: ReactNode }) {
  return (
    <div className="min-h-dvh">
      <a href="#main" className="sr-only rounded bg-surface px-3 py-2 focus:not-sr-only focus:fixed focus:top-2 focus:left-2 focus:z-50">
        Skip to content
      </a>
      <Header live={live}>{headerExtra}</Header>
      <OfflineBanner />
      <UpdateBanner />
      <BudgetBanner />
      {children}
    </div>
  );
}
