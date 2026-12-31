// Spend & budgets: this month (or an earlier one), every budget, who spent what, on which models.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ChevronLeft, ChevronRight, Pencil } from "lucide-react";
import { useEffect, useMemo, useRef, useState, type FormEvent } from "react";
import { BudgetMeter, CompanyBadge } from "@/components/bits";
import { Button, Card, CardHeader, Dialog, Field, IconButton, Input, Loading } from "@/components/ui";
import { useToast } from "@/components/toast";
import { api } from "@/lib/api";
import { cn, count, money, monthName, shiftMonth, thisMonth } from "@/lib/format";
import type { AdminSummary, Budget } from "@/lib/types";
import { DataTable, PersonCell, StatCard } from "./common";

const SOURCE: Record<string, string> = { admin: "set by an admin", config: "from the config file", default: "the default" };

function niceCeil(v: number) {
  const p = 10 ** Math.floor(Math.log10(v));
  for (const k of [1, 2, 2.5, 5, 10]) if (k * p >= v) return k * p;
  return 10 * p;
}

/** One series of daily spend: thin bars on a baseline, a tooltip on hover or focus, and a table. */
function DailyChart({ month, daily }: { month: string; daily: AdminSummary["daily"] }) {
  const [hover, setHover] = useState<number | null>(null);
  const box = useRef<HTMLDivElement>(null);
  const [y, m] = month.split("-").map(Number);
  const nDays = new Date(Date.UTC(y, m, 0)).getUTCDate();
  const today = new Date().toISOString().slice(0, 10);
  const days = useMemo(() => {
    const byDate = new Map(daily.map((d) => [d.date, d.spent_usd]));
    return Array.from({ length: nDays }, (_, i) => {
      const date = `${month}-${String(i + 1).padStart(2, "0")}`;
      return { day: i + 1, date, v: byDate.get(date) ?? 0, future: date > today };
    });
  }, [daily, month, nDays, today]);
  const max = Math.max(...days.map((d) => d.v), 0);
  const top = niceCeil(Math.max(max, 1));
  const W = 720, H = 190, L = 44, R = 6, T = 10, B = 22;
  const iw = W - L - R, ih = H - T - B, step = iw / nDays, bw = Math.max(2, step - 3);
  const yOf = (v: number) => T + ih - (v / top) * ih;
  const h = hover != null ? days[hover] : null;
  return (
    <div className="space-y-2">
      <div ref={box} className="relative">
        <svg viewBox={`0 0 ${W} ${H}`} className="h-auto w-full" role="img" aria-label={`Daily spend in ${monthName(month)}, highest ${money(max, true)}`} onMouseLeave={() => setHover(null)}>
          {[0, top / 2, top].map((t) => (
            <g key={t}>
              <line x1={L} x2={W - R} y1={yOf(t)} y2={yOf(t)} className={t === 0 ? "stroke-line-strong" : "stroke-line"} strokeDasharray={t === 0 ? undefined : "3 4"} />
              <text x={L - 8} y={yOf(t) + 4} textAnchor="end" className="fill-muted text-[11px]">{money(t, true).replace(".00", "")}</text>
            </g>
          ))}
          {days.map((d, i) => {
            const bx = L + i * step + (step - bw) / 2;
            const y0 = yOf(0);
            const y1 = Math.min(yOf(d.v), y0 - 1.5);
            const r = Math.min(3, bw / 2, y0 - y1);
            return (
              <g key={d.date}>
                {d.v > 0 && (
                  <path
                    d={`M${bx},${y0} V${y1 + r} Q${bx},${y1} ${bx + r},${y1} H${bx + bw - r} Q${bx + bw},${y1} ${bx + bw},${y1 + r} V${y0} Z`}
                    className={cn("fill-accent transition-opacity", hover != null && hover !== i && "opacity-40")}
                  />
                )}
                {[1, 8, 15, 22, 29].includes(d.day) && (
                  <text x={L + i * step + step / 2} y={H - 5} textAnchor="middle" className="fill-muted text-[11px]">{d.day}</text>
                )}
                <rect x={L + i * step} y={T} width={step} height={ih} fill="transparent" onMouseEnter={() => setHover(i)} />
              </g>
            );
          })}
        </svg>
        {h && (
          <div
            className="pointer-events-none absolute -translate-x-1/2 -translate-y-full rounded-md border border-line bg-surface px-2 py-1 text-xs whitespace-nowrap shadow-md"
            style={{ left: `${((L + hover! * step + step / 2) / W) * 100}%`, top: `${(yOf(h.v) / H) * 100}%` }}
          >
            <b>{new Date(`${h.date}T00:00:00Z`).toLocaleDateString("en-US", { month: "short", day: "numeric", timeZone: "UTC" })}</b> {h.future ? "not yet" : money(h.v, true)}
          </div>
        )}
      </div>
      <details className="text-[13px]">
        <summary className="cursor-pointer text-muted hover:text-fg">Show as a table</summary>
        <table className="mt-2 w-full max-w-xs text-sm">
          <tbody className="divide-y divide-line">
            {days.filter((d) => !d.future).map((d) => (
              <tr key={d.date}>
                <td className="py-1 text-muted">{d.date}</td>
                <td className="py-1 text-right tabular-nums">{money(d.v, true)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </div>
  );
}

function BudgetDialog({ edit, onClose, onSaved }: { edit: { scope: string; label: string; b: Budget | null } | null; onClose: () => void; onSaved: () => void }) {
  const [amount, setAmount] = useState("");
  const [busy, setBusy] = useState(false);
  const toast = useToast();
  const b = edit?.b;
  useEffect(() => setAmount(b && b.limit_usd > 0 ? String(b.limit_usd) : ""), [edit]);
  const save = async (value: number | null) => {
    if (!edit) return;
    setBusy(true);
    try {
      await api.put("/admin/budgets", { scope: edit.scope, monthly_usd: value });
      toast(value === null ? "Back to the default." : value === 0 ? "No limit now." : `Budget set to ${money(value)} a month.`, "ok");
      onSaved();
      onClose();
    } catch (e) {
      toast((e as Error).message, "bad");
    } finally {
      setBusy(false);
    }
  };
  const submit = (e: FormEvent) => {
    e.preventDefault();
    const v = Number(amount);
    if (!Number.isFinite(v) || v < 0 || amount.trim() === "") return toast("Enter an amount of $0 or more.", "bad");
    void save(Math.round(v * 100) / 100);
  };
  return (
    <Dialog
      open={Boolean(edit)}
      onClose={onClose}
      title={edit?.label}
      description={`This month: ${money(b?.spent_usd ?? 0, true)} spent. Now: ${b && b.limit_usd > 0 ? `${money(b.limit_usd)} a month` : "no limit"} (${SOURCE[b?.source || "default"]}).`}
      footer={
        <>
          {b?.source === "admin" && (
            <Button variant="ghost" className="mr-auto" onClick={() => save(null)} busy={busy}>
              Back to the default
            </Button>
          )}
          <Button variant="ghost" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" type="submit" form="budget-form" busy={busy}>
            Save
          </Button>
        </>
      }
    >
      <form id="budget-form" onSubmit={submit} key={edit?.scope}>
        <Field label="Monthly limit in US dollars" htmlFor="budget-amount" hint="0 means no limit. New jobs and follow-ups wait once it's used up.">
          <Input id="budget-amount" type="number" min={0} step="0.01" inputMode="decimal" value={amount} onChange={(e) => setAmount(e.target.value)} autoFocus />
        </Field>
      </form>
    </Dialog>
  );
}

export function Spend() {
  const [month, setMonth] = useState(thisMonth());
  const qc = useQueryClient();
  const { data: d, isPending } = useQuery({ queryKey: ["admin", "summary", month], queryFn: () => api.get<AdminSummary>(`/admin/summary?month=${month}`) });
  const [edit, setEdit] = useState<{ scope: string; label: string; b: Budget | null } | null>(null);

  if (isPending || !d) return <Card><Loading rows={5} /></Card>;

  const jobs: Record<string, number> = {};
  for (const c of d.companies) for (const [k, v] of Object.entries(c.jobs)) jobs[k] = (jobs[k] || 0) + v;
  const started = Object.values(jobs).reduce((a, b) => a + b, 0);
  const all = [d.group, ...d.companies.map((c) => c.budget), ...d.people.map((p) => p.budget)].filter(Boolean) as Budget[];
  const hot = all.filter((b) => b.state === "warn" || b.state === "over");
  const over = hot.filter((b) => b.state === "over").length;
  const editBtn = (scope: string, label: string, b: Budget | null) =>
    d.can_edit_budgets && (
      <Button size="sm" variant="ghost" onClick={() => setEdit({ scope, label, b })} aria-label={`Edit ${label}`}>
        <Pencil /> Edit
      </Button>
    );
  const names = d.companies_in_view;

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-[13px] text-muted">
          {d.is_group_admin ? "All companies. You can change budgets." : `${names.join(", ")}: spend inside ${names.length === 1 ? "this company" : "these companies"}. Group admins set the budgets.`}
        </p>
        <div className="flex items-center gap-1 rounded-lg border border-line bg-surface p-0.5">
          <IconButton label="Previous month" onClick={() => setMonth(shiftMonth(d.month, -1))}>
            <ChevronLeft />
          </IconButton>
          <span className="min-w-32 text-center text-sm font-medium">{monthName(d.month)}</span>
          <IconButton label="Next month" disabled={d.month >= thisMonth()} onClick={() => setMonth(shiftMonth(d.month, 1))} className="disabled:opacity-30">
            <ChevronRight />
          </IconButton>
        </div>
      </div>

      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <StatCard label={`Spent in ${monthName(d.month).split(" ")[0]}`} value={money(d.total_usd, true)} note={d.group ? (d.group.limit_usd > 0 ? `of ${money(d.group.limit_usd)} group budget` : "no group limit") : "in your companies"} />
        <StatCard label="Model calls" value={count(d.calls)} note={d.models.length ? `${d.models.length} model${d.models.length > 1 ? "s" : ""}` : "none yet"} />
        <StatCard label="Jobs started" value={count(started)} note={started ? `${count(jobs.done || 0)} done · ${count(jobs.failed || 0)} failed` : "none this month"} />
        <StatCard label="Budgets near or over" value={count(hot.length)} note={hot.length ? `${over} used up · ${hot.length - over} near the limit` : "all on track"} tone={hot.length ? "attention" : undefined} />
      </div>

      <Card>
        <CardHeader title="Daily spend" description="Model costs per day, in US dollars." />
        <div className="px-5 pb-5">
          <DailyChart month={d.month} daily={d.daily} />
        </div>
      </Card>

      <Card>
        <CardHeader title="Budgets" description={d.can_edit_budgets ? "Monthly limits. Jobs wait when one they count against is used up." : "Only group admins can change these."} />
        <ul className="divide-y divide-line border-t border-line">
          {d.group && (
            <li className="grid gap-2 px-5 py-3.5 sm:grid-cols-[12rem_minmax(0,1fr)_auto] sm:items-center sm:gap-6">
              <div>
                <p className="font-medium">Whole group</p>
                <p className="text-xs text-muted">{d.group.limit_usd > 0 || d.group.source !== "default" ? SOURCE[d.group.source] : ""}</p>
              </div>
              <BudgetMeter b={d.group} compact />
              {editBtn("group", "The group's monthly budget", d.group)}
            </li>
          )}
          {d.companies.map((c) => (
            <li key={c.id} className="grid gap-2 px-5 py-3.5 sm:grid-cols-[12rem_minmax(0,1fr)_auto] sm:items-center sm:gap-6">
              <div className="min-w-0">
                <CompanyBadge id={c.id} className="text-sm font-medium text-fg" />
                <p className="text-xs text-muted">{c.budget.limit_usd > 0 || c.budget.source !== "default" ? SOURCE[c.budget.source] : ""}</p>
              </div>
              <BudgetMeter b={c.budget} compact />
              {editBtn(`company:${c.id.toLowerCase()}`, `${c.name}'s monthly budget`, c.budget)}
            </li>
          ))}
        </ul>
      </Card>

      <Card>
        <CardHeader title="People" description={d.is_group_admin ? "Spend across every company, and each person's own limit." : "Spend inside your companies only."} />
        <div className="border-t border-line">
          <DataTable
            rows={d.people}
            rowKey={(p) => p.id}
            empty="Nobody has spent anything this month."
            columns={[
              { label: "Person", lead: true, render: (p) => <PersonCell name={p.name} email={p.email} /> },
              { label: "Spent", className: "tabular-nums", render: (p) => money(p.spent_usd) },
              ...(d.is_group_admin
                ? [{ label: "Personal budget", className: "sm:w-[45%]", render: (p: AdminSummary["people"][number]) => p.budget && (
                    <div className="flex items-center gap-2">
                      <div className="min-w-0 flex-1"><BudgetMeter b={p.budget} compact /></div>
                      {editBtn(`person:${p.id}`, `${p.name}'s monthly budget`, p.budget)}
                    </div>
                  ) }]
                : []),
            ]}
          />
        </div>
      </Card>

      <Card>
        <CardHeader title="Models" />
        <div className="border-t border-line">
          <DataTable
            rows={d.models}
            rowKey={(m) => m.model}
            empty="No model calls this month."
            columns={[
              { label: "Model", lead: true, render: (m) => <code className="font-mono text-[13px]">{m.model}</code> },
              { label: "Calls", className: "tabular-nums", render: (m) => count(m.calls) },
              { label: "Input tokens", className: "tabular-nums", render: (m) => count(m.input_tokens) },
              { label: "Output tokens", className: "tabular-nums", render: (m) => count(m.output_tokens) },
              { label: "Spent", className: "tabular-nums", render: (m) => money(m.spent_usd, true) },
            ]}
          />
        </div>
      </Card>

      <BudgetDialog
        edit={edit}
        onClose={() => setEdit(null)}
        onSaved={() => {
          void qc.invalidateQueries({ queryKey: ["admin"] });
          void qc.invalidateQueries({ queryKey: ["me"] });
        }}
      />
    </div>
  );
}
