import { useQuery } from "@tanstack/react-query";
import { ExternalLink } from "lucide-react";
import { useState } from "react";
import { CompanyBadge } from "@/components/bits";
import { Card, CardHeader, Loading, Select, StatusPill } from "@/components/ui";
import { useConfig } from "@/data";
import { api } from "@/lib/api";
import { ago, fullTime, money, safeUrl } from "@/lib/format";
import { Link } from "@/lib/router";
import type { AdminJob } from "@/lib/types";
import { DataTable } from "./common";
import { usePeople } from "./People";

const STATUSES = ["queued", "running", "publishing", "awaiting_approval", "done", "failed", "cancelled"];

export function Jobs() {
  const { data: config } = useConfig();
  const { data: people } = usePeople();
  const [filter, setFilter] = useState({ workspace: "", status: "", owner: "" });
  const q = new URLSearchParams(Object.entries(filter).filter(([, v]) => v));
  const { data: jobs, isPending } = useQuery({ queryKey: ["admin", "jobs", q.toString()], queryFn: () => api.get<AdminJob[]>(`/admin/jobs?${q}`) });
  const set = (k: keyof typeof filter) => (e: React.ChangeEvent<HTMLSelectElement>) => setFilter((f) => ({ ...f, [k]: e.target.value }));
  return (
    <Card>
      <CardHeader
        title="Jobs"
        description="Every job in the companies you look after."
        actions={
          <>
            {(config?.workspaces.length ?? 0) > 1 && (
              <Select aria-label="Company" value={filter.workspace} onChange={set("workspace")}>
                <option value="">All companies</option>
                {config!.workspaces.map((w) => <option key={w.id} value={w.id}>{w.name}</option>)}
              </Select>
            )}
            <Select aria-label="Status" value={filter.status} onChange={set("status")}>
              <option value="">Any status</option>
              {STATUSES.map((s) => <option key={s} value={s}>{s.replace("_", " ")}</option>)}
            </Select>
            <Select aria-label="Person" value={filter.owner} onChange={set("owner")}>
              <option value="">Anyone</option>
              {(people ?? []).map((p) => <option key={p.id} value={p.id}>{p.name || p.email}</option>)}
            </Select>
          </>
        }
      />
      <div className="border-t border-line">
        {isPending || !jobs ? (
          <Loading rows={4} />
        ) : (
          <DataTable
            rows={jobs}
            rowKey={(j) => j.id}
            empty="No jobs match."
            columns={[
              {
                label: "Job",
                lead: true,
                className: "sm:max-w-md",
                render: (j) => (
                  <div className="min-w-0">
                    <p className="flex min-w-0 items-baseline gap-2">
                      {j.ref && <code className="shrink-0 font-mono text-[12.5px] font-medium">{j.ref}</code>}
                      <span className="truncate" title={j.title}>{j.source === "adhoc" || j.title !== j.ref ? j.title : ""}</span>
                    </p>
                    {j.error && j.status === "failed" && <p className="mt-0.5 text-xs break-words text-bad">{j.error.split("\n")[0]}</p>}
                  </div>
                ),
              },
              { label: "Company", render: (j) => <CompanyBadge id={j.workspace} /> },
              { label: "Person", render: (j) => <span title={j.owner.email}>{j.owner.name}</span> },
              { label: "Status", render: (j) => <StatusPill status={j.status} /> },
              { label: "Cost", className: "tabular-nums", render: (j) => money(j.cost_usd) },
              { label: "Started", render: (j) => <span className="text-muted" title={fullTime(j.created_at)}>{ago(j.created_at)}</span> },
              {
                label: "Links",
                render: (j) => (
                  <span className="flex flex-wrap gap-3 text-[13px] whitespace-nowrap">
                    <Link to={`/jobs/${j.id}`} className="font-medium text-accent hover:underline">Open job</Link>
                    {safeUrl(j.pr_url) && (
                      <a href={safeUrl(j.pr_url)} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-muted hover:text-fg">
                        PR <ExternalLink className="size-3" />
                      </a>
                    )}
                  </span>
                ),
              },
            ]}
          />
        )}
      </div>
    </Card>
  );
}
