// The top of the dashboard: which company you're looking at, and the four numbers that matter.
import { TriangleExclamationPoint } from "lucide-react";
import { useWork, type WorkKind } from "@/data";
import { cn } from "@/lib/format";
import type { Job, Me, PullRequest, WorkItem, Workspace } from "@/lib/types";
import { ACTIVE, Dot } from "@/components/ui";

export interface Stats {
  jira: number;
  issues: number;
  tickets: number;
  prs: number;
  failing: number;
  pending: number;
  reviews: number;
  running: number;
  waiting: number;
}

export function useStats(scope: string, jobs: Job[]): { stats: Stats; loaded: boolean; perCompany: (id: string) => number } {
  const jira = useWork("jira").data;
  const issues = useWork("issues").data;
  const prs = useWork("prs").data;
  const reviews = useWork("reviews").data;
  const inScope = (ws: string) => scope === "all" || ws.toLowerCase() === scope.toLowerCase();
  const of = <T extends { workspace: string }>(list: { items: T[] } | undefined) => (list?.items ?? []).filter((i) => inScope(i.workspace));
  const myPrs = of<PullRequest>(prs);
  const myJobs = jobs.filter((j) => inScope(j.workspace));
  const stats: Stats = {
    jira: of<WorkItem>(jira).length,
    issues: of<WorkItem>(issues).length,
    tickets: of<WorkItem>(jira).length + of<WorkItem>(issues).length,
    prs: myPrs.length,
    failing: myPrs.filter((p) => p.checks?.state === "failure").length,
    pending: myPrs.filter((p) => p.checks?.state === "pending").length,
    reviews: of<PullRequest>(reviews).length,
    running: myJobs.filter((j) => ACTIVE.has(j.status)).length,
    waiting: myJobs.filter((j) => j.status === "awaiting_approval").length,
  };
  const perCompany = (id: string) =>
    [...(jira?.items ?? []), ...(issues?.items ?? [])].filter((i) => id === "all" || i.workspace.toLowerCase() === id.toLowerCase()).length;
  return { stats, loaded: Boolean(jira || issues || prs || reviews), perCompany };
}

export function CompanyScope({ scope, onScope, companies, me, perCompany, loaded }: { scope: string; onScope: (id: string) => void; companies: Workspace[]; me: Me | undefined; perCompany: (id: string) => number; loaded: boolean }) {
  if (companies.length < 2) return null;
  const chip = (id: string, name: string, color?: string) => {
    const problems = id === "all" ? [] : Object.entries(me?.workspaces?.[id]?.errors ?? {}).map(([svc, e]) => `${svc === "jira" ? "Jira" : "GitHub"}: ${e}`);
    const on = scope === id;
    return (
      <button
        key={id}
        type="button"
        aria-pressed={on}
        title={problems.join("\n") || undefined}
        onClick={() => onScope(id)}
        className={cn(
          "inline-flex h-8 shrink-0 items-center gap-2 rounded-full border px-3 text-[13px] font-medium transition-colors",
          on ? "border-fg bg-fg text-bg" : "border-line bg-surface text-fg hover:border-line-strong",
        )}
      >
        {color && <Dot color={color} />}
        {name}
        {problems.length > 0 && <TriangleExclamationPoint className="size-3.5 text-warn" aria-label="has problems" />}
        <span className={cn("tabular-nums", on ? "text-bg/70" : "text-muted")}>{loaded ? perCompany(id) : "–"}</span>
      </button>
    );
  };
  return (
    <div className="-mx-4 flex gap-2 overflow-x-auto px-4 pb-1 scroll-thin sm:mx-0 sm:flex-wrap sm:px-0" role="group" aria-label="Company">
      {chip("all", "All companies")}
      {companies.map((w) => chip(w.id, w.name, w.color))}
    </div>
  );
}

function Tile({ label, value, note, tone, onClick, loaded }: { label: string; value: number; note: string; tone?: "attention" | "bad" | "ok"; onClick: () => void; loaded: boolean }) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={cn(
        "group flex min-w-0 flex-col items-start rounded-xl border bg-surface px-4 py-3 text-left shadow-xs transition-colors hover:border-line-strong",
        tone === "attention" && loaded && value > 0 ? "border-warn/40 bg-warn-soft/40" : "border-line",
      )}
    >
      <span className="text-[13px] text-muted">{label}</span>
      <span className={cn("mt-1 text-2xl font-semibold tracking-tight tabular-nums", loaded && value === 0 && "text-muted")}>{loaded ? value : "–"}</span>
      <span className={cn("mt-0.5 truncate text-xs max-sm:hidden", tone === "bad" ? "text-bad" : tone === "ok" ? "text-ok" : tone === "attention" && value > 0 ? "text-warn" : "text-muted")}>
        {loaded ? note : "Loading…"}
      </span>
    </button>
  );
}

export function StatTiles({ stats, loaded, onOpen, onApprove }: { stats: Stats; loaded: boolean; onOpen: (kind: WorkKind) => void; onApprove: () => void }) {
  const s = stats;
  const prNote = s.failing ? `${s.failing} with failing checks` : s.pending ? `${s.pending} with checks running` : s.prs ? "No failing checks" : "None open";
  return (
    <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <Tile label="Open tickets" value={s.tickets} loaded={loaded} note={s.tickets ? `${s.jira} Jira · ${s.issues} GitHub` : "Nothing assigned to you"} onClick={() => onOpen(s.jira || !s.issues ? "jira" : "issues")} />
      <Tile label="My pull requests" value={s.prs} loaded={loaded} note={prNote} tone={s.failing ? "bad" : s.prs ? "ok" : undefined} onClick={() => onOpen("prs")} />
      <Tile label="Reviews waiting" value={s.reviews} loaded={loaded} note={s.reviews ? "Requested from you" : "All caught up"} onClick={() => onOpen("reviews")} />
      <Tile
        label="Needs your approval"
        value={s.waiting}
        loaded={loaded}
        tone="attention"
        note={s.waiting ? `${s.waiting === 1 ? "1 job" : `${s.waiting} jobs`} ready to ship` : s.running ? `${s.running} running now` : "Nothing waiting"}
        onClick={onApprove}
      />
    </div>
  );
}
