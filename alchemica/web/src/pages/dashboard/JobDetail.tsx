// One job: where it is, what it did (live), its changes, and what you can do next.
import { useQuery } from "@tanstack/react-query";
import { ArrowLeft, Ban, Check, ExternalLink, FileDiff, Play, RotateCcw, Send, Square } from "lucide-react";
import { useCallback, useEffect, useLayoutEffect, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { useJobs, useUpsertJob } from "@/data";
import { api } from "@/lib/api";
import { cn, duration, money, safeUrl } from "@/lib/format";
import { useTick } from "@/lib/hooks";
import { useEventStream } from "@/lib/sse";
import type { Job, JobEvent, Step } from "@/lib/types";
import { CompanyBadge } from "@/components/bits";
import { ACTIVE, Badge, Button, Card, Empty, Loading, Segmented, StatusPill, Textarea } from "@/components/ui";
import { useToast } from "@/components/toast";
import { DiffView } from "./DiffView";
import { Plan, Timeline, useTimeline } from "./Timeline";

const STAGES = ["ticket", "workspace", "agent", "checks", "review", "publish"];
const IDLE = new Set(["awaiting_approval", "done", "failed", "cancelled"]);

function Stepper({ job, stages }: { job: Job; stages: Record<string, string> }) {
  return (
    <ol className="flex flex-wrap gap-1.5" aria-label="Progress">
      {STAGES.map((s) => {
        let st = stages[s] || "";
        if (s === "review" && job.status === "awaiting_approval") st = "wait";
        const label = { done: "done", fail: "failed", skip: "skipped", start: "in progress", wait: "waiting for you" }[st] || "not started";
        return (
          <li
            key={s}
            aria-label={`${s}: ${label}`}
            className={cn(
              "inline-flex h-7 items-center gap-1.5 rounded-full border px-2.5 text-[12.5px] font-medium capitalize",
              st === "done" && "border-ok/30 bg-ok-soft text-ok",
              st === "fail" && "border-bad/30 bg-bad-soft text-bad",
              st === "start" && "border-info/30 bg-info-soft text-info",
              st === "wait" && "border-warn/40 bg-warn-soft text-warn",
              (st === "" || st === "skip") && "border-line text-muted",
            )}
          >
            <span aria-hidden>{{ done: "✓", fail: "✕", skip: "–", start: "●", wait: "?" }[st] || "○"}</span>
            {s}
          </li>
        );
      })}
    </ol>
  );
}

function Meta({ job }: { job: Job }) {
  const live = ACTIVE.has(job.status);
  useTick(1000, live);
  const end = live ? Date.now() / 1000 : job.updated_at;
  const item = (k: string, v: React.ReactNode) => (
    <span className="whitespace-nowrap">
      <span className="text-muted">{k}</span> <b className="font-medium">{v}</b>
    </span>
  );
  return (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1.5 text-[13px]">
      <CompanyBadge id={job.workspace} />
      {item("job", <span className="font-mono">{job.id}</span>)}
      {job.repo && item("repo", job.repo)}
      {job.branch && (
        <span className="min-w-0 truncate font-mono text-xs text-muted" title={`${job.branch} ← ${job.base_branch}`}>
          {job.branch} ← {job.base_branch}
        </span>
      )}
      {item("time", duration(end - job.created_at))}
      {item("turns", job.turns || 0)}
      {item("cost", money(job.cost_usd))}
      {job.checks && item("tests", <span className={job.checks.passed ? "text-ok" : "text-bad"}>{job.checks.passed ? "passing" : "failing"}</span>)}
    </div>
  );
}

export function JobDetail({ id, onBack, className }: { id: string; onBack?: () => void; className?: string }) {
  const { data: jobs } = useJobs();
  const upsert = useUpsertJob();
  const toast = useToast();
  const listed = jobs?.find((j) => j.id === id);
  // a job that isn't in your list (an admin opening someone else's, or an old one): the server answers {job, events}
  const fetched = useQuery({
    queryKey: ["job", id],
    queryFn: async () => (await api.get<{ job: Job }>(`/jobs/${id}?events=false`)).job,
    enabled: Boolean(jobs) && !listed,
    retry: false,
  });
  const job = listed || fetched.data;
  const { data: manualSteps } = useQuery({ queryKey: ["job-steps", id], queryFn: () => api.get<Step[]>(`/jobs/${id}/steps`), staleTime: 60_000 });

  const [events, setEvents] = useState<JobEvent[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [view, setView] = useState<"activity" | "changes">("activity");
  const [busy, setBusy] = useState<string | null>(null);
  const [msg, setMsg] = useState("");
  const scroller = useRef<HTMLDivElement>(null);
  const nearBottom = useRef(true);

  useEffect(() => {
    setEvents([]);
    setLoaded(false);
    setView("activity");
    nearBottom.current = true;
  }, [id]);

  useEventStream(`/api/jobs/${id}/stream`, {
    event: (ev: JobEvent) =>
      setEvents((old) => (old.length && old[old.length - 1].id >= ev.id ? (old.some((e) => e.id === ev.id) ? old : [...old, ev].sort((a, b) => a.id - b.id)) : [...old, ev])),
    job: (j: Job) => {
      upsert(j);
      setLoaded(true); // the server sends the job's events first, then a snapshot of the job
    },
  });

  const showDiff = useCallback(() => setView("changes"), []);
  const { blocks, stages, todos } = useTimeline(events, showDiff);

  // follow the timeline while you're at its end
  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && nearBottom.current && view === "activity") el.scrollTop = el.scrollHeight;
  }, [blocks.length, view]);
  const onScroll = () => {
    const el = scroller.current;
    if (el) nearBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 120;
  };

  if (!job) {
    if (fetched.isError) {
      return (
        <Card className={cn("p-2", className)}>
          <Empty title="This job can't be shown">{(fetched.error as Error).message}</Empty>
        </Card>
      );
    }
    return (
      <Card className={className}>
        <Loading label="Loading the job" rows={5} />
      </Card>
    );
  }

  const act = async (label: string, path: string) => {
    setBusy(label);
    try {
      upsert(await api.post<Job>(`/jobs/${job.id}/${path}`));
    } catch (e) {
      toast((e as Error).message, "bad");
    } finally {
      setBusy(null);
    }
  };

  const idle = IDLE.has(job.status) && Boolean(job.worktree);
  const noCheckout = IDLE.has(job.status) && !job.worktree;
  const sendMessage = async (e?: FormEvent) => {
    e?.preventDefault();
    const text = msg.trim();
    if (!text) return;
    setBusy("message");
    try {
      upsert(await api.post<Job>(`/jobs/${job.id}/message`, { text }));
      setMsg("");
      nearBottom.current = true;
    } catch (err) {
      toast((err as Error).message, "bad");
    } finally {
      setBusy(null);
    }
  };
  const onMsgKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void sendMessage();
    }
  };
  const stepIcon = { done: "✓", warn: "⚠", fail: "✕", skip: "–" } as Record<string, string>;

  return (
    <Card className={cn("flex min-h-0 flex-col", className)} aria-labelledby="job-title">
      {/* head */}
      <div className="space-y-3 border-b border-line px-4 py-4 sm:px-5">
        {onBack && (
          <button type="button" onClick={onBack} className="-ml-1 inline-flex items-center gap-1 rounded-md px-1 text-[13px] font-medium text-muted hover:text-fg">
            <ArrowLeft className="size-4" /> Back
          </button>
        )}
        <div className="flex flex-wrap items-start gap-x-3 gap-y-2">
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              <StatusPill status={job.status} />
              {safeUrl(job.url) ? (
                <a href={safeUrl(job.url)} target="_blank" rel="noopener noreferrer" className="font-mono text-[13px] font-medium text-accent hover:underline">
                  {job.ref || `task ${job.id}`}
                </a>
              ) : (
                <span className="font-mono text-[13px] font-medium">{job.ref || `task ${job.id}`}</span>
              )}
            </div>
            <h2 id="job-title" className="mt-1.5 text-lg leading-snug font-semibold tracking-tight break-words">{job.title}</h2>
          </div>
          {safeUrl(job.pr_url) && (
            <a href={safeUrl(job.pr_url!)} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1.5 rounded-lg border border-line px-2.5 py-1.5 text-[13px] font-medium hover:bg-surface-2">
              Pull request <ExternalLink className="size-3.5" />
            </a>
          )}
        </div>
        <Meta job={job} />
        <Stepper job={job} stages={stages} />
        {job.steps && Object.keys(job.steps).length > 0 && (
          <div className="flex flex-wrap gap-1.5">
            {Object.entries(job.steps).map(([name, st]) => (
              <Badge key={name} tone={st.status === "done" ? "ok" : st.status === "fail" ? "bad" : st.status === "warn" ? "warn" : "neutral"} title={`${st.kind} step · ${st.hook}${st.exit_code != null ? ` · exit ${st.exit_code}` : ""}`}>
                {stepIcon[st.status] || "…"} {name}
              </Badge>
            ))}
          </div>
        )}
        <div className="flex flex-wrap items-center gap-2">
          {job.status === "awaiting_approval" && (
            <Button variant="primary" busy={busy === "approve"} onClick={() => act("approve", "approve")}>
              <Check /> {job.pr_url ? "Approve & update the PR" : "Approve & open a PR"}
            </Button>
          )}
          {ACTIVE.has(job.status) && (
            <Button variant="danger-ghost" busy={busy === "cancel"} onClick={() => act("cancel", "cancel")}>
              <Square /> Stop
            </Button>
          )}
          {job.status === "awaiting_approval" && (
            <Button variant="danger-ghost" busy={busy === "discard"} onClick={() => confirm("Discard this job's changes? Nothing will be pushed.") && act("discard", "cancel")}>
              <Ban /> Discard
            </Button>
          )}
          {(job.status === "failed" || job.status === "cancelled") && (
            <Button busy={busy === "retry"} onClick={() => act("retry", "retry")}>
              <RotateCcw /> {job.session_id ? "Retry (resume)" : "Retry"}
            </Button>
          )}
          {idle &&
            (manualSteps || []).map((st) => (
              <Button key={st.name} size="sm" variant="ghost" busy={busy === `step:${st.name}`} title={st.description || st.cmd} onClick={() => act(`step:${st.name}`, `steps/${encodeURIComponent(st.name)}`)}>
                <Play /> {st.name}
              </Button>
            ))}
        </div>
        {job.error && (
          <p role="alert" className="rounded-lg border border-bad/30 bg-bad-soft px-3 py-2 text-[13px] break-words text-bad">
            {job.error.split("\n")[0]}
          </p>
        )}
      </div>

      {/* body */}
      <div className="flex items-center justify-between gap-2 border-b border-line px-4 py-2 sm:px-5">
        <Segmented
          size="sm"
          label="Show"
          value={view}
          onChange={setView}
          items={[
            { value: "activity", label: "Activity" },
            { value: "changes", label: <span className="inline-flex items-center gap-1.5"><FileDiff className="size-3.5" /> Changes</span>, disabled: !job.worktree },
          ]}
        />
      </div>
      <div ref={scroller} onScroll={onScroll} className="min-h-0 flex-1 space-y-3 overflow-y-auto px-4 py-4 scroll-thin sm:px-5">
        {view === "activity" ? (
          <>
            <Plan todos={todos} />
            <Timeline blocks={blocks} loaded={loaded} />
          </>
        ) : (
          <DiffView jobId={job.id} />
        )}
      </div>

      {/* follow-up */}
      <div className="border-t border-line px-4 py-3 sm:px-5">
        {noCheckout ? (
          <p className="text-[13px] text-muted">
            {job.status === "done" ? "This job is finished. To change more, start a new job from the ticket." : "This job has no checkout to continue from. Start a new job from the ticket instead."}
          </p>
        ) : (
          <form onSubmit={sendMessage} className="flex items-end gap-2">
            <Textarea
              aria-label="Follow-up for the agent"
              rows={2}
              value={msg}
              onChange={(e) => setMsg(e.target.value)}
              onKeyDown={onMsgKey}
              disabled={!idle}
              placeholder={idle ? "Tell the agent what to change next… (Enter to send, Shift+Enter for a new line)" : "You can send follow-ups once the agent stops."}
              className="min-h-11 resize-none"
            />
            <Button type="submit" variant="primary" disabled={!idle || !msg.trim()} busy={busy === "message"} aria-label="Send">
              <Send />
            </Button>
          </form>
        )}
      </div>
    </Card>
  );
}
