// Small pieces shared by several pages.
import { Check, CircleExclamationPoint, TriangleExclamationPoint } from "lucide-react";
import { useWorkspaces } from "@/data";
import { cn, initial, money } from "@/lib/format";
import type { Budget } from "@/lib/types";
import { Badge, Dot } from "./ui";

export function CompanyBadge({ id, className }: { id: string | null | undefined; className?: string }) {
  const ws = useWorkspaces().get((id || "").toLowerCase());
  if (!id) return null;
  return (
    <span className={cn("inline-flex min-w-0 items-center gap-1.5 text-[12.5px] text-muted", className)} title={ws?.name || id}>
      <Dot color={ws?.color || "var(--line-strong)"} />
      <span className="truncate">{ws?.name || id}</span>
    </span>
  );
}

export function Avatar({ name, size = "md", className }: { name: string; size?: "sm" | "md" | "lg" | "xl"; className?: string }) {
  const sizes = { sm: "size-6 text-[11px]", md: "size-8 text-[13px]", lg: "size-10 text-sm", xl: "size-14 text-xl" };
  return (
    <span aria-hidden className={cn("inline-flex shrink-0 items-center justify-center rounded-full bg-accent-soft font-semibold text-accent", sizes[size], className)}>
      {initial(name)}
    </span>
  );
}

const METER = {
  ok: { bar: "bg-ok", tone: "ok" as const, icon: Check, text: "On track" },
  warn: { bar: "bg-warn", tone: "warn" as const, icon: TriangleExclamationPoint, text: "Near the limit" },
  over: { bar: "bg-bad", tone: "bad" as const, icon: CircleExclamationPoint, text: "Used up" },
};

/** A budget: spent of limit, with a bar and a worded state (never color alone). */
export function BudgetMeter({ b, compact }: { b: Budget; compact?: boolean }) {
  if (!(b.limit_usd > 0)) {
    return <p className="text-[13px] text-muted">{money(b.spent_usd)} spent · no limit</p>;
  }
  const share = b.spent_usd / b.limit_usd;
  const m = METER[b.state === "over" ? "over" : b.state === "warn" ? "warn" : "ok"];
  const Icon = m.icon;
  return (
    <div className={cn("min-w-0", compact ? "space-y-1" : "space-y-1.5")}>
      <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1 text-[13px]">
        <span className="tabular-nums">
          <b className="font-semibold">{money(b.spent_usd)}</b> <span className="text-muted">of {money(b.limit_usd)}</span>
        </span>
        <Badge tone={m.tone}>
          <Icon aria-hidden /> {m.text} · {Math.round(share * 100)}%
        </Badge>
      </div>
      <div
        className="h-1.5 overflow-hidden rounded-full bg-surface-2 ring-1 ring-line ring-inset"
        role="meter"
        aria-valuemin={0}
        aria-valuemax={b.limit_usd}
        aria-valuenow={Math.min(b.spent_usd, b.limit_usd)}
        aria-label={b.label}
      >
        <div className={cn("h-full rounded-full", m.bar)} style={{ width: `${Math.min(100, share * 100)}%` }} />
      </div>
    </div>
  );
}

export function SectionTitle({ children }: { children: React.ReactNode }) {
  return <h3 className="text-xs font-semibold tracking-wide text-muted uppercase">{children}</h3>;
}

export function KeyValue({ rows }: { rows: [React.ReactNode, React.ReactNode][] }) {
  return (
    <dl className="grid grid-cols-1 gap-x-6 gap-y-1 text-sm sm:grid-cols-[9rem_minmax(0,1fr)] sm:gap-y-3">
      {rows.map(([k, v], i) => (
        <div key={i} className="contents">
          <dt className="text-muted max-sm:mt-2 max-sm:text-[13px]">{k}</dt>
          <dd className="min-w-0">{v}</dd>
        </div>
      ))}
    </dl>
  );
}
