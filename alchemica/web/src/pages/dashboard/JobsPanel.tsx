import { Briefcase } from "lucide-react";
import { ago, cn, money } from "@/lib/format";
import type { Job } from "@/lib/types";
import { CompanyBadge } from "@/components/bits";
import { ACTIVE, Card, Empty, Loading, StatusPill } from "@/components/ui";

export function JobsPanel({ jobs, loading, selected, onSelect, multi, className }: { jobs: Job[]; loading: boolean; selected: string | null; onSelect: (id: string) => void; multi: boolean; className?: string }) {
  const active = jobs.filter((j) => ACTIVE.has(j.status)).length;
  const waiting = jobs.filter((j) => j.status === "awaiting_approval").length;
  return (
    <Card className={cn("flex min-h-0 flex-col", className)} aria-labelledby="jobs-h">
      <div className="flex items-center justify-between gap-2 border-b border-line px-4 py-3 sm:px-5">
        <h2 id="jobs-h" className="text-[15px] font-semibold tracking-tight">Jobs</h2>
        <p className="text-[13px] text-muted">
          {[active > 0 && `${active} running`, waiting > 0 && `${waiting} waiting on you`].filter(Boolean).join(" · ")}
        </p>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto scroll-thin">
        {loading ? (
          <Loading label="Loading jobs" />
        ) : jobs.length === 0 ? (
          <Empty icon={<Briefcase />} title="No jobs yet">
            Press Build on a ticket, or type a command above.
          </Empty>
        ) : (
          <ul className="divide-y divide-line">
            {jobs.map((j) => {
              const on = selected === j.id;
              return (
                <li key={j.id}>
                  <button
                    type="button"
                    onClick={() => onSelect(j.id)}
                    aria-current={on ? "true" : undefined}
                    className={cn("block w-full px-4 py-3 text-left transition-colors sm:px-5", on ? "bg-accent-soft/60" : "hover:bg-surface-2/60")}
                  >
                    <div className="flex min-w-0 items-baseline gap-2">
                      <span className="shrink-0 font-mono text-[12.5px] font-medium">{j.ref ? j.ref.replace(/^.*\//, "") : j.id}</span>
                      <span className="truncate text-sm" title={j.title}>{j.title}</span>
                    </div>
                    <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-[12.5px] text-muted">
                      {multi && <CompanyBadge id={j.workspace} />}
                      <StatusPill status={j.status} />
                      {j.stage && ACTIVE.has(j.status) && <span>{j.stage}</span>}
                      <span className="ml-auto flex items-center gap-3 tabular-nums">
                        {j.cost_usd > 0 && <span>{money(j.cost_usd)}</span>}
                        <span>{ago(j.created_at)}</span>
                      </span>
                    </div>
                  </button>
                </li>
              );
            })}
          </ul>
        )}
      </div>
    </Card>
  );
}
