"""Configuration: `alchemica.toml` for structure, environment / `.env` for secrets.

One alchemica can serve several companies. Each company is a *workspace*: its own Jira site
and credentials, its own GitHub org (and token, if needed), and its own repo mapping. Top-level
`[jira]` / `[github]` tables hold defaults every workspace inherits.

Lookup order for the TOML file: $ALCHEMICA_CONFIG, ./alchemica.toml, ~/.alchemica/config.toml.
"""

from __future__ import annotations

import os
import re
import tomllib
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from .models import WorkItem
from .tasks import TaskRegistry, load_tasks

DEFAULT_JQL = "assignee = currentUser() AND statusCategory != Done ORDER BY priority DESC, updated DESC"
PALETTE = ["#6d4aff", "#0f9d8a", "#e0702e", "#2f7de1", "#c2417a", "#7a8b1f", "#8a5a2b", "#d14b4b"]

DEFAULT_BLOCKED_COMMANDS = [
    r"\bgit\s+push\b",  # alchemica pushes after you approve; the agent never does
    r"\bgh\s+(pr|release|repo|api)\b",
    r"\bsudo\b",
    r"\brm\s+-[a-zA-Z]*r[a-zA-Z]*f?\s+(/|~|\$HOME)(\s|$)",
    r"\bcurl\b[^|]*\|\s*(ba|z)?sh\b",
    r"\bwget\b[^|]*\|\s*(ba|z)?sh\b",
    r"\bgit\s+(remote\s+(add|set-url)|config\s+--global)\b",
    r"\b(npm|pnpm|yarn)\s+publish\b",
    r"\b(twine|poetry)\s+publish\b",
    r"\bdocker\s+push\b",
    r"\bkubectl\b",
    r"\bterraform\s+(apply|destroy)\b",
]


@dataclass
class RepoRule:
    """Maps work items to a GitHub repo. A rule matches if ANY listed selector matches."""

    repo: str
    projects: list[str] = field(default_factory=list)
    components: list[str] = field(default_factory=list)
    labels: list[str] = field(default_factory=list)
    base_branch: str | None = None
    setup_command: str | None = None
    test_command: str | None = None

    def matches(self, item: WorkItem) -> bool:
        if item.project and item.project in self.projects:
            return True
        if set(item.components) & set(self.components):
            return True
        if set(item.labels) & set(self.labels):
            return True
        return False


@dataclass
class Workspace:
    """One company: a Jira site + a GitHub org + how tickets map to repos."""

    id: str
    name: str = ""
    org: str = ""  # GitHub organization
    color: str = ""

    # Jira
    jira_base_url: str = ""  # https://acme.atlassian.net (used for links, and for API calls unless cloud_id is set)
    jira_cloud_id: str = ""  # set for scoped API tokens / OAuth: calls go through api.atlassian.com
    jira_email: str = ""
    jira_token: str = ""
    jira_api_version: int = 3  # 3 = Jira Cloud, 2 = Jira Server / Data Center
    jira_jql: str = DEFAULT_JQL
    jira_projects: list[str] = field(default_factory=list)  # project keys owned here (resolves "build WEB-1")
    jira_transition_on_start: str | None = None
    jira_transition_on_pr: str | None = None
    jira_comment_on_pr: bool = True

    # GitHub
    github_token: str = ""
    github_api_url: str = "https://api.github.com"
    github_web_url: str = "https://github.com"
    git_protocol: str = "https"
    git_base_url: str | None = None  # override clone URL base (a local mirror; used by tests)

    # Repo mapping
    repos: list[RepoRule] = field(default_factory=list)
    default_repo: str | None = None
    default_base_branch: str = "main"

    # Who belongs (group mode): anyone with an email at these domains is a member;
    # `admins` / `members` list individual emails.
    email_domains: list[str] = field(default_factory=list)
    admins: list[str] = field(default_factory=list)
    members: list[str] = field(default_factory=list)

    # Notifications to the company's channels. The webhook URLs are secrets: SLACK_WEBHOOK_URL_<ID>,
    # TEAMS_WEBHOOK_URL_<ID> in .env.
    slack_webhook_url: str = ""
    teams_webhook_url: str = ""
    # A bot token is tied to one Slack workspace. Companies with their own Slack set
    # SLACK_BOT_TOKEN_<ID>; the others use the group's SLACK_BOT_TOKEN.
    slack_bot_token: str = ""
    notify_events: list[str] = field(default_factory=lambda: ["awaiting_approval", "done", "failed"])

    # Jobs that start by themselves, from Jira / GitHub webhooks (group mode). Off unless set; each
    # person must also opt in on their Settings page.
    auto_on: str = ""  # "" (off) | "label" | "assigned" | "status"
    auto_label: str = "alchemica"  # auto_on = "label": adding this label to a ticket starts its job
    auto_statuses: list[str] = field(default_factory=list)  # auto_on = "status": moving a ticket here starts it
    jira_webhook_secret: str = ""  # JIRA_WEBHOOK_SECRET_<ID>: signs this company's Jira webhook deliveries

    def __post_init__(self) -> None:
        self.name = self.name or self.id
        self.email_domains = [d.lower().lstrip("@") for d in self.email_domains]
        self.admins = [e.lower() for e in self.admins]
        self.members = [e.lower() for e in self.members]

    def role_for(self, email: str) -> str | None:
        """'admin', 'member' or None for a signed-in person's email."""
        email = email.lower()
        if email in self.admins:
            return "admin"
        if email in self.members or email.rsplit("@", 1)[-1] in self.email_domains:
            return "member"
        return None

    @property
    def jira_enabled(self) -> bool:
        return bool(self.jira_base_url and self.jira_token)

    @property
    def github_enabled(self) -> bool:
        return bool(self.github_token)

    @property
    def jira_api_base(self) -> str:
        if self.jira_cloud_id:
            return f"https://api.atlassian.com/ex/jira/{self.jira_cloud_id}"
        return self.jira_base_url

    def qualify(self, repo: str) -> str:
        repo = repo.strip()
        return repo if "/" in repo or not self.org else f"{self.org}/{repo}"

    def owns_repo(self, repo: str) -> bool:
        return "/" in repo and bool(self.org) and repo.split("/")[0].lower() == self.org.lower()

    def may_use_repo(self, repo: str) -> bool:
        """A repository this company's tickets may be built in: in its GitHub org, mapped by one
        of its rules, or its default. Ticket text (a `repo:` label) can't reach beyond these."""
        return self.owns_repo(repo) or self.rule_for(repo) is not None or (
            bool(self.default_repo) and repo.lower() == (self.default_repo or "").lower())

    def rule_for(self, repo: str) -> RepoRule | None:
        for r in self.repos:
            if r.repo.lower() == repo.lower():
                return r
        return None

    def resolve_repo(self, item: WorkItem) -> str | None:
        """Pick the repo for a work item: explicit hint > `repo:` label > mapping rules > default."""
        if item.repo_hint:
            return self.qualify(item.repo_hint)
        for label in item.labels:  # anyone who can edit the ticket sets labels: stay inside the company
            if label.lower().startswith("repo:"):
                repo = self.qualify(label.split(":", 1)[1])
                if self.may_use_repo(repo):
                    return repo
        for rule in self.repos:
            if rule.matches(item):
                return rule.repo
        return self.default_repo

    def public(self) -> dict[str, Any]:
        """Safe-to-show description (no secrets)."""
        return {
            "id": self.id,
            "name": self.name,
            "color": self.color,
            "org": self.org,
            "jira": {"enabled": self.jira_enabled, "base_url": self.jira_base_url, "projects": self.jira_projects},
            "github": {"enabled": self.github_enabled, "web_url": self.github_web_url},
            "repos": [r.__dict__ for r in self.repos],
            "default_repo": self.default_repo,
            "notify": {"slack": bool(self.slack_webhook_url), "teams": bool(self.teams_webhook_url), "events": list(self.notify_events)},
            "auto": {"on": self.auto_on, "label": self.auto_label, "statuses": list(self.auto_statuses)},
        }

    def auto_rule_text(self) -> str:
        """The company's auto-start rule, in words (Settings and messages)."""
        if self.auto_on == "label":
            return f"when the label \u201c{self.auto_label}\u201d is added to a ticket assigned to you"
        if self.auto_on == "assigned":
            return "when a ticket is assigned to you"
        if self.auto_on == "status" and self.auto_statuses:
            return "when a ticket assigned to you moves to " + " or ".join(f"\u201c{st}\u201d" for st in self.auto_statuses)
        return ""


@dataclass
class OIDCConfig:
    """The group's identity provider: Google Workspace, Microsoft Entra, Okta, … (OpenID Connect)."""

    issuer: str = ""  # https://accounts.google.com  or  https://login.microsoftonline.com/<tenant-id>/v2.0
    client_id: str = ""
    client_secret: str = ""
    scopes: str = "openid email profile"
    label: str = "your company account"  # shown on the sign-in button

    @property
    def configured(self) -> bool:
        return bool(self.issuer and self.client_id and self.client_secret)


@dataclass
class AtlassianAppConfig:
    """An Atlassian OAuth 2.0 (3LO) app, so each person connects their own Atlassian account."""

    client_id: str = ""
    client_secret: str = ""  # ALCHEMICA_ATLASSIAN_CLIENT_SECRET

    @property
    def configured(self) -> bool:
        return bool(self.client_id and self.client_secret)


@dataclass
class GitHubAppConfig:
    """A GitHub App installed on the companies' orgs; people connect with its user tokens."""

    client_id: str = ""
    client_secret: str = ""  # ALCHEMICA_GITHUB_APP_CLIENT_SECRET
    slug: str = ""  # github.com/apps/<slug>: used for the "install on your org" link
    web_url: str = "https://github.com"  # GitHub Enterprise: https://github.example.com
    api_url: str = "https://api.github.com"  # GitHub Enterprise: https://github.example.com/api/v3

    @property
    def configured(self) -> bool:
        return bool(self.client_id and self.client_secret)

    @property
    def host(self) -> str:
        return self.web_url.split("://", 1)[-1].strip("/").lower()


@dataclass
class BudgetConfig:
    """Monthly spending limits (USD, calendar months in UTC) on the group's Claude key. 0 = no limit.

    These are the defaults; group admins can override any of them in the admin page.
    """

    group_monthly_usd: float = 0.0
    company_monthly_usd: float = 0.0  # each company, unless listed in `companies`
    person_monthly_usd: float = 0.0  # each person, unless listed in `people`
    companies: dict[str, float] = field(default_factory=dict)  # workspace id -> USD
    people: dict[str, float] = field(default_factory=dict)  # email -> USD
    warn_at: float = 0.8  # show a warning from this share of a limit

    def default_for(self, scope: str, email: str | None = None) -> float:
        kind, _, key = scope.partition(":")
        if kind == "group":
            return self.group_monthly_usd
        if kind == "company":
            return float(self.companies.get(key, self.company_monthly_usd))
        if kind == "person":
            return float(self.people.get((email or "").lower(), self.person_monthly_usd))
        raise ValueError(f"Unknown budget scope {scope!r}")


DEFAULT_NOTIFY_HOSTS = [
    "hooks.slack.com",  # Slack incoming webhooks
    "*.logic.azure.com",  # Teams Workflows (Power Automate) webhooks
    "*.powerplatform.com",  # ... and their newer environment URLs
]


@dataclass
class NotifyConfig:
    """Slack and Microsoft Teams notifications. Channel webhooks are set per company."""

    slack_bot_token: str = ""  # SLACK_BOT_TOKEN: a Slack app's bot token, to message people directly
    # Web Push (notifications on people's phones and desktops): ALCHEMICA_VAPID_PRIVATE_KEY, from
    # `alchemica keygen`. Unset: no push notifications.
    vapid_private_key: str = ""
    vapid_subject: str = ""  # who the push services may contact: the public URL, or ALCHEMICA_VAPID_SUBJECT
    allowed_hosts: list[str] = field(default_factory=lambda: list(DEFAULT_NOTIFY_HOSTS))
    retry_minutes: list[int] = field(default_factory=lambda: [1, 5, 30, 120, 360])

    @property
    def push_enabled(self) -> bool:
        return bool(self.vapid_private_key)

    def vapid(self) -> Any:
        from .webpush import Vapid

        return Vapid.from_env_value(self.vapid_private_key, self.vapid_subject) if self.vapid_private_key else None

    def host_allowed(self, host: str) -> bool:
        host = (host or "").lower().rstrip(".")
        for pattern in self.allowed_hosts:
            pattern = pattern.lower()
            if pattern.startswith("*.") and (host.endswith(pattern[1:]) and host != pattern[2:]):
                return True
            if host == pattern:
                return True
        return False


@dataclass
class GroupConfig:
    """Shared, multi-person mode: sign in with SSO; everyone sees only their companies and jobs."""

    enabled: bool = False
    public_url: str = ""  # https://alchemica.your-group.com (the OIDC redirect URI is <public_url>/auth/callback)
    admins: list[str] = field(default_factory=list)  # emails of group admins
    allowed_domains: list[str] = field(default_factory=list)  # empty = any account the IdP signs in
    session_days: int = 7
    secret_key: str = ""  # signs the short-lived login cookie (ALCHEMICA_SECRET_KEY)
    oidc: OIDCConfig = field(default_factory=OIDCConfig)
    atlassian: AtlassianAppConfig = field(default_factory=AtlassianAppConfig)
    github: GitHubAppConfig = field(default_factory=GitHubAppConfig)
    encryption_keys: list[str] = field(default_factory=list)  # ALCHEMICA_ENCRYPTION_KEY (comma-separated to rotate)
    github_webhook_secret: str = ""  # ALCHEMICA_GITHUB_WEBHOOK_SECRET: the GitHub App's webhook secret
    auto_start_per_hour: int = 5  # most jobs one person's tickets can start automatically in an hour

    def __post_init__(self) -> None:
        self.admins = [e.lower() for e in self.admins]
        self.allowed_domains = [d.lower().lstrip("@") for d in self.allowed_domains]

    @property
    def redirect_uri(self) -> str:
        return self.public_url.rstrip("/") + "/auth/callback"

    @property
    def secure_cookies(self) -> bool:
        return self.public_url.startswith("https://")

    def allows(self, email: str) -> bool:
        return not self.allowed_domains or email.lower().rsplit("@", 1)[-1] in self.allowed_domains

    def problems(self, role: str = "all") -> list[str]:
        """What's missing before group mode can start. role "worker": a job worker, which never
        serves sign-ins, so it needs neither the identity provider's secret nor the cookie key."""
        out = []
        signs_in = role != "worker"
        if not self.public_url:
            out.append("[group] public_url (or ALCHEMICA_PUBLIC_URL), e.g. https://alchemica.your-group.com")
        if signs_in and not self.oidc.issuer:
            out.append("[group.oidc] issuer, e.g. https://accounts.google.com")
        if signs_in and not self.oidc.client_id:
            out.append("[group.oidc] client_id or ALCHEMICA_OIDC_CLIENT_ID (from your IdP app registration)")
        if signs_in and not self.oidc.client_secret:
            out.append("ALCHEMICA_OIDC_CLIENT_SECRET")
        if signs_in and len(self.secret_key) < 32:
            out.append("ALCHEMICA_SECRET_KEY (32+ random characters, e.g. `python -c 'import secrets; print(secrets.token_urlsafe(48))'`)")
        if not self.admins:
            out.append("[group] admins (at least one email)")
        if not (self.atlassian.client_id or self.github.client_id):
            out.append("[group.atlassian] client_id and/or [group.github] client_id, so people can connect their accounts")
        if self.atlassian.client_id and not self.atlassian.client_secret:
            out.append("ALCHEMICA_ATLASSIAN_CLIENT_SECRET")
        if self.github.client_id and not self.github.client_secret:
            out.append("ALCHEMICA_GITHUB_APP_CLIENT_SECRET")
        if not self.encryption_keys:
            out.append("ALCHEMICA_ENCRYPTION_KEY (encrypts people's tokens; generate one with `alchemica keygen`)")
        return out


DEFAULT_EGRESS_ALLOW = [
    # package registries the agent may need for installs, builds and tests
    "registry.npmjs.org", "registry.yarnpkg.com", "pypi.org", "files.pythonhosted.org",
    "proxy.golang.org", "sum.golang.org", "repo.maven.apache.org", "repo1.maven.org",
    "crates.io", "static.crates.io", "index.crates.io", "rubygems.org", "packagist.org",
    # reading public code and docs (git push/pull happen outside the sandbox)
    "github.com", "codeload.github.com", "objects.githubusercontent.com", "raw.githubusercontent.com",
]


@dataclass
class SandboxConfig:
    """Where agent runs, tests and steps execute.

    "local": directly on this machine (personal mode).
    "paddock": the same, but each job in its own paddock workspace: watch and answer it there.
    "docker": one locked-down container per job, with no secrets inside. Required in group mode.
    """

    mode: str = "local"
    image: str = "alchemica-runner:latest"
    docker: str = "docker"  # the docker CLI
    agent_ctl: str = "agent-ctl"  # paddock's CLI, for mode = "paddock"
    # "per-job": each job gets its own `--internal` network that only the two proxies join, so jobs
    # can't reach each other. A network name instead: one shared internal network (jobs CAN reach
    # each other; only for a single person's own machine).
    network: str = "per-job"
    llm_proxy_container: str = "alchemica-llm-proxy"  # attached to each job's network as llm_proxy_url's host
    egress_proxy_container: str = "alchemica-egress-proxy"  # ... and as egress_proxy_url's host
    runtime: str = ""  # "runsc" for gVisor, if installed
    cpus: float = 2.0
    memory: str = "4g"
    pids: int = 512
    timeout_minutes: int = 120
    llm_proxy_url: str = "http://llm-proxy:8787"  # as seen from inside the job network
    egress_proxy_url: str = "http://egress-proxy:3128"
    egress_allow: list[str] = field(default_factory=lambda: list(DEFAULT_EGRESS_ALLOW))
    host_home: str = ""  # if the worker itself runs in a container: the host path of ALCHEMICA_HOME
    user: str = ""  # uid:gid for job containers; default: the worker's own uid:gid


@dataclass
class AgentConfig:
    backend: str = "claude"  # "claude" or "dry-run" (no LLM; for demos and tests)
    model: str = "claude-opus-5-5"
    effort: str = "high"
    max_turns: int = 200
    max_budget_usd: float = 20.0
    fix_attempts: int = 1  # how many times to hand failing tests back to the agent
    allow_web: bool = True
    os_sandbox: bool = False  # run the agent's shell commands in Claude Code's OS sandbox (macOS/Linux)
    extra_instructions: str = ""
    blocked_commands: list[str] = field(default_factory=lambda: list(DEFAULT_BLOCKED_COMMANDS))


@dataclass
class Settings:
    workspaces: list[Workspace] = field(default_factory=list)
    title: str = "alchemica"  # dashboard title, e.g. your group's name
    home: Path = field(default_factory=lambda: Path.home() / ".alchemica")
    database_url: str = ""  # e.g. postgresql+psycopg://alchemica@db/alchemica; blank = SQLite in `home`
    branch_prefix: str = "alchemica/"
    git_author_name: str | None = None
    git_author_email: str | None = None

    # Pipeline
    auto_publish: bool = False  # False = wait for your approval before push + PR
    draft_pr: bool = True
    max_concurrent_jobs: int = 2

    # Server
    server_host: str = "127.0.0.1"
    server_port: int = 21312
    server_token: str = ""

    agent: AgentConfig = field(default_factory=AgentConfig)
    group: GroupConfig = field(default_factory=GroupConfig)
    sandbox: SandboxConfig = field(default_factory=SandboxConfig)
    budgets: BudgetConfig = field(default_factory=BudgetConfig)
    notifications: NotifyConfig = field(default_factory=NotifyConfig)
    audit_retention_days: int = 365
    tasks: TaskRegistry = field(default_factory=TaskRegistry)  # zrb-style custom steps
    config_path: Path | None = None

    def __post_init__(self) -> None:
        for i, ws in enumerate(self.workspaces):
            ws.color = ws.color or PALETTE[i % len(PALETTE)]

    # ---- derived -------------------------------------------------------------------------
    @property
    def db_path(self) -> Path:
        return self.home / "alchemica.db"

    @property
    def db_url(self) -> str | Path:
        """What to hand to Store(): the configured database URL, or the SQLite file in `home`."""
        return self.database_url or self.db_path

    @property
    def repos_dir(self) -> Path:
        return self.home / "repos"

    @property
    def worktrees_dir(self) -> Path:
        return self.home / "worktrees"

    @property
    def default(self) -> Workspace:
        if not self.workspaces:
            self.workspaces.append(Workspace(id="default"))
        return self.workspaces[0]

    def slack_bot_token_for(self, wid: str | None) -> str:
        """The bot token for direct messages about a company's work: its own Slack, or the group's."""
        ws = self.find_workspace(wid)
        return (ws.slack_bot_token if ws else "") or self.notifications.slack_bot_token

    def find_workspace(self, wid: str | None) -> Workspace | None:
        if not wid:
            return None
        for ws in self.workspaces:
            if ws.id.lower() == wid.lower():
                return ws
        return None

    def workspace(self, wid: str | None) -> Workspace:
        ws = self.find_workspace(wid)
        if not ws:
            known = ", ".join(w.id for w in self.workspaces)
            raise KeyError(f"No workspace {wid!r}. Known: {known}")
        return ws

    def workspaces_for_repo(self, repo: str) -> list[Workspace]:
        return [ws for ws in self.workspaces if ws.owns_repo(repo)]


# ---- loading -------------------------------------------------------------------------------


DOTENV_KEYS: set[str] = set()  # set from .env, so kept out of anything that isn't alchemica itself


def load_dotenv(path: Path) -> None:
    """Minimal .env loader: KEY=VALUE lines; existing environment variables win."""
    if not path.is_file():
        return
    for raw in path.read_text().splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, _, value = line.partition("=")
        key = key.strip().removeprefix("export ").strip()
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "\"'":
            value = value[1:-1]
        if key not in os.environ:
            os.environ[key] = value
            DOTENV_KEYS.add(key)


def _find_config() -> Path | None:
    candidates = [os.environ.get("ALCHEMICA_CONFIG"), "alchemica.toml", str(Path.home() / ".alchemica" / "config.toml")]
    for c in candidates:
        if c and Path(c).expanduser().is_file():
            return Path(c).expanduser().resolve()
    return None


def _env(*names: str | None, default: Any = None) -> Any:
    for name in names:
        if name:
            v = os.environ.get(name)
            if v not in (None, ""):
                return v
    return default


def _bool(v: Any) -> bool:
    return v if isinstance(v, bool) else str(v).strip().lower() in {"1", "true", "yes", "on"}


def env_suffix(wid: str) -> str:
    """Workspace id -> env var suffix: "acme-corp" -> "ACME_CORP"."""
    return re.sub(r"[^A-Za-z0-9]+", "_", wid).strip("_").upper()


def _rules(raw: list[dict[str, Any]], ws: Workspace) -> list[RepoRule]:
    return [
        RepoRule(
            repo=ws.qualify(r["repo"]),
            projects=list(r.get("projects", [])),
            components=list(r.get("components", [])),
            labels=list(r.get("labels", [])),
            base_branch=r.get("base_branch"),
            setup_command=r.get("setup_command"),
            test_command=r.get("test_command"),
        )
        for r in raw
    ]


def _build_workspace(
    wid: str, spec: dict[str, Any], jira_defaults: dict[str, Any], gh_defaults: dict[str, Any], legacy: bool
) -> Workspace:
    """Merge a workspace table over the shared defaults, then pull secrets from the environment.

    Secrets are looked up as: the env var named by `token_env` / `email_env`, then
    `JIRA_API_TOKEN_<ID>` / `JIRA_EMAIL_<ID>` / `GITHUB_TOKEN_<ID>`, then the shared
    `JIRA_API_TOKEN` / `JIRA_EMAIL` / `GITHUB_TOKEN`. One Atlassian API token works on every
    Jira Cloud site your account can open, so the shared variables are often enough.
    """
    jira = {**jira_defaults, **spec.get("jira", {})}
    gh = {**gh_defaults, **spec.get("github", {})}
    sfx = env_suffix(wid)
    ws = Workspace(
        id=wid,
        name=spec.get("name", ""),
        org=_env("ALCHEMICA_ORG" if legacy else None, default=spec.get("github_org") or gh.get("org") or spec.get("org", "")),
        color=spec.get("color", ""),
    )
    ws.jira_base_url = str(_env(f"JIRA_BASE_URL_{sfx}", "JIRA_BASE_URL" if legacy else None, default=jira.get("base_url", ""))).rstrip("/")
    ws.jira_cloud_id = str(_env(f"JIRA_CLOUD_ID_{sfx}", default=jira.get("cloud_id", "")))
    ws.jira_email = _env(jira.get("email_env"), f"JIRA_EMAIL_{sfx}", "JIRA_EMAIL", default=jira.get("email", ""))
    ws.jira_token = _env(jira.get("token_env"), f"JIRA_API_TOKEN_{sfx}", "JIRA_API_TOKEN", default="")
    ws.jira_api_version = int(jira.get("api_version", ws.jira_api_version))
    ws.jira_jql = jira.get("jql", ws.jira_jql)
    ws.jira_projects = [p.upper() for p in jira.get("projects", [])]
    ws.jira_transition_on_start = jira.get("transition_on_start") or None
    ws.jira_transition_on_pr = jira.get("transition_on_pr") or None
    ws.jira_comment_on_pr = _bool(jira.get("comment_on_pr", True))

    ws.github_token = _env(gh.get("token_env"), f"GITHUB_TOKEN_{sfx}", "GITHUB_TOKEN", "GH_TOKEN", default="")
    ws.github_api_url = str(gh.get("api_url", ws.github_api_url)).rstrip("/")
    ws.github_web_url = str(gh.get("web_url", ws.github_web_url)).rstrip("/")
    ws.git_protocol = gh.get("git_protocol", ws.git_protocol)
    ws.git_base_url = _env("ALCHEMICA_GIT_BASE_URL", default=gh.get("git_base_url"))

    ws.default_base_branch = spec.get("default_base_branch", ws.default_base_branch)
    ws.email_domains = [d.lower().lstrip("@") for d in spec.get("email_domains", [])]
    ws.admins = [e.lower() for e in spec.get("admins", [])]
    ws.members = [e.lower() for e in spec.get("members", [])]
    ws.repos = _rules(spec.get("repos", []), ws)
    if spec.get("default_repo"):
        ws.default_repo = ws.qualify(spec["default_repo"])

    notify = spec.get("notify", {})
    ws.slack_webhook_url = str(_env(notify.get("slack_webhook_env"), f"SLACK_WEBHOOK_URL_{sfx}", default=""))
    ws.teams_webhook_url = str(_env(notify.get("teams_webhook_env"), f"TEAMS_WEBHOOK_URL_{sfx}", default=""))
    ws.slack_bot_token = str(_env(f"SLACK_BOT_TOKEN_{sfx}", default=""))
    if "events" in notify:
        ws.notify_events = [str(e) for e in notify["events"]]
    auto = spec.get("auto", {})
    ws.auto_on = str(auto.get("on", "")).lower()
    if ws.auto_on not in ("", "label", "assigned", "status"):
        raise ValueError(f"[workspaces.auto] on = {ws.auto_on!r} for {wid}: use \"label\", \"assigned\", \"status\" or leave it out")
    ws.auto_label = str(auto.get("label", ws.auto_label))
    ws.auto_statuses = [str(st) for st in auto.get("statuses", [])]
    ws.jira_webhook_secret = str(_env(f"JIRA_WEBHOOK_SECRET_{sfx}", default=""))
    return ws


def load_settings(config_path: str | Path | None = None) -> Settings:
    load_dotenv(Path(".env"))
    path = Path(config_path).expanduser().resolve() if config_path else _find_config()
    if path:
        load_dotenv(path.parent / ".env")
    data: dict[str, Any] = tomllib.loads(path.read_text()) if path else {}

    general = data.get("general", {})
    jira_defaults = data.get("jira", {})
    gh_defaults = data.get("github", {})
    pipeline = data.get("pipeline", {})
    server = data.get("server", {})
    agent = data.get("agent", {})

    s = Settings(config_path=path)
    s.title = general.get("name", s.title)
    s.home = Path(_env("ALCHEMICA_HOME", default=general.get("home", str(s.home)))).expanduser()
    s.database_url = _env("ALCHEMICA_DATABASE_URL", default=data.get("database", {}).get("url", ""))
    s.branch_prefix = general.get("branch_prefix", s.branch_prefix)
    s.git_author_name = gh_defaults.get("author_name")
    s.git_author_email = gh_defaults.get("author_email")

    if data.get("workspaces"):
        for spec in data["workspaces"]:
            wid = spec.get("id") or re.sub(r"[^a-z0-9]+", "-", spec.get("name", "").lower()).strip("-")
            if not wid:
                raise ValueError("Every [[workspaces]] entry needs an `id`.")
            s.workspaces.append(_build_workspace(wid, spec, jira_defaults, gh_defaults, legacy=False))
    else:  # single-company config (the original format)
        org = general.get("org", "code-alchemica")
        legacy_spec = {
            "name": general.get("company", org),
            "github_org": org,
            "default_repo": data.get("default_repo") or general.get("default_repo"),
            "default_base_branch": general.get("default_base_branch", "main"),
            "repos": data.get("repos", []),
        }
        s.workspaces.append(_build_workspace(general.get("id", org), legacy_spec, jira_defaults, gh_defaults, legacy=True))
    ids = [w.id.lower() for w in s.workspaces]
    if len(ids) != len(set(ids)):
        raise ValueError(f"Workspace ids must be unique: {ids}")
    for i, ws in enumerate(s.workspaces):
        ws.color = ws.color or PALETTE[i % len(PALETTE)]

    s.auto_publish = _bool(_env("ALCHEMICA_AUTO_PUBLISH", default=pipeline.get("auto_publish", s.auto_publish)))
    s.draft_pr = _bool(pipeline.get("draft_pr", s.draft_pr))
    s.max_concurrent_jobs = int(pipeline.get("max_concurrent_jobs", s.max_concurrent_jobs))

    s.server_host = _env("ALCHEMICA_HOST", default=server.get("host", s.server_host))
    s.server_port = int(_env("ALCHEMICA_PORT", default=server.get("port", s.server_port)))
    s.server_token = _env("ALCHEMICA_SERVER_TOKEN", default="")

    group = data.get("group", {})
    oidc = group.get("oidc", {})
    s.group = GroupConfig(
        enabled=_bool(_env("ALCHEMICA_GROUP", default=group.get("enabled", False))),
        public_url=str(_env("ALCHEMICA_PUBLIC_URL", default=group.get("public_url", ""))).rstrip("/"),
        admins=list(group.get("admins", [])),
        allowed_domains=list(group.get("allowed_domains", [])),
        session_days=int(group.get("session_days", 7)),
        secret_key=_env("ALCHEMICA_SECRET_KEY", default=""),
        oidc=OIDCConfig(
            issuer=str(oidc.get("issuer", "")).rstrip("/"),
            client_id=_env("ALCHEMICA_OIDC_CLIENT_ID", default=oidc.get("client_id", "")),
            client_secret=_env("ALCHEMICA_OIDC_CLIENT_SECRET", default=""),
            scopes=oidc.get("scopes", "openid email profile"),
            label=oidc.get("label", "your company account"),
        ),
        atlassian=AtlassianAppConfig(
            client_id=_env("ALCHEMICA_ATLASSIAN_CLIENT_ID", default=group.get("atlassian", {}).get("client_id", "")),
            client_secret=_env("ALCHEMICA_ATLASSIAN_CLIENT_SECRET", default=""),
        ),
        github=GitHubAppConfig(
            client_id=_env("ALCHEMICA_GITHUB_APP_CLIENT_ID", default=group.get("github", {}).get("client_id", "")),
            client_secret=_env("ALCHEMICA_GITHUB_APP_CLIENT_SECRET", default=""),
            slug=group.get("github", {}).get("slug", ""),
            web_url=str(group.get("github", {}).get("web_url", "https://github.com")).rstrip("/"),
            api_url=str(group.get("github", {}).get("api_url", "https://api.github.com")).rstrip("/"),
        ),
        encryption_keys=[k for k in str(_env("ALCHEMICA_ENCRYPTION_KEY", default="")).split(",") if k.strip()],
        github_webhook_secret=str(_env("ALCHEMICA_GITHUB_WEBHOOK_SECRET", default="")),
        auto_start_per_hour=int(group.get("auto_start_per_hour", 5)),
    )
    n = data.get("notifications", {})
    s.notifications = NotifyConfig(
        slack_bot_token=str(_env("SLACK_BOT_TOKEN", default="")),
        vapid_private_key=str(_env("ALCHEMICA_VAPID_PRIVATE_KEY", default="")),
        vapid_subject=str(_env("ALCHEMICA_VAPID_SUBJECT", default="") or (s.group.public_url if s.group.public_url.startswith("https://") else "")),
        allowed_hosts=list(n.get("allowed_hosts", DEFAULT_NOTIFY_HOSTS)),
        retry_minutes=[int(m) for m in n.get("retry_minutes", [1, 5, 30, 120, 360])],
    )

    a = s.agent
    a.backend = _env("ALCHEMICA_AGENT_BACKEND", default=agent.get("backend", a.backend))
    a.model = _env("ALCHEMICA_MODEL", default=agent.get("model", a.model))
    a.effort = agent.get("effort", a.effort)
    a.max_turns = int(agent.get("max_turns", a.max_turns))
    a.max_budget_usd = float(agent.get("max_budget_usd", a.max_budget_usd))
    a.fix_attempts = int(agent.get("fix_attempts", a.fix_attempts))
    a.allow_web = _bool(agent.get("allow_web", a.allow_web))
    a.os_sandbox = _bool(agent.get("os_sandbox", a.os_sandbox))
    a.extra_instructions = agent.get("extra_instructions", a.extra_instructions)
    a.blocked_commands = list(agent.get("blocked_commands", a.blocked_commands)) + list(
        agent.get("extra_blocked_commands", [])
    )

    sb = data.get("sandbox", {})
    s.sandbox = SandboxConfig(
        mode=_env("ALCHEMICA_SANDBOX", default=sb.get("mode", "local")),
        image=sb.get("image", "alchemica-runner:latest"),
        docker=sb.get("docker", "docker"),
        agent_ctl=sb.get("agent_ctl", "agent-ctl"),
        network=sb.get("network", "per-job"),
        llm_proxy_container=sb.get("llm_proxy_container", "alchemica-llm-proxy"),
        egress_proxy_container=sb.get("egress_proxy_container", "alchemica-egress-proxy"),
        runtime=sb.get("runtime", ""),
        cpus=float(sb.get("cpus", 2.0)),
        memory=str(sb.get("memory", "4g")),
        pids=int(sb.get("pids", 512)),
        timeout_minutes=int(sb.get("timeout_minutes", 120)),
        llm_proxy_url=sb.get("llm_proxy_url", "http://llm-proxy:8787"),
        egress_proxy_url=sb.get("egress_proxy_url", "http://egress-proxy:3128"),
        egress_allow=list(sb.get("egress_allow", DEFAULT_EGRESS_ALLOW)) + list(sb.get("extra_egress_allow", [])),
        host_home=_env("ALCHEMICA_HOST_HOME", default=sb.get("host_home", "")),
        user=sb.get("user", ""),
    )

    b = data.get("budgets", {})
    s.budgets = BudgetConfig(
        group_monthly_usd=float(b.get("group_monthly_usd", 0)),
        company_monthly_usd=float(b.get("company_monthly_usd", 0)),
        person_monthly_usd=float(b.get("person_monthly_usd", 0)),
        companies={str(k).lower(): float(v) for k, v in b.get("companies", {}).items()},
        people={str(k).lower(): float(v) for k, v in b.get("people", {}).items()},
        warn_at=float(b.get("warn_at", 0.8)),
    )
    s.audit_retention_days = int(data.get("audit", {}).get("retention_days", 365))

    init = _env("ALCHEMICA_INIT", default=str(path.parent / "alchemica_init.py") if path else None)
    s.tasks = load_tasks(data.get("tasks", []), Path(init).expanduser() if init else None)
    return s
