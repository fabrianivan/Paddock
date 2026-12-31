import type { ReactNode } from "react";
import { cn } from "@/lib/format";
import { Avatar } from "@/components/bits";

export interface Column<T> {
  label: string;
  render: (row: T) => ReactNode;
  className?: string;
  /** the row's title on phones (shown without its label) */
  lead?: boolean;
}

/** A table on wide screens; on phones each row becomes a small card of "label: value" lines. */
export function DataTable<T>({ columns, rows, rowKey, empty }: { columns: Column<T>[]; rows: T[]; rowKey: (r: T) => string | number; empty: ReactNode }) {
  if (!rows.length) return <p className="px-5 py-8 text-center text-sm text-muted">{empty}</p>;
  return (
    <div className="overflow-x-auto max-sm:overflow-visible">
      <table className="w-full text-sm max-sm:block">
        <thead className="border-b border-line text-left text-xs text-muted max-sm:hidden">
          <tr>
            {columns.map((c) => (
              <th key={c.label} scope="col" className={cn("px-4 py-2 font-medium first:pl-5 last:pr-5", c.className)}>
                {c.label}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="divide-y divide-line max-sm:block">
          {rows.map((r) => (
            <tr key={rowKey(r)} className="align-top hover:bg-surface-2/50 max-sm:block max-sm:space-y-1.5 max-sm:px-4 max-sm:py-3">
              {columns.map((c) => (
                <td
                  key={c.label}
                  data-label={c.label}
                  className={cn(
                    "px-4 py-3 first:pl-5 last:pr-5 max-sm:grid max-sm:grid-cols-[6.5rem_minmax(0,1fr)] max-sm:items-start max-sm:gap-3 max-sm:p-0 max-sm:first:pl-0 max-sm:last:pr-0",
                    "max-sm:before:text-xs max-sm:before:text-muted max-sm:before:content-[attr(data-label)]",
                    c.lead && "max-sm:block max-sm:pb-1 max-sm:before:hidden",
                    c.className,
                  )}
                >
                  {c.render(r)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

export function PersonCell({ name, email }: { name: string; email?: string }) {
  return (
    <div className="flex min-w-0 items-center gap-2.5">
      <Avatar name={name || email || "?"} size="sm" />
      <div className="min-w-0">
        <p className="truncate font-medium">{name || email}</p>
        {email && email !== name && <p className="truncate text-xs text-muted">{email}</p>}
      </div>
    </div>
  );
}

export function StatCard({ label, value, note, tone }: { label: string; value: string; note: string; tone?: "attention" }) {
  return (
    <div className={cn("rounded-xl border bg-surface px-4 py-3 shadow-xs", tone === "attention" ? "border-warn/40 bg-warn-soft/40" : "border-line")}>
      <p className="text-[13px] text-muted">{label}</p>
      <p className="mt-1 text-2xl font-semibold tracking-tight tabular-nums">{value}</p>
      <p className={cn("mt-0.5 truncate text-xs", tone === "attention" ? "text-warn" : "text-muted")}>{note}</p>
    </div>
  );
}
