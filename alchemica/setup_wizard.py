"""`alchemica setup`: get personal mode running against your real Jira, GitHub and Claude.

You type your tokens into your own terminal (hidden), each one is checked against the service
right away, you pick the Jira projects and repositories, and the wizard writes alchemica.toml and
.env (readable only by you). Nothing leaves this computer except the checks themselves.
"""

from __future__ import annotations

import json
import os
import shutil
import subprocess
from dataclasses import dataclass, field
from datetime import date
from pathlib import Path
from typing import Any, Callable

import httpx

GITHUB_API = "https://api.github.com"
ANTHROPIC_API = "https://api.anthropic.com"


class SetupError(Exception):
    """A check failed, with what to do about it."""


def make_client() -> httpx.Client:
    return httpx.Client(timeout=20, follow_redirects=False)


# ---- the checks ----------------------------------------------------------------------------------


def normalize_site(site: str) -> str:
    site = site.strip().rstrip("/")
    if not site:
        raise SetupError("Enter your Jira site, e.g. https://code-alchemica.atlassian.net")
    if "://" not in site:
        site = "https://" + (site if "." in site else f"{site}.atlassian.net")
    if not site.startswith("https://"):
        raise SetupError("Use the https:// address of your Jira site.")
    return site


def check_jira(client: httpx.Client, site: str, email: str, token: str) -> tuple[str, list[dict[str, str]]]:
    """Your name on the site, and the projects you can see."""
    auth = (email.strip(), token.strip())
    try:
        me = client.get(f"{site}/rest/api/3/myself", auth=auth)
    except httpx.HTTPError as e:
        raise SetupError(f"Couldn't reach {site} ({type(e).__name__}). Check the address.") from None
    if me.status_code in (401, 403):
        raise SetupError("Jira didn't accept that email and API token. Create a token at https://id.atlassian.com/manage-profile/security/api-tokens")
    if me.status_code == 404 or not me.headers.get("content-type", "").startswith("application/json"):
        raise SetupError(f"{site} doesn't look like a Jira Cloud site.")
    me.raise_for_status()
    projects: list[dict[str, str]] = []
    start = 0
    while True:
        r = client.get(f"{site}/rest/api/3/project/search", params={"startAt": start, "maxResults": 50, "orderBy": "key"}, auth=auth)
        r.raise_for_status()
        data = r.json()
        projects += [{"key": p["key"], "name": p.get("name", p["key"])} for p in data.get("values", [])]
        if data.get("isLast", True) or not data.get("values"):
            break
        start += len(data["values"])
    return str(me.json().get("displayName") or email), projects


def check_github(client: httpx.Client, token: str, org: str) -> tuple[str, list[dict[str, Any]]]:
    """Your login, and the organization's repositories your token can see (most recently pushed first)."""
    headers = {"Authorization": f"Bearer {token.strip()}", "Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}
    try:
        me = client.get(f"{GITHUB_API}/user", headers=headers)
    except httpx.HTTPError as e:
        raise SetupError(f"Couldn't reach GitHub ({type(e).__name__}).") from None
    if me.status_code == 401:
        raise SetupError("GitHub didn't accept that token.")
    me.raise_for_status()
    r = client.get(f"{GITHUB_API}/orgs/{org}/repos", params={"per_page": 100, "sort": "pushed"}, headers=headers)
    if r.status_code == 404:
        raise SetupError(f"GitHub has no organization {org!r} that this token can see.")
    r.raise_for_status()
    repos = [{"name": x["name"], "default_branch": x.get("default_branch") or "main", "archived": x.get("archived", False),
              "permissions": x.get("permissions") or {}} for x in r.json()]
    if not repos:
        raise SetupError(f"The token can't see any repository in {org}. A fine-grained token needs the repositories selected, "
                         "with Contents and Pull requests (read and write), Issues, Checks and Metadata (read).")
    return str(me.json()["login"]), [x for x in repos if not x["archived"]]


def suggest_commands(client: httpx.Client, token: str, org: str, repo: str) -> tuple[str, str]:
    """(setup_command, test_command) guessed from the files at the repository's root."""
    headers = {"Authorization": f"Bearer {token.strip()}", "Accept": "application/vnd.github+json"}
    try:
        r = client.get(f"{GITHUB_API}/repos/{org}/{repo}/contents/", headers=headers)
        names = {x["name"] for x in r.json()} if r.status_code == 200 and isinstance(r.json(), list) else set()
    except (httpx.HTTPError, ValueError):
        names = set()
    if "package.json" in names:
        manager = "pnpm" if "pnpm-lock.yaml" in names else "yarn" if "yarn.lock" in names else "npm"
        install = {"npm": "npm ci", "pnpm": "pnpm install --frozen-lockfile", "yarn": "yarn install --frozen-lockfile"}[manager]
        return install, f"{manager} test" if manager != "npm" else "npm test"
    if "uv.lock" in names:
        return "uv sync", "uv run pytest -q"
    if "pyproject.toml" in names or "requirements.txt" in names:
        setup = "pip install -e '.[dev]'" if "pyproject.toml" in names else "pip install -r requirements.txt"
        return setup, "pytest -q"
    if "go.mod" in names:
        return "", "go test ./..."
    if "Cargo.toml" in names:
        return "", "cargo test"
    if "pom.xml" in names:
        return "", "mvn -q test"
    if "build.gradle" in names or "build.gradle.kts" in names:
        return "", "./gradlew test"
    return "", ""


def check_anthropic(client: httpx.Client, key: str) -> None:
    try:
        r = client.get(f"{ANTHROPIC_API}/v1/models", headers={"x-api-key": key.strip(), "anthropic-version": "2023-06-01"})
    except httpx.HTTPError as e:
        raise SetupError(f"Couldn't reach Anthropic ({type(e).__name__}).") from None
    if r.status_code in (401, 403):
        raise SetupError("Anthropic didn't accept that API key. Create one at https://console.anthropic.com/settings/keys")
    r.raise_for_status()


def gh_cli_token() -> str:
    """Your GitHub CLI login's token, if `gh` is installed and signed in."""
    gh = shutil.which("gh")
    if not gh:
        return ""
    try:
        p = subprocess.run([gh, "auth", "token"], capture_output=True, text=True, timeout=10)
    except (OSError, subprocess.TimeoutExpired):
        return ""
    return p.stdout.strip() if p.returncode == 0 else ""


# ---- what gets written ----------------------------------------------------------------------------


@dataclass
class Rule:
    repo: str
    projects: list[str] = field(default_factory=list)
    setup_command: str = ""
    test_command: str = ""
    base_branch: str = ""


@dataclass
class Answers:
    company_id: str = "alchemica"
    company_name: str = "Code Alchemica"
    org: str = "code-alchemica"
    jira_site: str = ""
    jira_email: str = ""
    jira_token: str = ""
    projects: list[str] = field(default_factory=list)
    github_token: str = ""
    github_from_gh: bool = False
    rules: list[Rule] = field(default_factory=list)
    default_repo: str = ""
    anthropic_key: str = ""
    max_budget_usd: float = 3.0
    monthly_usd: float = 50.0
    paddock: bool = False  # paddock is installed: run each job in a workspace of its own there


def _s(value: str) -> str:
    return json.dumps(value)  # a TOML basic string: JSON's escaping is valid TOML


def render_toml(a: Answers) -> str:
    lines = [
        f"# Written by `alchemica setup` on {date.today().isoformat()}. Secrets are in .env, not here.",
        "# Every option, explained: alchemica/templates/alchemica.example.toml",
        "",
        "[general]",
        'name = "alchemica"',
        "",
        "[agent]",
        'backend = "claude"',
        f"max_budget_usd = {a.max_budget_usd:g}           # per run: the agent stops when it reaches this",
        "",
        "[pipeline]",
        "auto_publish = false               # you approve in the dashboard before anything is pushed",
        "draft_pr = true",
        "max_concurrent_jobs = 2",
        "",
        "[sandbox]",
        ('mode = "paddock"                   # each job in its own paddock workspace (run `paddock` to watch and answer it)' if a.paddock
         else 'mode = "local"                     # jobs run on this computer, in their own git worktrees'),
        "",
        "[budgets]",
        f"person_monthly_usd = {a.monthly_usd:g}         # 0 = no monthly limit",
        "warn_at = 0.8",
        "",
        "[[workspaces]]",
        f"id = {_s(a.company_id)}",
        f"name = {_s(a.company_name)}",
        f"github_org = {_s(a.org)}",
    ]
    if a.default_repo:
        lines.append(f"default_repo = {_s(a.default_repo)}")
    lines += ["", "[workspaces.jira]", f"base_url = {_s(a.jira_site)}", f"projects = [{', '.join(_s(p) for p in a.projects)}]"]
    for r in a.rules:
        lines += ["", "[[workspaces.repos]]", f"repo = {_s(r.repo)}"]
        if r.projects:
            lines.append(f"projects = [{', '.join(_s(p) for p in r.projects)}]")
        if r.base_branch:
            lines.append(f"base_branch = {_s(r.base_branch)}")
        if r.setup_command:
            lines.append(f"setup_command = {_s(r.setup_command)}")
        if r.test_command:
            lines.append(f"test_command = {_s(r.test_command)}")
    return "\n".join(lines) + "\n"


def render_env(a: Answers) -> str:
    lines = [
        f"# Written by `alchemica setup` on {date.today().isoformat()}. Keep this file private (it is chmod 600).",
        "",
        "# Jira Cloud: your Atlassian account (https://id.atlassian.com/manage-profile/security/api-tokens)",
        f"JIRA_EMAIL={a.jira_email}",
        f"JIRA_API_TOKEN={a.jira_token}",
        "",
        "# GitHub" + (" (your GitHub CLI login's token: `gh auth refresh` renews it)" if a.github_from_gh else ""),
        f"GITHUB_TOKEN={a.github_token}",
        "",
        "# Claude" + ("" if a.anthropic_key else ": no API key, so the Claude login on this computer is used"),
    ]
    lines.append(f"ANTHROPIC_API_KEY={a.anthropic_key}" if a.anthropic_key else "# ANTHROPIC_API_KEY=")
    return "\n".join(lines) + "\n"


def write_files(a: Answers, folder: Path) -> tuple[Path, Path]:
    toml_path, env_path = folder / "alchemica.toml", folder / ".env"
    toml_path.write_text(render_toml(a))
    fd = os.open(env_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(render_env(a))
    os.chmod(env_path, 0o600)
    return toml_path, env_path


# ---- the conversation --------------------------------------------------------------------------------


def pick(prompt: str, options: list[str], ask: Callable[..., str], default: str = "") -> list[str]:
    """Numbers or names, comma-separated; "all" for everything."""
    while True:
        raw = ask(prompt, default=default).strip()
        if raw.lower() in ("all", "*"):
            return list(options)
        chosen: list[str] = []
        ok = True
        for part in [p.strip() for p in raw.split(",") if p.strip()]:
            if part.isdigit() and 1 <= int(part) <= len(options):
                chosen.append(options[int(part) - 1])
            elif part in options or part.upper() in options:
                chosen.append(part if part in options else part.upper())
            else:
                ok = False
        if ok:
            return list(dict.fromkeys(chosen))
        print("  Use the numbers or names from the list, separated by commas.")
