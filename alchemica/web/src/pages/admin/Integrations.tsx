// Webhooks in, notifications out: what's set up, test messages, and every decision with its reason.
import { useQuery } from "@tanstack/react-query";
import { Copy, RefreshCw, Send } from "lucide-react";
import { useState } from "react";
import { CompanyBadge } from "@/components/bits";
import { Badge, Button, Card, CardHeader, Loading, type Tone } from "@/components/ui";
import { useToast } from "@/components/toast";
import { api } from "@/lib/api";
import { ago, fullTime } from "@/lib/format";
import { Link } from "@/lib/router";
import type { Integrations as Data } from "@/lib/types";
import { DataTable } from "./common";

const OUTCOME: Record<string, Tone> = { started: "ok", skipped: "warn", ignored: "neutral", rejected: "bad", received: "info" };
const NOTE: Record<string, Tone> = { sent: "ok", pending: "neutral", sending: "info", failed: "bad" };
const CHANNEL: Record<string, string> = { slack: "Slack channel", teams: "Teams channel", slack_dm: "Slack DM" };

function Setting({ on, label, onLabel }: { on: boolean; label: string; onLabel?: string }) {
  return <Badge tone={on ? "ok" : "neutral"}>{on ? onLabel || label : `${label}: not set`}</Badge>;
}

function CopyField({ value, label }: { value: string; label: string }) {
  const toast = useToast();
  return (
    <div className="flex min-w-0 items-center gap-1.5">
      <input readOnly value={value} aria-label={label} onFocus={(e) => e.target.select()} className="h-8 min-w-0 flex-1 rounded-md border border-line bg-surface-2 px-2 font-mono text-xs text-fg" />
      <Button
        size="sm"
        variant="ghost"
        aria-label={`Copy ${label}`}
        onClick={async () => {
          try {
            await navigator.clipboard.writeText(value);
            toast("Copied.", "ok");
          } catch {
            toast("Select it and press Ctrl/⌘+C to copy.");
          }
        }}
      >
        <Copy />
      </Button>
    </div>
  );
}

export function Integrations() {
  const toast = useToast();
  const { data: d, isPending, refetch, isFetching } = useQuery({ queryKey: ["admin", "integrations"], queryFn: () => api.get<Data>("/admin/integrations") });
  const [sending, setSending] = useState<string | null>(null);
  if (isPending || !d) return <Card><Loading rows={5} /></Card>;

  const test = async (workspace: string, channel: string) => {
    setSending(`${workspace}:${channel}`);
    try {
      await api.post("/admin/integrations/test", { workspace, channel });
      toast("Test message queued. It goes out within a few seconds.", "ok");
      window.setTimeout(() => void refetch(), 6000);
    } catch (e) {
      toast((e as Error).message, "bad");
    } finally {
      setSending(null);
    }
  };
  const counters = [
    d.rejected_since_start ? `${d.rejected_since_start} refused (bad signature) since the server started` : "",
    d.foreign_since_start ? `${d.foreign_since_start} about repositories outside the group (not kept)` : "",
  ].filter(Boolean);

  return (
    <div className="space-y-5">
      {!d.group_mode ? (
        <Card>
          <CardHeader title="Integrations" description="Webhooks and personal Slack messages are for group mode. In personal mode, company channels can still be set in .env (SLACK_WEBHOOK_URL_<ID>, TEAMS_WEBHOOK_URL_<ID>)." />
        </Card>
      ) : (
        <Card>
          <CardHeader title="Companies" description="Chat channels that hear about jobs, and the rule that starts jobs by itself. Setup steps: deploy/ROLLOUT.md." />
          <div className="border-t border-line">
            <DataTable
              rows={d.companies}
              rowKey={(c) => c.id}
              empty="No companies are configured."
              columns={[
                { label: "Company", lead: true, render: (c) => <CompanyBadge id={c.id} className="text-sm font-medium text-fg" /> },
                { label: "Starts jobs", className: "sm:max-w-56", render: (c) => (c.auto.on ? <span>{c.auto.rule.replace(" to you", " to someone who opted in")}</span> : <span className="text-muted">Off</span>) },
                {
                  label: "Jira webhook",
                  className: "sm:min-w-64",
                  render: (c) =>
                    c.auto.on || c.jira_webhook.secret_set ? (
                      <div className="grid gap-1.5">
                        {c.jira_webhook.url && <CopyField value={c.jira_webhook.url} label={`${c.name} Jira webhook URL`} />}
                        <span><Setting on={c.jira_webhook.secret_set} label="Secret" onLabel="Secret set" /></span>
                      </div>
                    ) : (
                      <span className="text-muted">Not needed</span>
                    ),
                },
                {
                  label: "Channels",
                  render: (c) => (
                    <div className="grid gap-1.5">
                      <div className="flex flex-wrap gap-1.5">
                        <Setting on={c.slack} label="Slack" />
                        <Setting on={c.teams} label="Teams" />
                        <Setting on={c.slack_dm} label="Slack DMs" onLabel={c.own_slack_bot ? "Slack DMs (own bot)" : "Slack DMs"} />
                      </div>
                      <span className="text-xs text-muted">{c.events.length ? `Posts: ${c.events.map((e) => e.replace("_", " ")).join(", ")}` : "Posts nothing"}</span>
                    </div>
                  ),
                },
                {
                  label: "Test",
                  render: (c) => (
                    <div className="flex flex-wrap gap-1.5">
                      {c.slack && <Button size="sm" busy={sending === `${c.id}:slack`} onClick={() => test(c.id, "slack")}><Send /> Slack</Button>}
                      {c.teams && <Button size="sm" busy={sending === `${c.id}:teams`} onClick={() => test(c.id, "teams")}><Send /> Teams</Button>}
                      {!c.slack && !c.teams && <span className="text-muted">–</span>}
                    </div>
                  ),
                },
              ]}
            />
          </div>
        </Card>
      )}

      {d.group_mode && d.github_webhook && (
        <Card>
          <CardHeader title="GitHub App webhook" description="One for every company's GitHub org. In the GitHub App's settings: set this URL and the secret from ALCHEMICA_GITHUB_WEBHOOK_SECRET, and subscribe to Issues events." />
          <div className="grid gap-3 px-5 pb-5">
            {d.github_webhook.url ? <CopyField value={d.github_webhook.url} label="GitHub webhook URL" /> : <p className="text-sm text-muted">Set [group] public_url first.</p>}
            <div className="flex flex-wrap items-center gap-3 text-[13px] text-muted">
              <Setting on={d.github_webhook.secret_set} label="Secret" onLabel="Secret set" />
              <span>Slack direct messages: {d.slack_dm ? "on (SLACK_BOT_TOKEN is set)" : "the group token isn't set (companies may have their own)"}</span>
            </div>
          </div>
        </Card>
      )}

      <Card>
        <CardHeader
          title="Recent webhook deliveries"
          description={counters.join(" · ") || "Each delivery from Jira or GitHub, and why it did or didn't start a job."}
          actions={
            <Button size="sm" variant="ghost" onClick={() => refetch()} busy={isFetching}>
              <RefreshCw /> Refresh
            </Button>
          }
        />
        <div className="border-t border-line">
          <DataTable
            rows={d.deliveries}
            rowKey={(x) => x.id}
            empty="No webhook deliveries yet."
            columns={[
              {
                label: "Ticket",
                lead: true,
                render: (x) => (
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    {x.ref ? <code className="font-mono text-[12.5px] font-medium">{x.ref}</code> : <span className="text-muted">–</span>}
                    <CompanyBadge id={x.workspace} />
                  </div>
                ),
              },
              { label: "Event", render: (x) => <span className="text-[13px]">{x.source === "jira" ? "Jira" : "GitHub"} · {x.event}{x.actor && <span className="text-muted"> · by {x.actor}</span>}</span> },
              { label: "Outcome", render: (x) => <Badge tone={OUTCOME[x.outcome] || "neutral"}>{x.outcome}</Badge> },
              { label: "Why", className: "sm:max-w-sm", render: (x) => <span className="text-[13px] break-words text-muted">{x.reason}</span> },
              {
                label: "When",
                render: (x) => (
                  <span className="flex flex-wrap gap-3 text-[13px] whitespace-nowrap">
                    <span className="text-muted" title={fullTime(x.received_at)}>{ago(x.received_at)}</span>
                    {x.job_id && <Link to={`/jobs/${x.job_id}`} className="font-medium text-accent hover:underline">Open job</Link>}
                  </span>
                ),
              },
            ]}
          />
        </div>
      </Card>

      <Card>
        <CardHeader title="Recent notifications" description="Messages to company channels and people, with retries." />
        <div className="border-t border-line">
          <DataTable
            rows={d.notifications}
            rowKey={(n) => n.id}
            empty="Nothing sent yet."
            columns={[
              { label: "Message", lead: true, render: (n) => <span className="flex flex-wrap items-baseline gap-2"><span className="font-medium">{n.headline || n.event}</span>{n.ref && <code className="font-mono text-[12.5px] text-muted">{n.ref}</code>}</span> },
              { label: "Where", render: (n) => <span className="text-[13px]">{CHANNEL[n.channel] || n.channel}{n.channel !== "slack_dm" && <span className="text-muted"> · {n.target}</span>}</span> },
              {
                label: "Status",
                className: "sm:max-w-sm",
                render: (n) => (
                  <div className="grid gap-1">
                    <span><Badge tone={NOTE[n.status] || "neutral"}>{n.status === "failed" ? "gave up" : n.status}</Badge></span>
                    {n.last_error && <span className="text-xs break-words text-bad">{n.attempts} attempt{n.attempts === 1 ? "" : "s"}: {n.last_error}</span>}
                  </div>
                ),
              },
              { label: "When", render: (n) => <span className="text-[13px] text-muted" title={fullTime(n.created_at)}>{ago(n.sent_at || n.created_at)}</span> },
            ]}
          />
        </div>
      </Card>
    </div>
  );
}
