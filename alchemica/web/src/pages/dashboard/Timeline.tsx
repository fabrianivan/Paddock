// What the job did, as it happens: stages, steps, the agent's words and tool calls, test runs.
import { Ban, Bot, Check, ChevronRight, CircleExclamationPoint, GitPullRequest, ListChecks, Terminal, User, X } from "lucide-react";
import { useMemo, type ReactNode } from "react";
import { clock, cn, duration, money, safeUrl, statusLabel } from "@/lib/format";
import type { JobEvent } from "@/lib/types";
import { CompanyBadge } from "@/components/bits";
import { Badge } from "@/components/ui";

type Block =
  | { k: "stage"; id: number; stage: string; status: string; detail?: string }
  | { k: "step"; id: number; name: string; kind: string; hook: string; detail?: string; status?: string; exit?: number | null; tail?: string }
  | { k: "line"; id: number; ts: number; icon?: "user" | "bot"; children: ReactNode }
  | { k: "ticket"; id: number; d: Record<string, any> }
  | { k: "log"; id: number; stream: string; lines: string[] }
  | { k: "text"; id: number; text: string; sub?: boolean }
  | { k: "thinking"; id: number; text: string }
  | { k: "tool"; id: number; toolId: string; name: string; arg: string; command?: string; sub?: boolean; done?: { error: boolean; output?: string } }
  | { k: "card"; id: number; tone: "ok" | "bad" | "warn" | "neutral"; title: ReactNode; meta?: ReactNode; body?: string; pre?: string; preLabel?: string; action?: ReactNode }
  | { k: "user"; id: number; text: string };

export interface TimelineState {
  blocks: Block[];
  stages: Record<string, string>;
  todos: { content: string; status: string }[];
}

/** Turn the raw events into what's shown: tool results join their call, step results their start, logs merge. */
export function buildTimeline(events: JobEvent[], onDiff?: () => void): TimelineState {
  const blocks: Block[] = [];
  const stages: Record<string, string> = {};
  let todos: TimelineState["todos"] = [];
  const tools = new Map<string, Extract<Block, { k: "tool" }>>();
  const steps = new Map<string, Extract<Block, { k: "step" }>>();
  let lastLog: Extract<Block, { k: "log" }> | null = null;

  for (const ev of events) {
    const d = ev.data || {};
    if (ev.type !== "log") lastLog = null;
    switch (ev.type) {
      case "stage":
        stages[d.stage] = d.status;
        blocks.push({ k: "stage", id: ev.id, stage: d.stage, status: d.status, detail: d.detail });
        break;
      case "step": {
        if (d.status === "start") {
          const b: Extract<Block, { k: "step" }> = { k: "step", id: ev.id, name: d.name, kind: d.kind, hook: d.hook, detail: d.detail };
          steps.set(d.name, b);
          blocks.push(b);
        } else {
          const b = steps.get(d.name);
          if (b && d.status !== "skip") Object.assign(b, { status: d.status, exit: d.exit_code, tail: d.tail });
          else blocks.push({ k: "step", id: ev.id, name: d.name, kind: d.kind || "cmd", hook: d.hook || "", detail: d.detail, status: d.status });
        }
        break;
      }
      case "status":
        blocks.push({ k: "line", id: ev.id, ts: ev.ts, children: <>Status → <b className="font-medium">{statusLabel(d.status)}</b>{d.note ? ` (${d.note})` : ""}</> });
        break;
      case "ticket":
        blocks.push({ k: "ticket", id: ev.id, d });
        break;
      case "log":
        if (lastLog && lastLog.stream === d.stream) lastLog.lines.push(d.line);
        else {
          lastLog = { k: "log", id: ev.id, stream: d.stream, lines: [d.line] };
          blocks.push(lastLog);
        }
        break;
      case "agent.init":
        blocks.push({ k: "line", id: ev.id, ts: ev.ts, icon: "bot", children: <>Claude session started{d.model ? ` · ${d.model}` : ""}</> });
        break;
      case "agent.text":
        blocks.push({ k: "text", id: ev.id, text: String(d.text ?? ""), sub: d.sub });
        break;
      case "agent.thinking":
        blocks.push({ k: "thinking", id: ev.id, text: String(d.text ?? "") });
        break;
      case "agent.tool": {
        if (d.name === "TodoWrite") {
          todos = Array.isArray(d.todos) ? d.todos : [];
          blocks.push({ k: "line", id: ev.id, ts: ev.ts, icon: "bot", children: "Updated its plan" });
          break;
        }
        const b: Extract<Block, { k: "tool" }> = { k: "tool", id: ev.id, toolId: d.id, name: d.name, arg: String(d.command || d.path || d.pattern || d.description || d.input || ""), command: d.command, sub: d.sub };
        tools.set(d.id, b);
        blocks.push(b);
        break;
      }
      case "agent.tool_result": {
        const b = tools.get(d.id);
        if (b) b.done = { error: Boolean(d.is_error), output: d.output };
        break;
      }
      case "agent.denied":
        blocks.push({ k: "card", id: ev.id, tone: "warn", title: <>Blocked {d.tool}</>, meta: d.reason });
        break;
      case "agent.task":
        blocks.push({ k: "line", id: ev.id, ts: ev.ts, icon: "bot", children: `Subagent ${d.subtype || ""}: ${d.description || ""}` });
        break;
      case "agent.result":
        blocks.push({
          k: "card",
          id: ev.id,
          tone: d.is_error ? "bad" : "ok",
          title: d.is_error ? `Agent stopped: ${d.subtype}` : "Agent finished",
          meta: `${d.turns ?? 0} turns · ${money(d.cost_usd)} · ${duration((d.duration_ms || 0) / 1000)}`,
          body: d.result,
        });
        break;
      case "checks":
        blocks.push({ k: "card", id: ev.id, tone: d.passed ? "ok" : "bad", title: d.passed ? "Tests passed" : `Tests failed (exit ${d.exit_code})`, meta: <code className="font-mono text-xs">{d.command}</code>, pre: d.tail || "", preLabel: "Output" });
        break;
      case "diff":
        blocks.push({
          k: "card",
          id: ev.id,
          tone: "neutral",
          title: "Changes ready",
          meta: `${d.commits} commit${d.commits === 1 ? "" : "s"}${d.uncommitted ? " + uncommitted changes" : ""}`,
          pre: d.stat || "",
          action: onDiff && (
            <button type="button" onClick={onDiff} className="text-[13px] font-medium text-accent hover:underline">
              View the diff
            </button>
          ),
        });
        break;
      case "pr":
        blocks.push({
          k: "card",
          id: ev.id,
          tone: "ok",
          title: (
            <span className="inline-flex items-center gap-1.5">
              <GitPullRequest className="size-4" /> Pull request {d.draft && <Badge>draft</Badge>}
            </span>
          ),
          meta: (
            <a href={safeUrl(d.url)} target="_blank" rel="noopener noreferrer" className="break-all text-accent hover:underline">
              {d.url}
            </a>
          ),
        });
        break;
      case "error":
        blocks.push({ k: "card", id: ev.id, tone: "bad", title: "Error", body: d.message });
        break;
      case "user.message":
        blocks.push({ k: "user", id: ev.id, text: String(d.text ?? "") });
        break;
      case "user.approve":
        blocks.push({ k: "line", id: ev.id, ts: ev.ts, icon: "user", children: "You approved: pushing and opening the PR" });
        break;
      case "user.retry":
        blocks.push({ k: "line", id: ev.id, ts: ev.ts, icon: "user", children: "You asked for a retry" });
        break;
      case "user.step":
        blocks.push({ k: "line", id: ev.id, ts: ev.ts, icon: "user", children: <>You ran the step <b className="font-medium">{d.name}</b></> });
        break;
      default:
        blocks.push({ k: "line", id: ev.id, ts: ev.ts, children: `${ev.type} ${JSON.stringify(d)}` });
    }
  }
  return { blocks, stages, todos };
}

const TONE_CARD = {
  ok: "border-ok/30 bg-ok-soft/40",
  bad: "border-bad/30 bg-bad-soft/40",
  warn: "border-warn/30 bg-warn-soft/40",
  neutral: "border-line bg-surface",
};

function Details({ summary, children, className }: { summary: ReactNode; children: ReactNode; className?: string }) {
  return (
    <details className={cn("group", className)}>
      <summary className="flex cursor-pointer list-none items-center gap-1.5 text-[13px] text-muted select-none hover:text-fg [&::-webkit-details-marker]:hidden">
        <ChevronRight className="size-3.5 shrink-0 transition-transform group-open:rotate-90" aria-hidden />
        {summary}
      </summary>
      {children}
    </details>
  );
}

const STEP = { done: ["ok", "Passed"], warn: ["warn", "Failed (warning only)"], fail: ["bad", "Failed"], skip: ["neutral", "Skipped"] } as const;

function BlockView({ b }: { b: Block }) {
  switch (b.k) {
    case "stage": {
      const icon = { start: "▸", done: "✓", fail: "✕", skip: "–" }[b.status] || "▸";
      return (
        <p className={cn("text-[13px] font-medium", b.status === "fail" ? "text-bad" : b.status === "done" ? "text-ok" : "text-muted")}>
          {icon} <span className="capitalize">{b.stage}</span>
          {b.detail && <span className="font-normal text-muted"> — {b.detail}</span>}
        </p>
      );
    }
    case "step": {
      const st = b.status ? STEP[b.status as keyof typeof STEP] : undefined;
      return (
        <div className={cn("rounded-lg border px-3 py-2", st ? TONE_CARD[st[0]] : TONE_CARD.neutral)}>
          <div className="flex flex-wrap items-center gap-2 text-[13px]">
            <Badge tone={b.kind === "llm" ? "accent" : "neutral"}>{b.kind === "llm" ? "LLM step" : "step"}</Badge>
            <b className="font-medium">{b.name}</b>
            <span className="text-muted">{b.hook}</span>
            {b.detail && <code className="truncate font-mono text-xs text-muted">{b.detail}</code>}
            <span className="ml-auto text-xs font-medium">{st ? `${st[1]}${b.exit != null ? ` (exit ${b.exit})` : ""}` : "Running…"}</span>
          </div>
          {b.tail && (
            <Details summary="Output" className="mt-1.5">
              <pre className="pre mt-1.5 max-h-72 overflow-auto rounded-md bg-surface-2 p-2.5">{b.tail}</pre>
            </Details>
          )}
        </div>
      );
    }
    case "line":
      return (
        <p className="flex items-start gap-2 text-[13px] text-muted">
          <span className="shrink-0 font-mono text-[11.5px] tabular-nums">{clock(b.ts)}</span>
          {b.icon === "user" ? <User className="mt-0.5 size-3.5 shrink-0" /> : b.icon === "bot" ? <Bot className="mt-0.5 size-3.5 shrink-0" /> : null}
          <span className="min-w-0">{b.children}</span>
        </p>
      );
    case "ticket": {
      const d = b.d;
      return (
        <div className="rounded-lg border border-line bg-surface px-3 py-2">
          <div className="flex flex-wrap items-center gap-2 text-[13px]">
            <CompanyBadge id={d.workspace} />
            <b className="font-mono font-medium">{d.key}</b>
            {safeUrl(d.url) && (
              <a href={safeUrl(d.url)} target="_blank" rel="noopener noreferrer" className="text-accent hover:underline">
                open ↗
              </a>
            )}
            {d.status && <Badge>{d.status}</Badge>}
            {d.priority && <span className="text-muted">{d.priority}</span>}
          </div>
          {d.description && (
            <Details summary="Description" className="mt-1.5">
              <pre className="pre mt-1.5 max-h-80 overflow-auto rounded-md bg-surface-2 p-2.5">{d.description}</pre>
            </Details>
          )}
        </div>
      );
    }
    case "log":
      return (
        <Details summary={<span className="inline-flex items-center gap-1.5"><Terminal className="size-3.5" /> {b.stream} · {b.lines.length} line{b.lines.length === 1 ? "" : "s"}</span>}>
          <pre className="pre mt-1.5 max-h-80 overflow-auto rounded-md bg-surface-2 p-2.5">{b.lines.join("\n")}</pre>
        </Details>
      );
    case "text":
      return <div className={cn("text-sm leading-relaxed whitespace-pre-wrap break-words", b.sub && "border-l-2 border-line pl-3 text-muted")}>{b.text}</div>;
    case "thinking":
      return <div className="border-l-2 border-accent/30 pl-3 text-[13px] whitespace-pre-wrap break-words text-muted italic">{b.text}</div>;
    case "tool":
      return (
        <details className={cn("group rounded-lg border border-line bg-surface-2/50", b.sub && "ml-4")}>
          <summary className="flex cursor-pointer list-none items-center gap-2 px-2.5 py-1.5 text-[13px] select-none [&::-webkit-details-marker]:hidden">
            <ChevronRight className="size-3.5 shrink-0 text-muted transition-transform group-open:rotate-90" aria-hidden />
            <span className="shrink-0 font-medium">{b.name}</span>
            <span className="min-w-0 flex-1 truncate font-mono text-xs text-muted" title={b.arg}>{b.arg}</span>
            {b.done ? (
              b.done.error ? <X className="size-3.5 shrink-0 text-bad" aria-label="failed" /> : <Check className="size-3.5 shrink-0 text-ok" aria-label="done" />
            ) : (
              <span className="size-1.5 shrink-0 animate-pulse rounded-full bg-info" aria-label="running" />
            )}
          </summary>
          <div className="space-y-2 border-t border-line px-2.5 py-2">
            {b.command && b.command.length > 60 && <pre className="pre max-h-40 overflow-auto">{b.command}</pre>}
            {b.done?.output ? <pre className="pre max-h-80 overflow-auto text-muted">{b.done.output}</pre> : <p className="text-xs text-muted">{b.done ? "No output." : "Running…"}</p>}
          </div>
        </details>
      );
    case "card":
      return (
        <div className={cn("rounded-lg border px-3 py-2.5", TONE_CARD[b.tone])}>
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[13px]">
            <b className={cn("font-semibold", b.tone === "bad" && "text-bad", b.tone === "ok" && "text-ok", b.tone === "warn" && "text-warn")}>
              {b.tone === "bad" && <CircleExclamationPoint className="mr-1 inline size-4 align-[-3px]" />}
              {b.tone === "warn" && <Ban className="mr-1 inline size-4 align-[-3px]" />}
              {b.title}
            </b>
            {b.meta && <span className="min-w-0 text-muted">{b.meta}</span>}
            {b.action && <span className="ml-auto">{b.action}</span>}
          </div>
          {b.body && <div className="mt-2 text-sm leading-relaxed whitespace-pre-wrap break-words">{b.body}</div>}
          {b.pre !== undefined &&
            (b.preLabel ? (
              <Details summary={b.preLabel} className="mt-1.5">
                <pre className="pre mt-1.5 max-h-80 overflow-auto rounded-md bg-surface-2 p-2.5">{b.pre}</pre>
              </Details>
            ) : (
              b.pre && <pre className="pre mt-2 max-h-60 overflow-auto rounded-md bg-surface-2 p-2.5">{b.pre}</pre>
            ))}
        </div>
      );
    case "user":
      return (
        <div className="ml-auto max-w-[85%] rounded-2xl rounded-br-md bg-accent px-3.5 py-2 text-sm whitespace-pre-wrap break-words text-accent-fg">{b.text}</div>
      );
  }
}

export function Timeline({ blocks, loaded }: { blocks: Block[]; loaded: boolean }) {
  if (!blocks.length) return <p className="py-6 text-center text-[13px] text-muted">{loaded ? "No activity recorded yet." : "Loading the timeline…"}</p>;
  return (
    <div className="flex flex-col gap-2.5" aria-live="polite" aria-relevant="additions">
      {blocks.map((b) => (
        <BlockView key={`${b.k}-${b.id}`} b={b} />
      ))}
    </div>
  );
}

export function Plan({ todos }: { todos: TimelineState["todos"] }) {
  if (!todos.length) return null;
  return (
    <div className="rounded-lg border border-line bg-surface-2/50 px-3 py-2.5">
      <p className="mb-1.5 flex items-center gap-1.5 text-[13px] font-medium">
        <ListChecks className="size-4 text-accent" /> The agent's plan
      </p>
      <ol className="space-y-1 text-[13px]">
        {todos.map((t, i) => (
          <li key={i} className={cn("flex items-start gap-2", t.status === "completed" && "text-muted line-through", t.status === "in_progress" && "font-medium")}>
            <span className="mt-0.5 shrink-0 text-xs">{t.status === "completed" ? "✓" : t.status === "in_progress" ? "▸" : "○"}</span>
            {t.content}
          </li>
        ))}
      </ol>
    </div>
  );
}

export function useTimeline(events: JobEvent[], onDiff?: () => void) {
  return useMemo(() => buildTimeline(events, onDiff), [events, onDiff]);
}
