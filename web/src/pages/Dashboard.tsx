// The dashboard. Wide screens: work | jobs | the open job. Medium: work or jobs | the job.
// Phones: one at a time, with a switch, and the page scrolls normally.
import { useQueryClient } from "@tanstack/react-query";
import { Briefcase } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { AccountsBanner, PageShell } from "@/components/AppShell";
import { Card, Empty, Segmented } from "@/components/ui";
import { useToast } from "@/components/toast";
import { useConfig, useJobs, useLiveJobs, useMe, type WorkKind } from "@/data";
import { cn, statusLabel } from "@/lib/format";
import { useDocumentTitle, useMediaQuery } from "@/lib/hooks";
import { navigate, useLocation } from "@/lib/router";
import type { Job, WorkItem } from "@/lib/types";
import { BuildDialog } from "./dashboard/BuildDialog";
import { CommandBar } from "./dashboard/CommandBar";
import { JobDetail } from "./dashboard/JobDetail";
import { JobsPanel } from "./dashboard/JobsPanel";
import { CompanyScope, StatTiles, useStats } from "./dashboard/Overview";
import { WorkPanel } from "./dashboard/WorkPanel";

type View = "work" | "jobs" | "job";

export function Dashboard() {
  const { data: config } = useConfig();
  const { data: me } = useMe();
  const { data: jobs, isPending: jobsLoading } = useJobs();
  const toast = useToast();
  const qc = useQueryClient();
  const { pathname, search } = useLocation();
  const wide = useMediaQuery("(min-width: 1280px)");
  const medium = useMediaQuery("(min-width: 768px)");
  useDocumentTitle(config?.title);

  const selected = pathname.match(/^\/jobs\/([0-9a-f]+)/)?.[1] ?? null;
  const [scope, setScope] = useState("all");
  const [tab, setTab] = useState<WorkKind>("jira");
  const [left, setLeft] = useState<"work" | "jobs">(search.get("view") === "jobs" ? "jobs" : "work");
  const [building, setBuilding] = useState<WorkItem | null>(null);

  // a ticket's row shows its latest job, and spend moves as jobs run
  const refreshAround = () => {
    void qc.invalidateQueries({ queryKey: ["work", "jira"] });
    void qc.invalidateQueries({ queryKey: ["work", "issues"] });
    void qc.invalidateQueries({ queryKey: ["me"] });
  };
  const live = useLiveJobs((job, prev) => {
    if (!prev || prev.status !== job.status) refreshAround();
    if (prev && prev.status !== job.status && ["awaiting_approval", "done", "failed"].includes(job.status)) {
      toast(`Job ${job.id} (${job.ref || job.title}) → ${job.status === "awaiting_approval" ? "needs your approval" : statusLabel(job.status)}`, job.status === "failed" ? "bad" : "ok");
    }
  });

  // tell the user about ?connected= / ?connect_error= (coming back from connecting an account)
  useEffect(() => {
    const ok = search.get("connected");
    const err = search.get("connect_error");
    if (ok) toast(`${ok === "atlassian" ? "Atlassian" : ok === "github" ? "GitHub" : ok} connected. Your work there is loading.`, "ok");
    if (err) toast(err, "bad");
    if (ok || err) navigate(pathname, { replace: true });
  }, [search, pathname, toast]);

  const companies = config?.workspaces ?? [];
  const multi = companies.length > 1;
  const inScope = (ws: string) => scope === "all" || ws.toLowerCase() === scope.toLowerCase();
  const myJobs = useMemo(() => (jobs ?? []).filter((j) => inScope(j.workspace)).sort((a, b) => b.created_at - a.created_at), [jobs, scope]);
  const { stats, loaded, perCompany } = useStats(scope, jobs ?? []);
  const view: View = selected && !medium ? "job" : left;

  const openJob = (id: string) => navigate(`/jobs/${id}`);
  const closeJob = () => navigate(left === "jobs" ? "/?view=jobs" : "/");
  const openWork = (kind: WorkKind) => {
    setTab(kind);
    setLeft("work");
    if (selected && !medium) closeJob();
  };
  const openFirstWaiting = () => {
    const job = myJobs.filter((j) => j.status === "awaiting_approval").sort((a, b) => b.updated_at - a.updated_at)[0];
    if (job) openJob(job.id);
    else toast("Nothing is waiting for your approval.");
  };
  const onStarted = (job: Job) => {
    refreshAround();
    openJob(job.id);
  };

  const work = <WorkPanel tab={tab} onTab={setTab} scope={scope} multi={multi} onBuild={setBuilding} onOpenJob={openJob} className="md:h-full" />;
  const jobsPanel = <JobsPanel jobs={myJobs} loading={jobsLoading} selected={selected} onSelect={openJob} multi={multi} className="md:h-full" />;
  const detail = selected ? (
    <JobDetail key={selected} id={selected} onBack={medium ? undefined : closeJob} className="md:h-full" />
  ) : (
    <Card className="grid place-items-center md:h-full">
      <Empty icon={<Briefcase />} title="No job open">
        Pick a job to follow it live, or press Build on a ticket.
      </Empty>
    </Card>
  );
  const waiting = myJobs.filter((j) => j.status === "awaiting_approval").length;
  const leftSwitch = (
    <Segmented
      label="Show"
      value={left}
      onChange={(v) => {
        setLeft(v);
        if (selected && !medium) closeJob();
      }}
      items={[
        { value: "work", label: "Work" },
        { value: "jobs", label: "Jobs", count: myJobs.length, attention: waiting > 0 },
      ]}
    />
  );

  return (
    <PageShell live={live}>
      <AccountsBanner />
      <main id="main" className={cn("mx-auto flex max-w-[1600px] flex-col gap-4 px-4 py-4 sm:px-6 sm:py-5", medium && "h-[calc(100dvh-3.5rem)] min-h-[40rem]")}>
        <div className="shrink-0 space-y-3">
          <CommandBar onJob={onStarted} />
          <CompanyScope scope={scope} onScope={setScope} companies={companies} me={me} perCompany={perCompany} loaded={loaded} />
          {!(selected && !medium) && <StatTiles stats={stats} loaded={loaded} onOpen={openWork} onApprove={openFirstWaiting} />}
        </div>

        {wide ? (
          <div className="grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_minmax(0,0.85fr)_minmax(0,1.35fr)] gap-4">
            {work}
            {jobsPanel}
            {detail}
          </div>
        ) : medium ? (
          <div className="grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_minmax(0,1.25fr)] gap-4">
            <div className="flex min-h-0 flex-col gap-3">
              {leftSwitch}
              <div className="min-h-0 flex-1">{left === "work" ? work : jobsPanel}</div>
            </div>
            {detail}
          </div>
        ) : (
          <div className="space-y-3">
            {view === "job" ? detail : (
              <>
                {leftSwitch}
                {left === "work" ? work : jobsPanel}
              </>
            )}
          </div>
        )}
      </main>
      <BuildDialog item={building} onClose={() => setBuilding(null)} onStarted={onStarted} />
    </PageShell>
  );
}
