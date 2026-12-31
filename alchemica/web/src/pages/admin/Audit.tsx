import { useInfiniteQuery } from "@tanstack/react-query";
import { CompanyBadge } from "@/components/bits";
import { Badge, Button, Card, CardHeader, Loading, Select } from "@/components/ui";
import { useConfig } from "@/data";
import { api } from "@/lib/api";
import { ago, fullTime, money } from "@/lib/format";
import type { AuditEntry, Person } from "@/lib/types";
import { useState } from "react";
import { usePeople } from "./People";

const provider = (p: string) => ({ atlassian: "Atlassian", github: "GitHub" })[p] || p;
const ACTIONS: Record<string, string | ((e: AuditEntry) => string)> = {
  "auth.sign_in": "signed in",
  "auth.sign_out": "signed out",
  "auth.sign_out_all": "signed out on every device",
  "auth.refused": "was refused sign-in",
  "account.connect": (e) => `connected ${provider(e.target)}`,
  "account.disconnect": (e) => `disconnected ${provider(e.target)}`,
  "job.submit": "started a job",
  "job.approve": "approved a job",
  "job.cancel": "cancelled a job",
  "job.retry": "retried a job",
  "job.follow_up": "sent a follow-up",
  "job.step": (e) => `ran the ${e.detail?.step || ""} step`,
  "job.published": "published a job",
  "budget.set": "set a budget",
  "budget.clear": "reset a budget to the default",
  "budget.refused": (e) => (e.actor_id ? "was stopped: a budget is used up" : "stopped a job: a budget is used up"),
  "access.denied": "was refused access to a job",
  "prefs.auto_start": (e) => (e.detail?.now ? "turned on automatic starts" : "turned off automatic starts"),
  "auto.start": "started a job automatically",
  "notify.test": (e) => `sent a test message to ${e.target}`,
};
const KINDS: Record<string, string> = { auth: "sign-in", account: "account", job: "job", budget: "budget", access: "access", prefs: "settings", auto: "automatic", notify: "notification" };

function scopeName(scope: string | undefined, names: Map<string, string>, people: Person[] | undefined) {
  if (!scope) return "";
  if (scope === "group") return "the group";
  const [kind, key] = scope.split(":");
  if (kind === "company") return names.get(key) || key;
  return people?.find((p) => p.id === key)?.name || key;
}

function detail(e: AuditEntry, names: Map<string, string>, people: Person[] | undefined): string {
  const d = e.detail || {};
  switch (e.action) {
    case "budget.set":
      return `${scopeName(e.target, names, people)}: ${d.was == null ? "default" : money(d.was)} → ${d.now === 0 ? "no limit" : money(d.now)}`;
    case "budget.clear":
      return `${scopeName(e.target, names, people)}: ${d.was == null ? "" : `${money(d.was)} → `}default`;
    case "budget.refused":
      return `${scopeName(d.scope, names, people)}: ${money(d.spent_usd, true)} of ${money(d.limit_usd)} · ${e.target}`;
    case "auth.refused":
      return d.reason || "";
    case "account.connect":
      return d.login ? `as ${d.login}` : "";
    case "access.denied":
      return `wanted to ${d.wanted} job ${e.target}`;
    case "job.published":
      return [d.repo, d.pr_url || d.branch, `job ${e.target}`].filter(Boolean).join(" · ");
    case "auto.start":
      return [d.ref, `job ${e.target}`].filter(Boolean).join(" · ");
    default:
      return e.action.startsWith("job.") ? [d.ref, `job ${e.target}`].filter(Boolean).join(" · ") : "";
  }
}

export function Audit({ groupView }: { groupView: boolean }) {
  const { data: config } = useConfig();
  const { data: people } = usePeople();
  const [workspace, setWorkspace] = useState("");
  const [kind, setKind] = useState("");
  const names = new Map((config?.workspaces ?? []).map((w) => [w.id.toLowerCase(), w.name]));
  const q = useInfiniteQuery({
    queryKey: ["admin", "audit", workspace, kind],
    initialPageParam: null as number | null,
    queryFn: ({ pageParam }) => {
      const p = new URLSearchParams({ limit: "100" });
      if (workspace) p.set("workspace", workspace);
      if (kind) p.set("action", `${kind}.`);
      if (pageParam) p.set("before", String(pageParam));
      return api.get<{ entries: AuditEntry[]; next_before: number | null; retention_days: number }>(`/admin/audit?${p}`);
    },
    getNextPageParam: (last) => last.next_before ?? null,
  });
  const entries = q.data?.pages.flatMap((p) => p.entries) ?? [];
  const retention = q.data?.pages[0]?.retention_days;
  return (
    <Card>
      <CardHeader
        title="Audit log"
        description={`Who did what, newest first.${retention ? ` Kept for ${retention} days.` : ""}${groupView ? "" : " You see entries about your companies."}`}
        actions={
          <>
            {(config?.workspaces.length ?? 0) > 1 && (
              <Select aria-label="Company" value={workspace} onChange={(e) => setWorkspace(e.target.value)}>
                <option value="">All companies</option>
                {config!.workspaces.map((w) => <option key={w.id} value={w.id}>{w.name}</option>)}
              </Select>
            )}
            <Select aria-label="Kind" value={kind} onChange={(e) => setKind(e.target.value)}>
              <option value="">Everything</option>
              {Object.entries(KINDS).map(([k, label]) => <option key={k} value={k}>{label}</option>)}
            </Select>
          </>
        }
      />
      <div className="border-t border-line">
        {q.isPending ? (
          <Loading rows={5} />
        ) : entries.length === 0 ? (
          <p className="px-5 py-8 text-center text-sm text-muted">Nothing logged yet.</p>
        ) : (
          <ol className="divide-y divide-line">
            {entries.map((e) => {
              const verb = ACTIONS[e.action];
              const k = e.action.split(".")[0];
              return (
                <li key={e.id} className="grid gap-1 px-5 py-3 sm:grid-cols-[6rem_minmax(0,1fr)] sm:gap-4">
                  <span className="text-[13px] text-muted" title={fullTime(e.at)}>{ago(e.at)}</span>
                  <div className="min-w-0 space-y-1">
                    <p className="text-sm">
                      <b className="font-medium" title={e.actor.email}>{e.actor.name}</b> {typeof verb === "function" ? verb(e) : verb || e.action}
                    </p>
                    <p className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[12.5px] text-muted">
                      <Badge tone={k === "access" || e.action === "auth.refused" || e.action === "budget.refused" ? "bad" : "neutral"}>{KINDS[k] || k}</Badge>
                      {e.workspace && <CompanyBadge id={e.workspace} />}
                      <span className="min-w-0 break-words">{detail(e, names, people)}</span>
                      {e.ip && <span className="font-mono text-xs">{e.ip}</span>}
                    </p>
                  </div>
                </li>
              );
            })}
          </ol>
        )}
        {q.hasNextPage && (
          <div className="border-t border-line px-5 py-3 text-center">
            <Button size="sm" busy={q.isFetchingNextPage} onClick={() => q.fetchNextPage()}>
              Load older entries
            </Button>
          </div>
        )}
      </div>
    </Card>
  );
}
