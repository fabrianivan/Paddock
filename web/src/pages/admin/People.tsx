import { useQuery } from "@tanstack/react-query";
import { BudgetMeter, CompanyBadge } from "@/components/bits";
import { Badge, Card, CardHeader, Loading } from "@/components/ui";
import { api } from "@/lib/api";
import { ago, fullTime, money } from "@/lib/format";
import type { Person } from "@/lib/types";
import { DataTable, PersonCell } from "./common";

export const usePeople = () => useQuery({ queryKey: ["admin", "people"], queryFn: () => api.get<Person[]>("/admin/people") });

export function People({ groupView }: { groupView: boolean }) {
  const { data: people, isPending } = usePeople();
  return (
    <Card>
      <CardHeader title="People" description="Everyone who has signed in, their companies, their connected accounts and this month's spend." />
      <div className="border-t border-line">
        {isPending || !people ? (
          <Loading rows={4} />
        ) : (
          <DataTable
            rows={people}
            rowKey={(p) => p.id}
            empty="Nobody has signed in yet."
            columns={[
              {
                label: "Person",
                lead: true,
                render: (p) => (
                  <div className="flex flex-wrap items-center gap-2">
                    <PersonCell name={p.name} email={p.email} />
                    {p.is_group_admin && <Badge tone="accent">Group admin</Badge>}
                  </div>
                ),
              },
              {
                label: "Companies",
                render: (p) => {
                  const roles = Object.entries(p.roles);
                  return roles.length ? (
                    <div className="flex flex-wrap gap-1.5">
                      {roles.map(([ws, role]) => (
                        <span key={ws} className="inline-flex items-center gap-1.5">
                          <CompanyBadge id={ws} className="text-fg" />
                          {role === "admin" && <Badge tone="accent">admin</Badge>}
                        </span>
                      ))}
                    </div>
                  ) : (
                    <span className="text-muted">{p.is_group_admin ? "All, as group admin" : "No company yet"}</span>
                  );
                },
              },
              {
                label: "Accounts",
                render: (p) =>
                  p.accounts.length ? (
                    <div className="flex flex-wrap gap-1.5">
                      {p.accounts.map((a) => (
                        <Badge key={a.provider} tone={a.status === "ok" ? "ok" : "bad"} title={a.login}>
                          {a.provider === "atlassian" ? "Atlassian" : "GitHub"}
                          {a.status === "ok" ? "" : ": reconnect"}
                        </Badge>
                      ))}
                    </div>
                  ) : (
                    <span className="text-muted">Not connected</span>
                  ),
              },
              { label: "Last sign-in", render: (p) => <span className="text-muted" title={fullTime(p.last_login_at)}>{ago(p.last_login_at)}</span> },
              { label: "This month", className: "tabular-nums", render: (p) => money(p.spent_usd) },
              ...(groupView ? [{ label: "Personal budget", className: "sm:min-w-48", render: (p: Person) => p.budget && <BudgetMeter b={p.budget} compact /> }] : []),
            ]}
          />
        )}
      </div>
    </Card>
  );
}
