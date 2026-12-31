"""Paddock command line.

    paddock serve                 start the dashboard (http://127.0.0.1:21312)
    paddock jira                  your open Jira tickets
    paddock gh prs|issues|reviews your GitHub work in the org
    paddock build WEB-123 -f      start a job on the running server and follow it
    paddock do "task api: …"      run any dashboard command
    paddock run WEB-123           run a job in this process, no server (CI / cron)
"""

from __future__ import annotations

import asyncio
import json
import os
import secrets
import shutil
import sys
from pathlib import Path
from typing import Any

import httpx
import typer

from .config import Settings, env_suffix, load_settings

app = typer.Typer(add_completion=False, no_args_is_help=True, help="Paddock: builds your Jira and GitHub tickets with Claude, and waits for your approval.")
gh_app = typer.Typer(no_args_is_help=True, help="Your GitHub work in the org.")
app.add_typer(gh_app, name="gh")

CONFIG_OPT = typer.Option(None, "--config", "-c", help="Path to alchemica.toml")
STOPPED = ("awaiting_approval", "done", "failed", "cancelled")

# ---- output helpers ------------------------------------------------------------------------

STATUS_COLORS = {
    "running": "blue", "publishing": "blue", "queued": "white", "awaiting_approval": "yellow",
    "done": "green", "failed": "red", "cancelled": "bright_black",
}


def _status(s: str) -> str:
    return typer.style(f"{s:<17}", fg=STATUS_COLORS.get(s, "white"))


def format_event(ev: dict[str, Any]) -> str | None:
    d, t = ev.get("data", {}), ev.get("type")

    def dim(s: str) -> str:
        return typer.style(s, dim=True)

    if t == "stage":
        icon = {"start": "▸", "done": "✓", "fail": "✗", "skip": "–"}.get(d["status"], "")
        color = {"done": "green", "fail": "red"}.get(d["status"], "cyan")
        return typer.style(f"{icon} {d['stage']}" + (f" — {d['detail']}" if d.get("detail") else ""), fg=color, bold=True)
    if t == "log":
        return dim(f"  [{d['stream']}] {d['line']}")
    if t == "agent.text":
        return d["text"]
    if t == "agent.tool":
        if d.get("name") == "TodoWrite":
            marks = {"completed": "●", "in_progress": "◐"}
            return "\n".join(typer.style(f"  {marks.get(x['status'], '○')} {x['content']}", fg="magenta") for x in d.get("todos", []))
        arg = d.get("command") or d.get("path") or d.get("pattern") or d.get("description") or d.get("input") or ""
        return typer.style(f"  ⚙ {d['name']}", fg="magenta") + f" {arg.splitlines()[0] if arg else ''}"
    if t == "agent.tool_result":
        return typer.style("    ✗ tool error", fg="red") if d.get("is_error") else None
    if t == "agent.denied":
        return typer.style(f"  ⛔ blocked {d['tool']}: {d['reason']}", fg="yellow")
    if t == "agent.result":
        return typer.style(f"■ agent {d['subtype']} · {d.get('turns', 0)} turns · ${d.get('cost_usd') or 0:.2f}", bold=True)
    if t == "checks":
        return typer.style(f"{'✓' if d['passed'] else '✗'} checks `{d['command']}` exit {d['exit_code']}", fg="green" if d["passed"] else "red")
    if t == "diff":
        return d.get("stat", "")
    if t == "pr":
        return typer.style(f"⇪ pull request: {d['url']}", fg="green", bold=True)
    if t == "error":
        return typer.style(f"✗ {d['message']}", fg="red")
    if t == "status":
        return dim(f"status → {d['status']}")
    if t == "ticket":
        return typer.style(f"{d['key']}: {d['title']}", bold=True) + (f"  {d['url']}" if d.get("url") else "")
    if t == "user.message":
        return typer.style(f"you: {d['text']}", fg="cyan")
    return None


class Server:
    """Thin client for a running `paddock serve`."""

    def __init__(self, s: Settings):
        self.s = s
        host = "127.0.0.1" if s.server_host in ("0.0.0.0", "::") else s.server_host
        headers = {"X-Alchemica": "1"}
        if s.server_token:
            headers["Authorization"] = f"Bearer {s.server_token}"
        self.http = httpx.Client(base_url=f"http://{host}:{s.server_port}", headers=headers, timeout=30)

    def call(self, method: str, path: str, **kw: Any) -> Any:
        try:
            r = self.http.request(method, "/api" + path, **kw)
        except httpx.ConnectError:
            typer.secho("The Paddock server isn't running. Start it with `paddock serve`, or use `paddock run`.", fg="red", err=True)
            raise typer.Exit(2)
        if r.status_code == 401 and self.s.group.enabled:
            typer.secho(f"This Paddock uses SSO sign-in. Use the dashboard at {self.s.group.public_url} "
                        "(command-line access for signed-in users isn't available yet).", fg="red", err=True)
            raise typer.Exit(1)
        if r.status_code >= 400:
            try:
                msg = r.json().get("error") or r.json().get("detail")
            except ValueError:
                msg = r.text
            typer.secho(str(msg), fg="red", err=True)
            raise typer.Exit(1)
        return r.json()

    def follow(self, jid: str) -> str:
        """Stream a job's events until it stops. Returns the final status."""
        status = ""
        with self.http.stream("GET", f"/api/jobs/{jid}/stream", timeout=None) as r:
            event = None
            for raw in r.iter_lines():
                if raw.startswith("event: "):
                    event = raw[7:]
                elif raw.startswith("data: "):
                    data = json.loads(raw[6:])
                    if event == "event":
                        out = format_event(data)
                        if out:
                            typer.echo(out)
                    elif event == "job":
                        status = data["status"]
                        if status in STOPPED:
                            return status
        return status


def _after_follow(status: str, jid: str) -> None:
    if status == "awaiting_approval":
        typer.secho(f"\nWaiting for your review. Approve with `paddock approve {jid}` or in the dashboard.", fg="yellow")
    elif status == "failed":
        raise typer.Exit(1)


# ---- setup ----------------------------------------------------------------------------------


@app.command()
def init(force: bool = typer.Option(False, help="Overwrite existing files")) -> None:
    """Write starter alchemica.toml and .env files in the current directory."""
    here = Path(__file__).parent / "templates"
    for name, target in (("alchemica.example.toml", "alchemica.toml"), ("env.example", ".env"),
                         ("alchemica_init.example.py", "alchemica_init.example.py")):
        dest = Path(target)
        if dest.exists() and not force:
            typer.echo(f"skip {dest} (exists; use --force)")
            continue
        shutil.copy(here / name, dest)
        typer.secho(f"wrote {dest}", fg="green")
    typer.echo("Next: add your companies and repos to alchemica.toml, tokens to .env, then run `paddock doctor`.\n"
               "Rename alchemica_init.example.py to alchemica_init.py to use Python-defined steps.")


@app.command()
def setup(
    folder: Path = typer.Option(Path("."), help="Where to write alchemica.toml and .env"),
    force: bool = typer.Option(False, help="Replace existing files without asking"),
) -> None:
    """Set up personal mode with your real Jira, GitHub and Claude: asks, checks each key, writes the files."""
    from . import setup_wizard as w

    def ask(text: str, default: str = "", hide: bool = False) -> str:
        return str(typer.prompt(text, default=default, hide_input=hide, show_default=bool(default) and not hide))

    def step(title: str) -> None:
        typer.secho(f"\n{title}", fg="magenta", bold=True)

    def ok(text: str) -> None:
        typer.secho(f"  ✓ {text}", fg="green")

    def bad(text: str) -> None:
        typer.secho(f"  ✗ {text}", fg="red")

    if ((folder / "alchemica.toml").exists() or (folder / ".env").exists()) and not force:
        if not typer.confirm(f"alchemica.toml or .env already exist in {folder}. Replace them?", default=False):
            raise typer.Exit(1)
    from .paddock import find_agent_ctl

    a = w.Answers(paddock=os.name == "posix" and find_agent_ctl() is not None)
    client = w.make_client()
    typer.secho("⚗ Paddock setup: your tokens stay on this computer, in .env (readable only by you).", bold=True)

    step("1/4  Jira")
    while True:
        try:
            a.jira_site = w.normalize_site(ask("Jira site", default="https://code-alchemica.atlassian.net"))
            a.jira_email = ask("Your Atlassian email")
            a.jira_token = ask("API token (hidden) — create one at https://id.atlassian.com/manage-profile/security/api-tokens", hide=True)
            who, projects = w.check_jira(client, a.jira_site, a.jira_email, a.jira_token)
            break
        except w.SetupError as e:
            bad(str(e))
    ok(f"Signed in to Jira as {who}: {len(projects)} project(s)")
    keys = [p["key"] for p in projects]
    for i, p in enumerate(projects, 1):
        typer.echo(f"  {i:>3}. {p['key']:<10} {p['name']}")
    a.projects = w.pick("Which projects should Paddock build? (numbers or keys, comma-separated, or 'all')", keys, ask,
                        default="all" if len(keys) <= 5 else "") if keys else []

    step("2/4  GitHub")
    a.org = ask("GitHub organization", default="code-alchemica")
    gh = w.gh_cli_token()
    while True:
        if gh and typer.confirm("Use your GitHub CLI (gh) login for GitHub?", default=True):
            a.github_token, a.github_from_gh = gh, True
        else:
            gh = ""
            a.github_token = ask("GitHub token (hidden): Contents and Pull requests read & write; Issues, Checks, Metadata read", hide=True)
        try:
            login, repos = w.check_github(client, a.github_token, a.org)
            break
        except w.SetupError as e:
            bad(str(e))
            gh = ""
            a.org = ask("GitHub organization", default=a.org)
    ok(f"Signed in to GitHub as {login}: {len(repos)} repositories in {a.org}")
    names = [r["name"] for r in repos]
    for i, name in enumerate(names[:40], 1):
        typer.echo(f"  {i:>3}. {name}")
    by_repo: dict[str, w.Rule] = {}
    for key in a.projects:
        choice = w.pick(f"Repository for {key} tickets (number or name; Enter to skip)", names, ask, default="")
        if choice:
            by_repo.setdefault(choice[0], w.Rule(repo=choice[0])).projects.append(key)
    for rule in by_repo.values():
        setup_cmd, test_cmd = w.suggest_commands(client, a.github_token, a.org, rule.repo)
        rule.setup_command = ask(f"  {rule.repo}: command to install dependencies (Enter for none)", default=setup_cmd)
        rule.test_command = ask(f"  {rule.repo}: command that runs the tests (Enter for none)", default=test_cmd)
    a.rules = list(by_repo.values())
    if len(a.rules) == 1:
        a.default_repo = a.rules[0].repo
    a.company_id = ask("A short id for this company (used in commands like build alchemica:WEB-12)", default=a.org.split("-")[-1].lower())
    a.company_name = ask("Its name on the dashboard", default=a.org.replace("-", " ").title())

    step("3/4  Claude")
    while True:
        a.anthropic_key = ask("Anthropic API key (hidden; Enter to use the Claude Code login on this computer)", default="", hide=True)
        if not a.anthropic_key:
            break
        try:
            w.check_anthropic(client, a.anthropic_key)
            ok("Anthropic accepted the key")
            break
        except w.SetupError as e:
            bad(str(e))
    a.max_budget_usd = float(ask("Most a single run may spend, in USD", default="3"))
    a.monthly_usd = float(ask("Monthly limit for your jobs, in USD (0 = none)", default="50"))

    step("4/4  Writing the files")
    toml_path, env_path = w.write_files(a, folder)
    ok(f"{toml_path}")
    ok(f"{env_path} (only you can read it)")
    typer.echo("\nNext:\n  paddock doctor      # checks everything once more\n  paddock serve       # → http://127.0.0.1:21312")
    if not a.anthropic_key:
        typer.echo("Claude: jobs use the Claude Code login on this computer. If a job says it isn't logged in, add ANTHROPIC_API_KEY to .env.")


@app.command()
def keygen() -> None:
    """Print fresh keys for group mode (.env): token encryption + login signing."""
    from .auth.crypto import Cipher

    typer.echo(f"ALCHEMICA_ENCRYPTION_KEY={Cipher.generate_key()}")
    typer.echo(f"ALCHEMICA_SECRET_KEY={secrets.token_urlsafe(48)}")
    from .webpush import Vapid

    typer.echo(f"ALCHEMICA_VAPID_PRIVATE_KEY={Vapid.generate().private_value()}  # push notifications to phones and desktops")
    typer.secho("Keep these secret. Losing ALCHEMICA_ENCRYPTION_KEY means everyone reconnects their accounts.", fg="yellow", err=True)


def _doctor_docker(s: Settings, line: Any) -> None:
    import subprocess

    cfg = s.sandbox

    def docker(*args: str) -> tuple[int, str]:
        try:
            p = subprocess.run([cfg.docker, *args], capture_output=True, text=True, timeout=20)
            return p.returncode, (p.stdout + p.stderr).strip()
        except (OSError, subprocess.TimeoutExpired) as e:
            return 1, str(e)

    code, out = docker("version", "--format", "{{.Server.Version}}")
    line(code == 0, "Docker", f"server {out}" if code == 0 else out[-200:])
    if code != 0:
        return
    code, _ = docker("image", "inspect", "--format", "{{.Id}}", cfg.image)
    line(code == 0, "job image", cfg.image if code == 0 else f"{cfg.image} not found: docker build -f deploy/runner.Dockerfile -t {cfg.image} .")
    if cfg.network == "per-job":
        for container, what, setting in ((cfg.llm_proxy_container, "LLM proxy", "llm_proxy_container"),
                                         (cfg.egress_proxy_container, "egress proxy", "egress_proxy_container")):
            code, out = docker("inspect", "-f", "{{.State.Running}}", container)
            running = code == 0 and out == "true"
            line(running, f"{what} container", container if running else f"{container!r} isn't running (or set [sandbox] {setting})")
        line(True, "job networks", "a private internal network per job")
    else:
        code, out = docker("network", "inspect", "-f", "{{.Internal}}", cfg.network)
        internal = code == 0 and out == "true"
        line(internal, "job network", f"{cfg.network}: shared, so jobs can reach each other (use \"per-job\" on a shared server)"
             if internal else f"{cfg.network} is missing or not --internal")


@app.command()
def doctor(
    config: Path | None = CONFIG_OPT,
    role: str = typer.Option("all", help="Group mode: what this process is: all | web | worker"),
    quick: bool = typer.Option(False, "--quick", help="Only check the configuration (no database, Docker or network)"),
) -> None:
    """Check configuration, credentials and tools."""
    s = load_settings(config)
    if role not in ("all", "web", "worker"):
        raise typer.BadParameter("role is all, web or worker")
    ok = True

    def line(good: bool, label: str, detail: str = "") -> None:
        nonlocal ok
        ok &= good
        typer.echo(f"{typer.style('✓' if good else '✗', fg='green' if good else 'red')} {label}" + (f"  {typer.style(detail, dim=True)}" if detail else ""))

    line(s.config_path is not None, "config file", str(s.config_path or "none found (using defaults)"))
    if role != "web":
        line(bool(shutil.which("git")), "git installed")
    if s.agent.backend == "claude":
        try:
            import claude_agent_sdk

            version = getattr(claude_agent_sdk, "__version__", "?")
            auth = "through the LLM proxy" if s.sandbox.mode == "docker" else "auth via `claude` login or ANTHROPIC_API_KEY"
            line(True, "Claude Agent SDK", f"v{version} · model {s.agent.model} · {auth}")
        except ImportError:
            line(False, "Claude Agent SDK", "pip install claude-agent-sdk")
    else:
        line(True, "agent backend", f"{s.agent.backend} (no model calls)")
    if len(s.tasks.tasks):
        line(True, "custom steps", ", ".join(f"{t.name} ({t.hook})" for t in s.tasks.tasks.values()))

    if s.group.enabled:
        _doctor_group(s, line, role, quick)
        raise typer.Exit(0 if ok else 1)
    if quick:
        raise typer.Exit(0 if ok else 1)
    if s.sandbox.mode == "docker":
        _doctor_docker(s, line)

    async def check() -> None:
        from .connections import Connections

        if s.sandbox.mode == "paddock":
            from .paddock import problems

            good, detail = await problems(s)
            line(good, "paddock", detail)

        conn = Connections(s)
        try:
            for ws in s.workspaces:
                typer.secho(f"\n{ws.name}  [{ws.id}]", bold=True)
                line(bool(ws.repos or ws.default_repo), "repo mapping", f"{len(ws.repos)} rule(s), default={ws.default_repo}")
                if ws.id in conn.jira:
                    try:
                        me = await conn.jira[ws.id].myself()
                        items = await conn.jira[ws.id].search(limit=5)
                        line(True, "Jira", f"{ws.jira_base_url} · {me['name']} · {len(items)}+ open ticket(s)")
                    except Exception as e:  # noqa: BLE001
                        line(False, "Jira", f"{ws.jira_base_url}: {str(e)[:200]}")
                else:
                    line(False, "Jira", f"set JIRA_BASE_URL and JIRA_API_TOKEN_{env_suffix(ws.id)} (or the shared JIRA_API_TOKEN)")
                if ws.id in conn.gh:
                    try:
                        me = await conn.gh[ws.id].viewer()
                        line(True, "GitHub", f"@{me['login']} · org {ws.org or '(any)'}")
                    except Exception as e:  # noqa: BLE001
                        line(False, "GitHub", str(e)[:200])
                else:
                    line(False, "GitHub", f"set GITHUB_TOKEN_{env_suffix(ws.id)} (or the shared GITHUB_TOKEN)")
        finally:
            await conn.aclose()

    asyncio.run(check())
    raise typer.Exit(0 if ok else 1)


def _doctor_group(s: Settings, line: Any, role: str, quick: bool) -> None:
    """Group mode: settings for this role, the database, Docker (workers), and each company's setup.
    People's Jira and GitHub access is their own; it shows on their dashboard, not here."""
    from .runtime import settings_problems

    typer.secho(f"\nGroup mode ({role})", bold=True)
    problems = settings_problems(s, role)
    for item in problems:
        line(False, "missing", item)
    if not problems:
        line(True, "group settings", f"{s.group.public_url} · sign-in via {s.group.oidc.issuer or '(not needed by a worker)'}")
    line(s.group.public_url.startswith("https://") or s.group.public_url.startswith("http://localhost"), "public URL uses https",
         s.group.public_url or "(not set)")
    providers = [n for n, c in (("Atlassian", s.group.atlassian.client_id), ("GitHub", s.group.github.client_id)) if c]
    line(bool(providers), "people can connect", ", ".join(providers) or "set up the Atlassian and/or GitHub app")
    if s.group.github.client_id:
        line(bool(s.group.github.slug), "GitHub App address", f"github.com/apps/{s.group.github.slug}" if s.group.github.slug else "set [group.github] slug")
    if quick:
        return

    from .db import LATEST

    try:
        from .store import Store

        store = Store(s.db_url)
        with store.engine.connect() as conn:
            import sqlalchemy as sa

            version = conn.execute(sa.text("SELECT version FROM schema_version")).scalar()
        line(version == LATEST, "database", f"{store.dialect} · schema v{version}" + ("" if version == LATEST else f" (expected v{LATEST})"))
        people = len([u for u in store.list_users() if u["email"]])
        line(True, "people signed up", str(people))
        store.close()
    except Exception as e:  # noqa: BLE001
        line(False, "database", str(e).splitlines()[0][:200])

    if role != "web" and s.sandbox.mode == "docker":
        _doctor_docker(s, line)

    for ws in s.workspaces:
        typer.secho(f"\n{ws.name}  [{ws.id}]", bold=True)
        line(bool(ws.jira_base_url or ws.org), "Jira site / GitHub org", f"{ws.jira_base_url or 'no Jira'} · {ws.org or 'no GitHub org'}")
        line(bool(ws.repos or ws.default_repo), "repo mapping", f"{len(ws.repos)} rule(s), default={ws.default_repo}")
        line(bool(ws.email_domains or ws.admins or ws.members or ws.jira_base_url), "how people join",
             ", ".join(filter(None, [f"emails @{', @'.join(ws.email_domains)}" if ws.email_domains else "",
                                      "anyone whose Atlassian account opens the site" if ws.jira_base_url else ""])) or "nobody yet")


def _refuse_if_misconfigured(s: Settings, role: str = "all") -> None:
    from .runtime import settings_problems

    problems = settings_problems(s, role)
    if problems:
        typer.secho("Group mode needs a little more configuration before it can start:", fg="red", bold=True)
        for item in problems:
            typer.secho(f"  • {item}", fg="red")
        raise typer.Exit(2)


@app.command()
def serve(
    host: str = typer.Option(None, help="Bind address (default 127.0.0.1)"),
    port: int = typer.Option(None, help="Port (default 21312)"),
    with_worker: bool = typer.Option(False, "--with-worker", help="Group mode: also run a job worker in this process"),
    config: Path | None = CONFIG_OPT,
) -> None:
    """Start the dashboard (personal mode: and the job runner)."""
    import uvicorn

    from .server import create_app, is_loopback

    s = load_settings(config)
    if host:
        s.server_host = host
    if port:
        s.server_port = port
    if s.group.enabled:
        from .runtime import settings_problems

        problems = settings_problems(s, "web")
        if problems:
            typer.secho("Group mode needs a little more configuration before it can start:", fg="red", bold=True)
            for item in problems:
                typer.secho(f"  • {item}", fg="red")
            raise typer.Exit(2)
        url = s.group.public_url + "/"
        typer.echo(f"  sign-in: {s.group.oidc.issuer} · redirect URI to register: {s.group.redirect_uri}")
    else:
        if not is_loopback(s.server_host) and not s.server_token:
            s.server_token = secrets.token_urlsafe(24)
            typer.secho("Binding to a non-loopback address: generated a one-time access token (set ALCHEMICA_SERVER_TOKEN to pin one).", fg="yellow")
        url = f"http://{'127.0.0.1' if s.server_host in ('0.0.0.0', '::') else s.server_host}:{s.server_port}/"
        if s.server_token:
            url += f"?token={s.server_token}"
    typer.secho(f"⚗ {s.title} → {url}", fg="magenta", bold=True)
    typer.echo("  companies: " + ", ".join(f"{w.name}{'' if w.jira_enabled or w.github_enabled else ' (not connected)'}" for w in s.workspaces))
    typer.echo(f"  agent: {s.agent.backend} · {s.agent.model} · up to {s.max_concurrent_jobs} job(s) at once")
    typer.echo(f"  data:  {s.home}")
    if s.group.enabled:
        typer.echo("  jobs:  " + ("an in-process worker (--with-worker)" if with_worker else "run by `paddock worker` processes"))
    uvicorn.run(create_app(s, embedded_worker=with_worker), host=s.server_host, port=s.server_port, log_level="warning")


@app.command()
def worker(config: Path | None = CONFIG_OPT) -> None:
    """Run queued jobs (group mode). Start as many as you like; each claims jobs safely."""
    import signal

    from .pipeline import JobManager
    from .runtime import build_runtime
    from .store import Store

    s = load_settings(config)
    _refuse_if_misconfigured(s, "worker")

    async def go() -> None:
        store = Store(s.db_url)
        rt = build_runtime(s, store)
        mgr = JobManager(s, store, rt.factory, role="worker")
        stop = asyncio.Event()
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGINT, signal.SIGTERM):
            loop.add_signal_handler(sig, stop.set)
        typer.secho(f"⚗ worker {mgr.worker_id}: up to {s.max_concurrent_jobs} job(s), sandbox={s.sandbox.mode}", fg="magenta", bold=True)
        await mgr.start()
        try:
            await mgr.run_worker(stop=stop)
        finally:
            await mgr.shutdown()  # running jobs are interrupted; they can be retried
            await rt.aclose()

    asyncio.run(go())


@app.command()
def watch(config: Path | None = CONFIG_OPT) -> None:
    """Open paddock, where every job has a workspace: watch it, answer it, approve it."""
    from .paddock import find_agent_ctl

    s = load_settings(config)
    ctl = find_agent_ctl(s.sandbox.agent_ctl)
    ui = Path(ctl).with_name("paddock") if ctl else None
    if ui is None or not ui.exists():
        typer.secho("Paddock's terminal isn't installed: run ./install.sh in its folder.", fg="red")
        raise typer.Exit(1)
    if s.sandbox.mode != "paddock":
        typer.secho('Jobs don\'t run in the terminal yet: set [sandbox] mode = "paddock" in alchemica.toml.', fg="yellow")
    os.execv(ui, [str(ui)])


@app.command("llm-proxy")
def llm_proxy(
    host: str = typer.Option("0.0.0.0", help="Bind address (on the job network)"),
    port: int = typer.Option(8787),
    config: Path | None = CONFIG_OPT,
) -> None:
    """Forward job containers' Claude calls with the group key; meter and cap them per job."""
    import os

    import uvicorn

    from .budgets import Budgets
    from .llm_proxy import create_proxy_app
    from .store import Store

    s = load_settings(config)
    key = os.environ.get("ANTHROPIC_API_KEY", "")
    if not key:
        typer.secho("Set ANTHROPIC_API_KEY (the group's key) for the LLM proxy. Only this process needs it.", fg="red")
        raise typer.Exit(2)
    typer.secho(f"⚗ llm-proxy on {host}:{port} → api.anthropic.com", fg="magenta", bold=True)
    store = Store(s.db_url)
    uvicorn.run(create_proxy_app(store, key, budgets=Budgets(s, store)), host=host, port=port, log_level="warning")


@app.command("egress-proxy")
def egress_proxy(
    host: str = typer.Option("0.0.0.0", help="Bind address (on the job network)"),
    port: int = typer.Option(3128),
    config: Path | None = CONFIG_OPT,
) -> None:
    """Let job containers reach only allowlisted hosts over HTTPS."""
    import logging

    from .egress import EgressProxy

    s = load_settings(config)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(message)s")
    proxy = EgressProxy(s.sandbox.egress_allow)

    async def go() -> None:
        server = await proxy.serve(host, port)
        typer.secho(f"⚗ egress-proxy on {host}:{port}: {len(s.sandbox.egress_allow)} allowed host(s)", fg="magenta", bold=True)
        async with server:
            await server.serve_forever()

    asyncio.run(go())


# ---- your work ------------------------------------------------------------------------------


WS_OPT = typer.Option(None, "--workspace", "-w", help="Only this company (workspace id)")


def _scope(s: Settings, workspace: str | None) -> list:
    if not workspace:
        return s.workspaces
    ws = s.find_workspace(workspace)
    if not ws:
        typer.secho(f"Unknown company {workspace!r}. Known: {', '.join(w.id for w in s.workspaces)}", fg="red")
        raise typer.Exit(2)
    return [ws]


def _tag(ws, multi: bool) -> str:
    return typer.style(f"{ws.id:<10}", fg="cyan") + " " if multi else ""


@app.command()
def companies(config: Path | None = CONFIG_OPT) -> None:
    """List the companies (workspaces) Paddock knows about."""
    s = load_settings(config)
    for ws in s.workspaces:
        jira = typer.style("jira ✓", fg="green") if ws.jira_enabled else typer.style("jira –", dim=True)
        gh = typer.style("github ✓", fg="green") if ws.github_enabled else typer.style("github –", dim=True)
        typer.echo(f"{typer.style(ws.id, bold=True):<22} {ws.name:<26} {jira}  {gh}  org={ws.org or '-'}  {ws.jira_base_url}")


@app.command()
def jira(jql: str = typer.Option(None, help="Custom JQL (default per company from config)"),
         workspace: str = WS_OPT, config: Path | None = CONFIG_OPT) -> None:
    """Your open Jira tickets across every company, and where the agent would build them."""
    from .connections import Connections

    s = load_settings(config)
    targets = [w for w in _scope(s, workspace) if w.jira_enabled]
    if not targets:
        typer.secho("No company has Jira configured (JIRA_BASE_URL + JIRA_API_TOKEN[_<ID>]).", fg="red")
        raise typer.Exit(1)

    async def go() -> None:
        conn = Connections(s)
        try:
            results = await asyncio.gather(*(conn.jira[w.id].search(jql) for w in targets), return_exceptions=True)
            for ws, items in zip(targets, results):
                if isinstance(items, BaseException):
                    typer.secho(f"{ws.name}: {items}", fg="red")
                    continue
                for i in items:
                    repo = ws.resolve_repo(i) or typer.style("no repo", fg="yellow")
                    typer.echo(f"{_tag(ws, len(s.workspaces) > 1)}{typer.style(i.key, bold=True):<20} {i.status:<14} {i.title[:64]:<64} → {repo}")
        finally:
            await conn.aclose()

    asyncio.run(go())


def _gh(config: Path | None, what: str, workspace: str | None) -> None:
    from .connections import Connections

    s = load_settings(config)
    targets = [w for w in _scope(s, workspace) if w.github_enabled]
    if not targets:
        typer.secho("No company has GitHub configured (GITHUB_TOKEN[_<ID>]).", fg="red")
        raise typer.Exit(1)

    async def one(conn: Connections, ws) -> list:
        c = conn.gh[ws.id]
        return await (c.assigned_issues() if what == "issues" else c.my_prs() if what == "prs" else c.review_requests())

    async def go() -> None:
        conn = Connections(s)
        seen: set[str] = set()
        try:
            results = await asyncio.gather(*(one(conn, w) for w in targets), return_exceptions=True)
            for ws, items in zip(targets, results):
                if isinstance(items, BaseException):
                    typer.secho(f"{ws.name}: {items}", fg="red")
                    continue
                tag = _tag(ws, len(s.workspaces) > 1)
                for i in items:
                    url = i.url if what == "issues" else i["url"]
                    if url in seen:
                        continue
                    seen.add(url)
                    if what == "issues":
                        typer.echo(f"{tag}{typer.style(i.key, bold=True):<40} {i.title[:80]}")
                        continue
                    ch = i.get("checks") or {}
                    mark = {"success": typer.style("✓", fg="green"), "failure": typer.style("✗", fg="red"), "pending": typer.style("●", fg="yellow")}.get(ch.get("state", ""), " ")
                    draft = typer.style(" draft", dim=True) if i.get("draft") else ""
                    typer.echo(f"{tag}{mark} {typer.style(i['repo'] + '#' + str(i['number']), bold=True):<40} {i['title'][:64]}{draft}  {i['url']}")
        finally:
            await conn.aclose()

    asyncio.run(go())


@gh_app.command("issues")
def gh_issues(workspace: str = WS_OPT, config: Path | None = CONFIG_OPT) -> None:
    """Open issues assigned to you, across companies."""
    _gh(config, "issues", workspace)


@gh_app.command("prs")
def gh_prs(workspace: str = WS_OPT, config: Path | None = CONFIG_OPT) -> None:
    """Your open pull requests with CI status, across companies."""
    _gh(config, "prs", workspace)


@gh_app.command("reviews")
def gh_reviews(workspace: str = WS_OPT, config: Path | None = CONFIG_OPT) -> None:
    """Pull requests waiting for your review, across companies."""
    _gh(config, "reviews", workspace)


# ---- jobs (via the running server) ----------------------------------------------------------


@app.command("do")
def do(command: list[str] = typer.Argument(..., help='A dashboard command, e.g. "build WEB-123 in web-app"'),
       follow: bool = typer.Option(False, "--follow", "-f", help="Follow the job's progress"),
       config: Path | None = CONFIG_OPT) -> None:
    """Run a dashboard command (`paddock do help` lists them)."""
    srv = Server(load_settings(config))
    res = srv.call("POST", "/command", json={"text": " ".join(command)})
    typer.echo(res.get("message", ""))
    if follow and res.get("job"):
        _after_follow(srv.follow(res["job"]["id"]), res["job"]["id"])


@app.command()
def build(ref: str = typer.Argument(..., help="Jira key (WEB-123) or GitHub issue (repo#42)"),
          repo: str = typer.Option(None, "--repo", "-r", help="Override the repo (owner/name or name)"),
          base: str = typer.Option(None, "--base", "-b", help="Base branch"),
          message: str = typer.Option("", "--message", "-m", help="Extra instructions for the agent"),
          publish: bool = typer.Option(None, "--publish/--review", help="Open the PR without waiting for approval"),
          follow: bool = typer.Option(False, "--follow", "-f", help="Follow the job's progress"),
          workspace: str = WS_OPT,
          config: Path | None = CONFIG_OPT) -> None:
    """Start a job for a ticket on the running server."""
    s = load_settings(config)
    text = f"build {workspace + ':' if workspace else ''}{ref}" + (f" in {repo}" if repo else "") + (f" on {base}" if base else "")
    text += {True: " --publish", False: " --review", None: ""}[publish]
    if message:
        text += f": {message}"
    srv = Server(s)
    res = srv.call("POST", "/command", json={"text": text})
    typer.echo(res["message"])
    if follow:
        _after_follow(srv.follow(res["job"]["id"]), res["job"]["id"])


@app.command()
def jobs(limit: int = 20, config: Path | None = CONFIG_OPT) -> None:
    """List recent jobs."""
    for j in Server(load_settings(config)).call("GET", f"/jobs?limit={limit}"):
        cost = f"${j['cost_usd']:.2f}" if j["cost_usd"] else ""
        typer.echo(f"{j['id']}  {_status(j['status'])} {j['workspace']:<10} {(j['ref'] or 'task'):<24} {j['title'][:60]:<60} {cost:>7}  {j['pr_url'] or ''}")


@app.command()
def logs(job: str, follow: bool = typer.Option(False, "--follow", "-f"), config: Path | None = CONFIG_OPT) -> None:
    """Show a job's event log."""
    srv = Server(load_settings(config))
    if follow:
        _after_follow(srv.follow(job), job)
        return
    data = srv.call("GET", f"/jobs/{job}")
    for ev in data["events"]:
        out = format_event(ev)
        if out:
            typer.echo(out)
    typer.echo(f"\nstatus: {_status(data['job']['status'])}")


@app.command()
def approve(job: str, config: Path | None = CONFIG_OPT) -> None:
    """Push the job's branch and open its pull request."""
    srv = Server(load_settings(config))
    j = srv.call("POST", f"/jobs/{job}/approve")
    srv.follow(j["id"])


@app.command()
def cancel(job: str, config: Path | None = CONFIG_OPT) -> None:
    """Stop a running job, or discard one awaiting approval."""
    j = Server(load_settings(config)).call("POST", f"/jobs/{job}/cancel")
    typer.echo(f"{j['id']} → {j['status']}")


@app.command()
def retry(job: str, follow: bool = typer.Option(False, "--follow", "-f"), config: Path | None = CONFIG_OPT) -> None:
    """Retry a failed or cancelled job (resumes the agent session when possible)."""
    srv = Server(load_settings(config))
    j = srv.call("POST", f"/jobs/{job}/retry")
    typer.echo(f"{j['id']} → {j['status']}")
    if follow:
        _after_follow(srv.follow(j["id"]), j["id"])


@app.command()
def say(job: str, message: list[str], follow: bool = typer.Option(True, "--follow/--no-follow", "-f"), config: Path | None = CONFIG_OPT) -> None:
    """Send the agent a follow-up instruction in an existing job."""
    srv = Server(load_settings(config))
    j = srv.call("POST", f"/jobs/{job}/message", json={"text": " ".join(message)})
    if follow:
        _after_follow(srv.follow(j["id"]), j["id"])


@app.command()
def steps(config: Path | None = CONFIG_OPT) -> None:
    """List your zrb-style custom steps (from alchemica.toml and alchemica_init.py)."""
    s = load_settings(config)
    if not s.tasks.tasks:
        typer.echo("No custom steps. Add [[tasks]] to alchemica.toml or write an alchemica_init.py next to it.")
    for t in s.tasks.tasks.values():
        what = getattr(t, "cmd", "") or getattr(t, "message", "")
        needs = f" needs {','.join(t.needs)}" if t.needs else ""
        scope = f" [{','.join(t.workspaces or ['*'])}/{','.join(t.repos or ['*'])}]"
        typer.echo(f"{typer.style(t.name, bold=True):<24} {t.hook:<15} {t.kind:<4} on_fail={t.on_fail:<5}{needs}{scope}  {what[:60]}")


@app.command()
def step(job: str, name: str, follow: bool = typer.Option(True, "--follow/--no-follow", "-f"), config: Path | None = CONFIG_OPT) -> None:
    """Run one custom step in a job's worktree (e.g. `paddock step 3f2a e2e`)."""
    srv = Server(load_settings(config))
    j = srv.call("POST", f"/jobs/{job}/steps/{name}")
    if follow:
        _after_follow(srv.follow(j["id"]), j["id"])


# ---- headless -------------------------------------------------------------------------------


@app.command()
def run(target: list[str] = typer.Argument(..., help='A ticket ("WEB-123", "api#42") or a task ("task api: …")'),
        publish: bool = typer.Option(False, "--publish", help="Push and open the PR when done"),
        config: Path | None = CONFIG_OPT) -> None:
    """Run one job in this process and print its progress (no server needed)."""
    from .commands import CommandError, parse
    from .connections import Connections
    from .pipeline import JobManager
    from .store import Store

    s = load_settings(config)
    try:
        cmd = parse(" ".join(target), s)
    except CommandError as e:
        typer.secho(str(e), fg="red")
        raise typer.Exit(2)
    if cmd.action != "build" or not cmd.spec:
        typer.secho("`run` takes a ticket or a task.", fg="red")
        raise typer.Exit(2)
    cmd.spec.auto_publish = publish

    async def go() -> str:
        store = Store(s.db_url)
        conn = Connections(s)
        mgr = JobManager(s, store, conn)
        try:
            job = await mgr.submit(cmd.spec)  # type: ignore[arg-type]
            q = mgr.subscribe(job["id"])
            waiter = asyncio.create_task(mgr.wait(job["id"]))
            while not (waiter.done() and q.empty()):
                try:
                    msg = await asyncio.wait_for(q.get(), 0.5)
                except asyncio.TimeoutError:
                    continue
                if msg["kind"] == "event":
                    out = format_event(msg["event"])
                    if out:
                        typer.echo(out)
            final = store.get_job(job["id"]) or {}
            if final.get("status") == "awaiting_approval":
                typer.secho(f"\nDone. Worktree: {final['worktree']}\nReview it, then publish with `paddock serve` + approve {final['id']}, or rerun with --publish.", fg="yellow")
            return final.get("status", "failed")
        finally:
            await mgr.shutdown()
            await conn.aclose()

    try:
        status = asyncio.run(go())
    except KeyboardInterrupt:
        typer.secho("interrupted", fg="red")
        sys.exit(130)
    raise typer.Exit(1 if status == "failed" else 0)


def main() -> None:
    """The installed command. `paddock serve` and the others arrive here too."""
    app(prog_name=os.environ.get("PADDOCK_COMMAND") or None)


if __name__ == "__main__":
    main()
