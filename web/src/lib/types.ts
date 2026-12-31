// What the alchemica API returns. Text in these objects comes from tickets, people and repos:
// React renders it as text, never as HTML.

export type Mode = "group" | "personal";

export interface Workspace {
  id: string;
  name: string;
  color: string;
  org: string;
  jira: { enabled: boolean; base_url: string; projects: string[] };
  github: { enabled: boolean; web_url: string };
  default_repo: string | null;
  notify: { slack: boolean; teams: boolean; events: string[] };
  auto: { on: string; label: string; statuses: string[] };
}

export interface Step {
  name: string;
  kind: string;
  hook: string;
  needs: string[];
  on_fail: string;
  description: string;
  cmd?: string;
}

export interface Config {
  title: string;
  mode: Mode;
  version: string;
  workspaces: Workspace[];
  auto_publish: boolean;
  draft_pr: boolean;
  agent: { backend: string; model: string; effort: string; max_budget_usd: number } | null;
  steps: Step[];
  max_concurrent_jobs: number;
  session_days?: number;
}

export type BudgetState = "ok" | "warn" | "over" | "none";

export interface Budget {
  scope: string;
  label: string;
  limit_usd: number;
  spent_usd: number;
  remaining_usd: number | null;
  state: BudgetState;
  source: "admin" | "config" | "default";
}

export interface Me {
  title: string;
  mode: Mode;
  user: { id: string; email: string; name: string; is_group_admin: boolean; memberships: Record<string, "member" | "admin"> };
  workspaces: Record<string, { jira: Record<string, string> | null; github: { login: string; name: string | null } | null; errors: Record<string, string> }>;
  is_admin: boolean;
  sign_in_with?: string;
  budgets: Budget[];
}

export interface Account {
  label: string;
  connected: boolean;
  status: string;
  login?: string;
  name?: string;
  connect_url: string;
  install_url?: string;
  sites?: { id?: string; url: string; name?: string; workspace?: string | null }[];
}

export interface Accounts {
  mode: Mode;
  providers: Record<string, Account>;
}

export type JobStatus = "queued" | "running" | "publishing" | "awaiting_approval" | "done" | "failed" | "cancelled";

export interface StepResult {
  status: string;
  kind: string;
  hook: string;
  exit_code?: number | null;
}

export interface Job {
  id: string;
  created_at: number;
  updated_at: number;
  source: "jira" | "github" | "adhoc";
  workspace: string;
  owner_id: string;
  ref: string;
  title: string;
  url: string;
  repo: string | null;
  base_branch: string | null;
  branch: string | null;
  worktree: string | null;
  status: JobStatus;
  stage: string | null;
  session_id: string | null;
  cost_usd: number;
  turns: number;
  checks: { passed: boolean } | null;
  steps: Record<string, StepResult> | null;
  pr_url: string | null;
  summary: string | null;
  error: string | null;
}

export interface WorkItem {
  source: "jira" | "github";
  key: string;
  title: string;
  url: string;
  status: string;
  priority: string;
  workspace: string;
  repo: string | null;
  job: { id: string; status: JobStatus; pr_url: string | null } | null;
}

export interface Checks {
  state: "success" | "failure" | "pending" | "none";
  total: number;
  failed: string[];
  pending: number;
}

export interface PullRequest {
  repo: string;
  number: number;
  title: string;
  url: string;
  draft: boolean;
  author: string;
  updated: string;
  workspace: string;
  checks?: Checks;
}

export interface WorkList<T> {
  enabled: boolean;
  workspaces: string[];
  items: T[];
  errors: Record<string, string>;
}

export interface JobEvent {
  id: number;
  ts: number;
  type: string;
  data: Record<string, any>;
}

export interface Usage {
  month: string;
  spent_usd: number;
  calls: number;
  by_company: { id: string; name: string; spent_usd: number }[];
  jobs: number;
}

export interface Preferences {
  preferences: { notify: Record<string, boolean>; auto_start: boolean };
  events: Record<string, string>;
  slack_dm: boolean;
  auto_rules: { id: string; name: string; rule: string }[];
  auto_available: boolean;
}

// ---- admin -----------------------------------------------------------------------------------

export interface AdminSummary {
  month: string;
  is_group_admin: boolean;
  can_edit_budgets: boolean;
  companies_in_view: string[];
  total_usd: number;
  calls: number;
  group: Budget | null;
  companies: { id: string; name: string; color: string; spent_usd: number; calls: number; budget: Budget; jobs: Record<string, number> }[];
  people: { id: string; name: string; email: string; spent_usd: number; calls: number; budget: Budget | null }[];
  models: { model: string; spent_usd: number; calls: number; input_tokens: number; output_tokens: number }[];
  daily: { date: string; spent_usd: number }[];
}

export interface Person {
  id: string;
  name: string;
  email: string;
  is_group_admin: boolean;
  roles: Record<string, "member" | "admin">;
  last_login_at: number | null;
  created_at: number;
  accounts: { provider: string; login: string; status: string }[];
  spent_usd: number;
  budget: Budget | null;
}

export interface AdminJob {
  id: string;
  created_at: number;
  updated_at: number;
  status: JobStatus;
  stage: string | null;
  workspace: string;
  source: string;
  ref: string;
  title: string;
  repo: string | null;
  branch: string | null;
  pr_url: string | null;
  cost_usd: number;
  error: string | null;
  owner: { id: string; name: string; email: string };
}

export interface AuditEntry {
  id: number;
  at: number;
  actor_id: string | null;
  action: string;
  workspace: string;
  target: string;
  detail: Record<string, any>;
  ip: string;
  actor: { id: string | null; name: string; email: string };
}

export interface Integrations {
  group_mode: boolean;
  github_webhook: { url: string; secret_set: boolean } | null;
  slack_dm: boolean;
  can_test: boolean;
  rejected_since_start: number | null;
  foreign_since_start: number | null;
  companies: {
    id: string;
    name: string;
    color: string;
    slack: boolean;
    teams: boolean;
    slack_dm: boolean;
    own_slack_bot: boolean;
    events: string[];
    auto: { on: string; rule: string };
    jira_webhook: { url: string; secret_set: boolean; site: string };
  }[];
  deliveries: {
    id: number;
    source: "jira" | "github";
    received_at: number;
    event: string;
    workspace: string;
    ref: string;
    outcome: "received" | "started" | "skipped" | "ignored" | "rejected";
    owner_id: string;
    job_id: string;
    reason: string;
    actor: string;
  }[];
  notifications: {
    id: number;
    created_at: number;
    event: string;
    channel: "slack" | "teams" | "slack_dm";
    target: string;
    workspace: string;
    job_id: string;
    status: "pending" | "sending" | "sent" | "failed";
    attempts: number;
    sent_at: number | null;
    last_error: string | null;
    headline: string;
    ref: string;
  }[];
}
