// Your work, per company: Jira tickets, GitHub issues, your PRs, reviews asked of you.
import { CircleExclamationPoint, ExternalLink, GitPullRequest, Hammer, Inbox, RefreshCw } from "lucide-react";
import { useState } from "react";
import { useAccounts, useMe, useRefreshWork, useWork, WORK_NOUN, type WorkKind } from "@/data";
import { ago, cn, safeUrl } from "@/lib/format";
import type { PullRequest, WorkItem } from "@/lib/types";
import { CompanyBadge } from "@/components/bits";
import { Badge, Button, Card, Empty, IconButton, Loading, Segmented, StatusPill } from "@/components/ui";
import { useToast } from "@/components/toast";

const NOT_CONNECTED: Record<WorkKind, string> = {
  jira: "Connect your Atlassian account to see your Jira tickets here.",
  issues: "Connect your GitHub account to see your issues here.",
  prs: "Connect your GitHub account to see your pull requests here.",
  reviews: "Connect your GitHub account to see review requests here.",
};
const NOT_CONFIGURED: Record<WorkKind, string> = {
  jira: "No company has Jira set up. Set JIRA_EMAIL and JIRA_API_TOKEN in .env (or JIRA_API_TOKEN_<ID> per company).",
  issues: "No company has GitHub set up. Set GITHUB_TOKEN in .env (or GITHUB_TOKEN_<ID>).",
  prs: "No company has GitHub set up. Set GITHUB_TOKEN in .env (or GITHUB_TOKEN_<ID>).",
  reviews: "No company has GitHub set up. Set GITHUB_TOKEN in .env (or GITHUB_TOKEN_<ID>).",
};

function TicketRow({ item, multi, onBuild, onOpenJob }: { item: WorkItem; multi: boolean; onBuild: (i: WorkItem) => void; onOpenJob: (id: string) => void }) {
  return (
    <li className="flex items-start gap-3 px-4 py-3 hover:bg-surface-2/60 sm:px-5">
      <div className="min-w-0 flex-1">
        <div className="flex min-w-0 items-baseline gap-2">
          <a href={safeUrl(item.url)} target="_blank" rel="noopener noreferrer" className="shrink-0 font-mono text-[12.5px] font-medium text-accent hover:underline">
            {item.key.replace(/^.*\//, "")}
          </a>
          <span className="truncate text-sm" title={item.title}>{item.title}</span>
        </div>
        <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-[12.5px] text-muted">
          {multi && <CompanyBadge id={item.workspace} />}
          {item.status && <Badge>{item.status}</Badge>}
          {item.priority && <span>{item.priority}</span>}
          <span title="The repository the agent will work in" className={cn(!item.repo && "text-warn")}>
            {item.repo ? `→ ${item.repo.replace(/^[^/]+\//, "")}` : "→ no repository mapped"}
          </span>
          {item.job && (
            <button type="button" onClick={() => onOpenJob(item.job!.id)} className="inline-flex items-center gap-1 hover:text-fg" title="Open the latest job">
              <StatusPill status={item.job.status} />
            </button>
          )}
        </div>
      </div>
      <Button size="sm" variant={item.job ? "secondary" : "primary"} onClick={() => onBuild(item)}>
        <Hammer aria-hidden />
        {item.job ? "Rebuild" : "Build"}
      </Button>
    </li>
  );
}

function PrRow({ pr, multi, review }: { pr: PullRequest; multi: boolean; review: boolean }) {
  const c = pr.checks;
  return (
    <li className="px-4 py-3 hover:bg-surface-2/60 sm:px-5">
      <div className="flex min-w-0 items-baseline gap-2">
        <a href={safeUrl(pr.url)} target="_blank" rel="noopener noreferrer" className="shrink-0 font-mono text-[12.5px] font-medium text-accent hover:underline">
          {pr.repo.split("/")[1]}#{pr.number}
        </a>
        <span className="truncate text-sm" title={pr.title}>{pr.title}</span>
      </div>
      <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-[12.5px] text-muted">
        {multi && <CompanyBadge id={pr.workspace} />}
        {pr.draft && <Badge>draft</Badge>}
        {c && c.state !== "none" && (
          <Badge tone={c.state === "success" ? "ok" : c.state === "failure" ? "bad" : "info"} title={c.failed.join(", ") || undefined}>
            {c.state === "success" ? "✓ checks pass" : c.state === "failure" ? `✕ ${c.failed.length} failing` : `● ${c.pending} running`}
          </Badge>
        )}
        {review && <span>by @{pr.author}</span>}
        <span className="ml-auto">{ago(pr.updated)}</span>
      </div>
    </li>
  );
}

export function WorkPanel({ tab, onTab, scope, multi, onBuild, onOpenJob, className }: { tab: WorkKind; onTab: (k: WorkKind) => void; scope: string; multi: boolean; onBuild: (i: WorkItem) => void; onOpenJob: (id: string) => void; className?: string }) {
  const { data: me } = useMe();
  const group = me?.mode === "group";
  const { data: accounts } = useAccounts(group);
  const lists = { jira: useWork("jira"), issues: useWork("issues"), prs: useWork("prs"), reviews: useWork("reviews") };
  const refresh = useRefreshWork();
  const toast = useToast();
  const [refreshing, setRefreshing] = useState(false);
  const inScope = (ws: string) => scope === "all" || ws.toLowerCase() === scope.toLowerCase();
  const current = lists[tab];
  const items = (current.data?.items ?? []).filter((i) => inScope(i.workspace));
  const errors = Object.entries(current.data?.errors ?? {}).filter(([ws]) => ws === "" || inScope(ws));
  const noCompany = group && me && Object.keys(me.user.memberships || {}).length === 0 && !me.user.is_group_admin;

  const count = (k: WorkKind) => (lists[k].data?.items ?? []).filter((i) => inScope(i.workspace)).length;

  return (
    <Card className={cn("flex min-h-0 flex-col", className)} aria-labelledby="work-h">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3 sm:px-5">
        <h2 id="work-h" className="text-[15px] font-semibold tracking-tight">Your work</h2>
        <div className="flex items-center gap-1">
          <IconButton
            label="Refresh from Jira and GitHub"
            onClick={async () => {
              setRefreshing(true);
              await refresh().catch((e) => toast(String(e.message || e), "bad"));
              setRefreshing(false);
            }}
          >
            <RefreshCw className={cn(refreshing && "animate-spin")} />
          </IconButton>
        </div>
        <Segmented
          className="w-full"
          size="sm"
          label="Kind of work"
          value={tab}
          onChange={onTab}
          items={[
            { value: "jira", label: "Jira", count: count("jira") },
            { value: "issues", label: "Issues", count: count("issues") },
            { value: "prs", label: "My PRs", count: count("prs") },
            { value: "reviews", label: "Reviews", count: count("reviews") },
          ]}
        />
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto scroll-thin">
        {noCompany ? (
          <Empty icon={<Inbox />} title="You aren't in a company yet">
            {accounts?.atlassian && !accounts.atlassian.connected
              ? "Connect your Atlassian account: you'll join every company whose Jira you can open. Or ask a group admin to add your email domain."
              : "Ask a group admin to add your email or email domain to a company."}
          </Empty>
        ) : current.isPending ? (
          <Loading label={`Loading your ${WORK_NOUN[tab]}`} />
        ) : current.data && !current.data.enabled ? (
          <Empty icon={<Inbox />} title={`No ${WORK_NOUN[tab]} yet`}>
            {group ? NOT_CONNECTED[tab] : <code className="text-xs">{NOT_CONFIGURED[tab]}</code>}
          </Empty>
        ) : (
          <>
            {current.isError && (
              <p role="alert" className="flex items-center gap-2 border-b border-line bg-bad-soft px-5 py-2.5 text-[13px] text-bad">
                <CircleExclamationPoint className="size-4 shrink-0" /> {String((current.error as Error).message)}
              </p>
            )}
            {errors.map(([ws, msg]) => (
              <div key={ws} role="alert" className="border-b border-line bg-bad-soft/60 px-5 py-2.5 text-[13px]">
                <p className="flex items-center gap-2 font-medium text-bad">
                  <CircleExclamationPoint className="size-4 shrink-0" />
                  {ws ? <CompanyBadge id={ws} className="text-bad" /> : null} Couldn't load your {WORK_NOUN[tab]}
                </p>
                <p className="mt-0.5 line-clamp-2 text-muted">{msg}</p>
              </div>
            ))}
            {items.length === 0 && errors.length === 0 ? (
              <Empty icon={tab === "prs" || tab === "reviews" ? <GitPullRequest /> : <Inbox />} title={`No ${WORK_NOUN[tab]} for you right now`}>
                {tab === "jira" || tab === "issues" ? "Tickets assigned to you show up here, ready to build." : null}
              </Empty>
            ) : (
              <ul className="divide-y divide-line">
                {tab === "jira" || tab === "issues"
                  ? (items as WorkItem[]).map((i) => <TicketRow key={`${i.workspace}:${i.key}`} item={i} multi={multi} onBuild={onBuild} onOpenJob={onOpenJob} />)
                  : (items as PullRequest[]).map((p) => <PrRow key={p.url} pr={p} multi={multi} review={tab === "reviews"} />)}
              </ul>
            )}
          </>
        )}
      </div>
      {(tab === "prs" || tab === "reviews") && items.length > 0 && (
        <p className="flex items-center gap-1.5 border-t border-line px-5 py-2 text-xs text-muted">
          <ExternalLink className="size-3.5" /> Pull requests open on GitHub.
        </p>
      )}
    </Card>
  );
}
