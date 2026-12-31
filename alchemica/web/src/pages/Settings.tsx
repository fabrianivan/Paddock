// Settings: who you are, your connected accounts, this month's usage, notifications and
// automatic starts, and your sessions.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Bell, ExternalLink, KeyRound, LogOut, Plug, User, Wallet } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { PageShell, roleText, signOut } from "@/components/AppShell";
import { Avatar, BudgetMeter, CompanyBadge, KeyValue, SectionTitle } from "@/components/bits";
import { Badge, Button, buttonClass, Card, CardHeader, Loading, Switch } from "@/components/ui";
import { useToast } from "@/components/toast";
import { useAccounts, useConfig, useMe, usePrefs, useUsage, useWorkspaces } from "@/data";
import { api, postForm } from "@/lib/api";
import { ago, cn, count, money, monthName } from "@/lib/format";
import { currentSubscription, deviceLabel, isIOS, pushSupported, sha256Hex, subscribe } from "@/lib/pwa";
import { useDocumentTitle } from "@/lib/hooks";
import { navigate, useLocation } from "@/lib/router";
import type { Account, Preferences } from "@/lib/types";

const PROVIDER_USE: Record<string, string> = {
  atlassian: "Shows your Jira tickets, and lets jobs comment on and move your tickets as you.",
  github: "Shows your issues, pull requests and reviews, and lets jobs push branches and open PRs as you.",
};

function Section({ id, icon, title, description, actions, children }: { id: string; icon: ReactNode; title: string; description?: ReactNode; actions?: ReactNode; children: ReactNode }) {
  return (
    <Card id={id} className="scroll-mt-20" aria-labelledby={`${id}-h`}>
      <CardHeader
        id={`${id}-h`}
        title={
          <span className="inline-flex items-center gap-2 [&_svg]:size-4 [&_svg]:text-muted">
            {icon}
            {title}
          </span>
        }
        description={description}
        actions={actions}
      />
      <div className="px-5 pb-5">{children}</div>
    </Card>
  );
}

function Profile() {
  const { data: me } = useMe();
  const { data: config } = useConfig();
  const names = useWorkspaces();
  if (!me || !config) return null;
  const group = me.mode === "group";
  const name = group ? me.user.name || me.user.email || "You" : "You";
  const memberships = Object.fromEntries(Object.entries(me.user.memberships || {}).map(([k, v]) => [k.toLowerCase(), v]));
  const companies = config.workspaces
    .map((w) => ({ w, how: memberships[w.id.toLowerCase()] ?? (me.user.is_group_admin ? "via group admin" : null) }))
    .filter((x) => x.how);
  return (
    <Section id="profile" icon={<User />} title="Profile">
      <div className="mb-5 flex items-center gap-4">
        <Avatar name={name} size="xl" />
        <div className="min-w-0">
          <p className="flex flex-wrap items-center gap-2 text-lg font-semibold">
            {name} {me.user.is_group_admin && <Badge tone="accent">Group admin</Badge>}
          </p>
          {group && me.user.email && <p className="truncate text-sm text-muted">{me.user.email}</p>}
          {!me.user.is_group_admin && <p className="text-[13px] text-accent">{roleText(me, names)}</p>}
        </div>
      </div>
      <KeyValue
        rows={[
          [
            "Companies",
            companies.length ? (
              <div className="flex flex-wrap gap-2">
                {companies.map(({ w, how }) => (
                  <span key={w.id} className="inline-flex items-center gap-2 rounded-full border border-line px-2.5 py-1">
                    <CompanyBadge id={w.id} className="text-fg" />
                    <Badge tone={how === "admin" ? "accent" : "neutral"}>{how}</Badge>
                  </span>
                ))}
              </div>
            ) : (
              <span className="text-muted">{group ? "None yet. Connect your Atlassian account below, or ask a group admin to add your email domain." : "None configured."}</span>
            ),
          ],
          [group ? "Signed in with" : "Mode", group ? me.sign_in_with || "your group account" : "Personal: alchemica runs on this machine with the tokens in your .env file."],
          ...(config.agent
            ? [["Agent", config.agent.backend === "dry-run" ? "Dry run (no model calls)" : `${config.agent.model} · up to ${money(config.agent.max_budget_usd)} per run`] as [string, string]]
            : []),
        ]}
      />
    </Section>
  );
}

function AccountCard({ id, a, onChanged }: { id: string; a: Account; onChanged: () => void }) {
  const names = useWorkspaces();
  const toast = useToast();
  const [busy, setBusy] = useState(false);
  const status = !a.connected ? (["neutral", "Not connected"] as const) : a.status === "ok" ? (["ok", "Connected"] as const) : (["bad", "Needs reconnecting"] as const);
  const disconnect = async () => {
    if (!confirm(`Disconnect ${a.label}? alchemica will stop using your ${a.label} account until you connect it again.`)) return;
    setBusy(true);
    const ok = await postForm(`/connect/${id}/disconnect`);
    setBusy(false);
    if (!ok) return toast(`Couldn't disconnect ${a.label}.`, "bad");
    toast(`${a.label} disconnected.`);
    onChanged();
  };
  return (
    <article className={cn("flex flex-col rounded-xl border p-4", a.connected && a.status !== "ok" ? "border-warn/50 bg-warn-soft/30" : "border-line")}>
      <div className="flex items-center justify-between gap-2">
        <h3 className="font-semibold">{a.label}</h3>
        <Badge tone={status[0]}>{status[1]}</Badge>
      </div>
      <p className="mt-1 text-[13px] text-muted">{PROVIDER_USE[id]}</p>
      {a.connected && (
        <div className="mt-3 space-y-2 text-sm">
          <p>
            <span className="text-muted">Account</span> <b className="font-medium">{a.login || a.name || "–"}</b>
          </p>
          {id === "atlassian" && (
            <div>
              <p className="text-muted">Jira sites</p>
              {a.sites?.length ? (
                <ul className="mt-1 space-y-1">
                  {a.sites.map((s) => (
                    <li key={s.url} className="flex flex-wrap items-center gap-x-2 text-[13px]">
                      <span className="font-medium">{s.name || s.url}</span>
                      {s.workspace ? <span className="text-muted">→ {names.get(s.workspace.toLowerCase())?.name || s.workspace}</span> : <span className="text-muted">(not one of the group's companies)</span>}
                    </li>
                  ))}
                </ul>
              ) : (
                <p className="text-[13px] text-muted">Your account can't open any Jira site yet.</p>
              )}
            </div>
          )}
        </div>
      )}
      <div className="mt-auto flex flex-wrap gap-2 pt-4">
        <a className={buttonClass(a.connected && a.status === "ok" ? "secondary" : "primary", "sm")} href={`${a.connect_url}?next=${encodeURIComponent("/settings#accounts")}`}>
          <Plug /> {a.connected ? "Reconnect" : `Connect ${a.label}`}
        </a>
        {a.install_url && (
          <a className={buttonClass("ghost", "sm")} href={a.install_url} target="_blank" rel="noopener noreferrer">
            Install the app on an org <ExternalLink />
          </a>
        )}
        {a.connected && (
          <Button size="sm" variant="danger-ghost" busy={busy} onClick={disconnect}>
            Disconnect
          </Button>
        )}
      </div>
    </article>
  );
}

function Accounts() {
  const { data: me } = useMe();
  const { data: config } = useConfig();
  const group = me?.mode === "group";
  const accounts = useAccounts(group);
  const qc = useQueryClient();
  if (!me || !config) return null;
  if (!group) {
    return (
      <Section id="accounts" icon={<Plug />} title="Company connections" description="In personal mode alchemica uses the tokens in your .env file: JIRA_API_TOKEN_<ID> and GITHUB_TOKEN_<ID> for each company.">
        <div className="grid gap-3 sm:grid-cols-2">
          {config.workspaces.map((w) => {
            const entry = me.workspaces[w.id] || me.workspaces[w.id.toLowerCase()];
            const svc = (label: string, who: string | undefined, err: string | undefined) => (
              <p className="flex flex-wrap items-center gap-2 text-[13px]">
                <Badge tone={who ? "ok" : err ? "bad" : "neutral"}>{label}</Badge>
                <span className="min-w-0 break-words text-muted">{who ? `as ${who}` : err ? err.slice(0, 160) : "not configured"}</span>
              </p>
            );
            return (
              <article key={w.id} className="space-y-2 rounded-xl border border-line p-4">
                <CompanyBadge id={w.id} className="text-sm font-semibold text-fg" />
                {svc("Jira", entry?.jira?.displayName || entry?.jira?.name || entry?.jira?.emailAddress, entry?.errors?.jira)}
                {svc("GitHub", entry?.github?.login && `@${entry.github.login}`, entry?.errors?.github)}
              </article>
            );
          })}
        </div>
      </Section>
    );
  }
  return (
    <Section id="accounts" icon={<Plug />} title="Connected accounts" description="alchemica only ever acts with your own access. Disconnecting stops it from using that account until you connect it again.">
      {accounts.isPending ? (
        <Loading rows={2} />
      ) : accounts.data && Object.keys(accounts.data).length ? (
        <div className="grid gap-3 sm:grid-cols-2">
          {Object.entries(accounts.data).map(([id, a]) => (
            <AccountCard key={id} id={id} a={a} onChanged={() => qc.invalidateQueries({ queryKey: ["accounts"] })} />
          ))}
        </div>
      ) : (
        <p className="text-sm text-muted">This server isn't set up for connecting accounts yet. Ask a group admin.</p>
      )}
    </Section>
  );
}

function UsageSection() {
  const { data: usage } = useUsage();
  const { data: me } = useMe();
  const budgets = me?.budgets ?? [];
  const stat = (label: string, value: string, note?: string) => (
    <div className="rounded-xl border border-line px-4 py-3">
      <p className="text-[13px] text-muted">{label}</p>
      <p className="mt-1 text-2xl font-semibold tracking-tight tabular-nums">{value}</p>
      {note && <p className="mt-0.5 truncate text-xs text-muted">{note}</p>}
    </div>
  );
  return (
    <Section id="usage" icon={<Wallet />} title="This month" actions={usage && <span className="text-[13px] text-muted">{monthName(usage.month)}</span>}>
      {!usage ? (
        <Loading rows={2} />
      ) : (
        <div className="space-y-5">
          <div className="grid gap-3 sm:grid-cols-3">
            {stat("You spent", money(usage.spent_usd), usage.by_company.length > 1 ? `across ${usage.by_company.length} companies` : usage.by_company[0]?.name || "nothing yet")}
            {stat("Model calls", count(usage.calls))}
            {stat("Jobs you started", count(usage.jobs))}
          </div>
          {usage.by_company.length > 1 && (
            <ul className="divide-y divide-line rounded-xl border border-line">
              {usage.by_company.map((c) => (
                <li key={c.id} className="flex items-center justify-between gap-3 px-4 py-2.5 text-sm">
                  <CompanyBadge id={c.id} className="text-fg" />
                  <span className="tabular-nums">{money(c.spent_usd)}</span>
                </li>
              ))}
            </ul>
          )}
          <div className="space-y-3">
            <SectionTitle>Spending limits</SectionTitle>
            {budgets.length ? (
              <>
                {budgets.map((b) => (
                  <div key={b.scope} className="space-y-1.5">
                    <p className="text-[13px] font-medium">{b.label}</p>
                    <BudgetMeter b={b} />
                  </div>
                ))}
                <p className="text-xs text-muted">When a limit is used up, new jobs and follow-ups wait until a group admin raises it or the month resets on the 1st (UTC).</p>
              </>
            ) : (
              <p className="text-sm text-muted">No monthly spending limits apply to your work.</p>
            )}
          </div>
        </div>
      )}
    </Section>
  );
}

function Automation() {
  const { data: me } = useMe();
  const { data: prefs } = usePrefs();
  const qc = useQueryClient();
  const toast = useToast();
  const [saved, setSaved] = useState("");
  const group = me?.mode === "group";
  const push = usePush();

  const save = async (update: Record<string, unknown>) => {
    const before = qc.getQueryData<Preferences>(["prefs"]);
    // show the change at once; put it back if the server refuses
    qc.setQueryData<Preferences>(["prefs"], (p) =>
      p && { ...p, preferences: { ...p.preferences, ...("auto_start" in update ? { auto_start: Boolean(update.auto_start) } : {}), notify: { ...p.preferences.notify, ...((update.notify as Record<string, boolean>) || {}) } } },
    );
    setSaved("Saving…");
    try {
      const r = await api.put<{ preferences: Preferences["preferences"] }>("/me/preferences", update);
      qc.setQueryData<Preferences>(["prefs"], (p) => p && { ...p, preferences: r.preferences });
      setSaved("Saved");
      window.setTimeout(() => setSaved((s) => (s === "Saved" ? "" : s)), 2000);
    } catch (e) {
      qc.setQueryData(["prefs"], before);
      setSaved("");
      toast((e as Error).message, "bad");
    }
  };

  return (
    <Section id="automation" icon={<Bell />} title="Notifications & automation" actions={saved && <span className="text-[13px] text-muted" role="status">{saved}</span>}>
      {!prefs ? (
        <Loading rows={3} />
      ) : (
        <div className="space-y-6">
          <DevicePush />
          <div>
            <SectionTitle>What to tell you about</SectionTitle>
            {prefs.slack_dm || push.data?.devices.length ? (
              <>
                <p className="mt-2 text-[13px] text-muted">
                  {[prefs.slack_dm && `as Slack direct messages (to the Slack account with ${me?.user.email})`, push.data?.devices.length && "on your devices with notifications on"]
                    .filter(Boolean)
                    .join(", and ")
                    .replace(/^/, "alchemica tells you ")}
                  .
                </p>
                <div className="mt-1 divide-y divide-line">
                  {Object.entries(prefs.events).map(([event, label]) => (
                    <Switch key={event} label={label} checked={Boolean(prefs.preferences.notify[event])} onChange={(on) => save({ notify: { [event]: on } })} />
                  ))}
                </div>
              </>
            ) : (
              <p className="mt-2 text-sm text-muted">
                {push.data?.available
                  ? "Turn on notifications on this device above to choose what reaches you."
                  : group
                    ? "Neither Slack direct messages nor device notifications are set up on this server yet. Company channels may still get updates."
                    : "In personal mode alchemica doesn't message you unless device notifications are set up; company channels may still get updates if they're set up in .env."}
              </p>
            )}
          </div>
          <div>
            <SectionTitle>Automatic starts</SectionTitle>
            {prefs.auto_available ? (
              <>
                <Switch
                  label="Start jobs for me automatically"
                  hint="Jobs started this way still wait for your approval before anything is pushed, and count against your budget."
                  checked={prefs.preferences.auto_start}
                  onChange={(on) => {
                    if (on && !confirm("Let alchemica start jobs for you automatically when a ticket matches your company's rule? They spend from your budget.")) return;
                    void save({ auto_start: on });
                  }}
                />
                <ul className="space-y-1.5 rounded-lg bg-surface-2/70 px-3 py-2.5 text-[13px]">
                  {prefs.auto_rules.map((r) => (
                    <li key={r.id} className="flex flex-wrap items-center gap-x-2">
                      <CompanyBadge id={r.id} className="text-fg" />
                      <span className="text-muted">{r.rule}</span>
                    </li>
                  ))}
                </ul>
              </>
            ) : (
              <p className="mt-2 text-sm text-muted">
                {group ? "None of your companies starts jobs automatically. A company admin can set a rule (for example: when the label “alchemica” is added)." : "Automatic starts need group mode (they come from Jira and GitHub webhooks)."}
              </p>
            )}
          </div>
        </div>
      )}
    </Section>
  );
}

const usePush = () => useQuery({ queryKey: ["push"], queryFn: () => api.get<PushInfo>("/me/push") });

interface PushInfo {
  available: boolean;
  public_key: string | null;
  devices: { id: number; label: string; created_at: number; last_used_at: number | null; endpoint_sha: string }[];
}

/** Notifications on this phone or computer (Web Push), and the other devices that have them. */
function DevicePush() {
  const push = usePush();
  const qc = useQueryClient();
  const toast = useToast();
  const [mine, setMine] = useState<string | null>(null); // this browser's endpoint hash, if subscribed
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    void currentSubscription().then(async (sub) => setMine(sub ? await sha256Hex(sub.endpoint) : null));
  }, [push.data]);
  if (!push.data?.available) return null;
  const devices = push.data.devices;
  const here = Boolean(mine && devices.some((d) => d.endpoint_sha === mine));
  const refresh = () => qc.invalidateQueries({ queryKey: ["push"] });

  const turn = async (on: boolean) => {
    setBusy(true);
    try {
      if (on) {
        const sub = await subscribe(push.data!.public_key!);
        const json = sub.toJSON();
        await api.post("/me/push", { endpoint: sub.endpoint, keys: json.keys, label: deviceLabel() });
        toast("Notifications are on for this device.", "ok");
      } else {
        const sub = await currentSubscription();
        if (sub) {
          await api.post("/me/push/remove", { endpoint: sub.endpoint });
          await sub.unsubscribe();
        }
        toast("Notifications are off for this device.");
      }
      await refresh();
    } catch (e) {
      toast((e as Error).message, "bad");
    } finally {
      setBusy(false);
    }
  };
  const test = async () => {
    try {
      await api.post("/me/push/test");
      toast("A test notification is on its way.", "ok");
    } catch (e) {
      toast((e as Error).message, "bad");
    }
  };
  return (
    <div>
      <SectionTitle>Notifications on your devices</SectionTitle>
      {pushSupported() ? (
        <Switch
          label="Notifications on this device"
          hint={`${deviceLabel()}: jobs ready for review, finished or failed show up even when alchemica isn't open.`}
          checked={here}
          disabled={busy}
          onChange={(on) => void turn(on)}
        />
      ) : (
        <p className="mt-2 text-sm text-muted">
          {isIOS() ? "On iPhone and iPad, install alchemica first (account menu → Install the app), then turn notifications on from the installed app." : "This browser can't show notifications from alchemica."}
        </p>
      )}
      {devices.length > 0 && (
        <ul className="mt-1 divide-y divide-line rounded-lg border border-line">
          {devices.map((d) => (
            <li key={d.id} className="flex items-center gap-3 px-3 py-2 text-[13px]">
              <span className="min-w-0 flex-1 truncate">
                {d.label || "A device"} {d.endpoint_sha === mine && <Badge tone="accent">this device</Badge>}
              </span>
              <span className="text-xs text-muted">{d.last_used_at ? `last notified ${ago(d.last_used_at)}` : `added ${ago(d.created_at)}`}</span>
              <Button size="sm" variant="danger-ghost" onClick={async () => { await api.post("/me/push/remove", { id: d.id }); if (d.endpoint_sha === mine) await (await currentSubscription())?.unsubscribe(); await refresh(); }}>
                Remove
              </Button>
            </li>
          ))}
        </ul>
      )}
      {devices.length > 0 && (
        <Button size="sm" variant="ghost" className="mt-2" onClick={test}>
          <Bell /> Send a test notification
        </Button>
      )}
    </div>
  );
}

function Sessions() {
  const { data: config } = useConfig();
  const toast = useToast();
  const everywhere = async () => {
    if (!confirm("Sign out on every device, including this one?")) return;
    if (!(await postForm("/auth/logout-all"))) return toast("Couldn't sign out everywhere. Try again.", "bad");
    window.location.assign("/");
  };
  return (
    <Section id="sessions" icon={<KeyRound />} title="Sessions">
      <p className="text-sm text-muted">
        You stay signed in on each browser for up to {config?.session_days ?? 7} days. Lost a laptop, or used a shared computer? Sign out everywhere.
      </p>
      <div className="mt-4 flex flex-wrap gap-2">
        <Button onClick={signOut}>
          <LogOut /> Sign out
        </Button>
        <Button variant="danger-ghost" onClick={everywhere}>
          Sign out on every device
        </Button>
      </div>
    </Section>
  );
}

export function Settings() {
  const { data: me } = useMe();
  const { data: config } = useConfig();
  const { hash, search, pathname } = useLocation();
  const toast = useToast();
  const group = me?.mode === "group";
  useDocumentTitle(config && `Settings · ${config.title}`);

  useEffect(() => {
    const ok = search.get("connected");
    const err = search.get("connect_error");
    if (ok) toast(`${ok === "atlassian" ? "Atlassian" : ok === "github" ? "GitHub" : ok} connected.`, "ok");
    if (err) toast(err, "bad");
    if (ok || err) navigate(pathname + (hash ? `#${hash}` : ""), { replace: true });
  }, [search, pathname, hash, toast]);

  useEffect(() => {
    if (hash) window.setTimeout(() => document.getElementById(hash)?.scrollIntoView(), 50);
  }, [hash]);

  const sections = [
    ["profile", "Profile"],
    ["accounts", group ? "Accounts" : "Connections"],
    ["usage", "Usage"],
    ["automation", "Notifications"],
    ...(group ? [["sessions", "Sessions"]] : []),
  ];
  return (
    <PageShell>
      <main id="main" className="mx-auto grid max-w-5xl gap-6 px-4 py-6 sm:px-6 lg:grid-cols-[11rem_minmax(0,1fr)]">
        <nav aria-label="Settings sections" className="min-w-0 lg:sticky lg:top-20 lg:self-start">
          <h1 className="mb-3 text-xl font-semibold tracking-tight">Settings</h1>
          <ul className="-mx-4 flex gap-1 overflow-x-auto px-4 pb-1 scroll-thin lg:mx-0 lg:flex-col lg:px-0">
            {sections.map(([id, label]) => (
              <li key={id}>
                <a href={`#${id}`} onClick={(e) => { e.preventDefault(); navigate(`/settings#${id}`, { replace: true }); document.getElementById(id)?.scrollIntoView({ behavior: "smooth" }); }} className={cn("block rounded-md px-3 py-1.5 text-sm whitespace-nowrap", hash === id ? "bg-surface-2 font-medium text-fg" : "text-muted hover:text-fg")}>
                  {label}
                </a>
              </li>
            ))}
          </ul>
        </nav>
        <div className="min-w-0 space-y-5">
          <Profile />
          <Accounts />
          <UsageSection />
          <Automation />
          {group && <Sessions />}
        </div>
      </main>
    </PageShell>
  );
}
