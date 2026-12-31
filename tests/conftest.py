from __future__ import annotations

import json
import os
import subprocess
import uuid
from pathlib import Path
from typing import Any

import httpx
import pytest
import sqlalchemy as sa

from alchemica.agent import DryRunBackend
from alchemica.auth.principal import Principal
from alchemica.config import AgentConfig, RepoRule, Settings, Workspace
from alchemica.connections import ConnectionFactory
from alchemica.pipeline import JobManager
from alchemica.store import Store

ISSUE = {
    "key": "WEB-1",
    "fields": {
        "summary": "Add a dark mode toggle",
        "status": {"name": "To Do"},
        "issuetype": {"name": "Story"},
        "priority": {"name": "High"},
        "project": {"key": "WEB"},
        "labels": ["frontend"],
        "components": [],
        "updated": "2026-11-14T08:00:00.000+0000",
        "description": {
            "type": "doc",
            "version": 1,
            "content": [
                {"type": "paragraph", "content": [{"type": "text", "text": "Users want a "}, {"type": "text", "text": "dark mode", "marks": [{"type": "strong"}]}, {"type": "text", "text": "."}]},
                {"type": "bulletList", "content": [
                    {"type": "listItem", "content": [{"type": "paragraph", "content": [{"type": "text", "text": "toggle in the header"}]}]},
                    {"type": "listItem", "content": [{"type": "paragraph", "content": [{"type": "text", "text": "remember the choice"}]}]},
                ]},
            ],
        },
        "comment": {"comments": [{"author": {"displayName": "PM"}, "body": {"type": "doc", "version": 1, "content": [{"type": "paragraph", "content": [{"type": "text", "text": "Use the system default first."}]}]}, "created": "2026-11-13T10:00:00.000+0000"}]},
    },
}


def make_issue(key: str, summary: str, project: str) -> dict[str, Any]:
    issue = json.loads(json.dumps(ISSUE))
    issue["key"] = key
    issue["fields"]["summary"] = summary
    issue["fields"]["project"] = {"key": project}
    return issue


class FakeJira:
    """One fake Jira site holding `issues` (default: WEB-1)."""

    def __init__(self, issues: list[dict[str, Any]] | None = None, name: str = "Dev Eloper") -> None:
        self.issues = {i["key"]: i for i in (issues if issues is not None else [ISSUE])}
        self.name = name
        self.comments: list[Any] = []
        self.commented: list[str] = []
        self.transitions: list[str] = []
        self.lookups: list[str] = []
        self.requests: list[tuple[str, str, str | None]] = []
        self.fail_search = False

    def handler(self, req: httpx.Request) -> httpx.Response:
        p = req.url.path
        self.requests.append((req.method, p, req.headers.get("authorization")))
        if p.endswith("/myself"):
            return httpx.Response(200, json={"displayName": self.name, "accountId": "abc"})
        if p.endswith("/search/jql"):
            if self.fail_search:
                return httpx.Response(503, text="site down")
            return httpx.Response(200, json={"issues": list(self.issues.values())})
        parts = p.split("/")
        if "issue" in parts:
            key = parts[parts.index("issue") + 1]
            if key not in self.issues:
                return httpx.Response(404, json={"errorMessages": ["Issue does not exist"]})
            if p.endswith(f"/issue/{key}"):
                self.lookups.append(key)
                return httpx.Response(200, json=self.issues[key])
        if p.endswith("/comment"):
            self.commented.append(parts[parts.index("issue") + 1])
            self.comments.append(json.loads(req.content)["body"])
            return httpx.Response(201, json={})
        if p.endswith("/transitions") and req.method == "GET":
            return httpx.Response(200, json={"transitions": [{"id": "21", "name": "Start", "to": {"name": "In Progress"}}, {"id": "31", "name": "Review", "to": {"name": "In Review"}}]})
        if p.endswith("/transitions"):
            self.transitions.append(json.loads(req.content)["transition"]["id"])
            return httpx.Response(204)
        return httpx.Response(404, json={"errorMessages": [p]})


class FakeGitHub:
    def __init__(self) -> None:
        self.prs: list[dict[str, Any]] = []
        self.requests: list[tuple[str, str, str | None]] = []

    def handler(self, req: httpx.Request) -> httpx.Response:
        p = req.url.path
        self.requests.append((req.method, p, req.headers.get("authorization")))
        if p == "/user":
            return httpx.Response(200, json={"login": "dev", "name": "Dev"})
        if p.startswith("/repos/") and p.endswith("/pulls") and req.method == "GET":
            return httpx.Response(200, json=[])
        if p.startswith("/repos/") and p.endswith("/pulls"):
            body = json.loads(req.content)
            repo = p.removeprefix("/repos/").removesuffix("/pulls")
            self.prs.append(body | {"repo": repo})
            return httpx.Response(201, json={"html_url": f"https://github.com/{repo}/pull/7", "number": 7, "draft": body["draft"]})
        if p.startswith("/repos/") and p.count("/") == 3:
            return httpx.Response(200, json={"default_branch": "main"})
        if p == "/search/issues":
            return httpx.Response(200, json={"items": []})
        parts = p.split("/")  # /repos/<owner>/<repo>/issues/<n>[/comments]
        if p.startswith("/repos/") and len(parts) >= 6 and parts[4] == "issues" and parts[5].isdigit():
            repo, n = f"{parts[2]}/{parts[3]}", int(parts[5])
            if len(parts) == 7 and parts[6] == "comments":
                return httpx.Response(200, json=[])
            return httpx.Response(200, json={"number": n, "title": f"Issue {n}", "html_url": f"https://github.com/{repo}/issues/{n}",
                                             "repository_url": f"https://api.github.com/repos/{repo}",
                                             "state": "open", "body": "Please do the thing.", "labels": [{"name": "alchemica"}]})
        return httpx.Response(404, json={"message": p})


def git(cwd: Path, *args: str) -> str:
    return subprocess.run(["git", *args], cwd=cwd, check=True, capture_output=True, text=True).stdout


@pytest.fixture(autouse=True)
def git_identity(monkeypatch: pytest.MonkeyPatch) -> None:
    for k, v in {
        "GIT_AUTHOR_NAME": "Test", "GIT_AUTHOR_EMAIL": "test@example.com",
        "GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.com",
        "GIT_CONFIG_GLOBAL": "/dev/null",
    }.items():
        monkeypatch.setenv(k, v)


def make_remote(remotes: Path, repo: str) -> Path:
    """A bare 'GitHub' repo with one commit on main."""
    bare = remotes / f"{repo}.git"
    bare.mkdir(parents=True)
    git(bare, "init", "--bare", "-b", "main")
    seed = remotes.parent / "seeds" / repo
    seed.mkdir(parents=True)
    git(seed, "init", "-b", "main")
    (seed / "README.md").write_text(f"# {repo}\n")
    git(seed, "add", ".")
    git(seed, "commit", "-m", "init")
    git(seed, "push", str(bare), "main")
    return bare


@pytest.fixture
def remote(tmp_path: Path) -> Path:
    remotes = tmp_path / "remotes"
    make_remote(remotes, "code-alchemica/web-app")
    return remotes


def workspace(wid: str, org: str, remote: Path, **kw: Any) -> Workspace:
    return Workspace(
        id=wid, name=kw.pop("name", wid.title()), org=org,
        jira_base_url=f"https://{wid}.atlassian.test", jira_email="dev@example.com", jira_token="t",
        github_token="g", git_base_url=f"file://{remote}", **kw,
    )


@pytest.fixture
def settings(tmp_path: Path, remote: Path) -> Settings:
    ws = workspace(
        "alchemica", "code-alchemica", remote, name="Code Alchemica",
        repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"])], jira_transition_on_pr="In Review",
    )
    return Settings(workspaces=[ws], home=tmp_path / "home", server_host="testserver", agent=AgentConfig(backend="dry-run", fix_attempts=1))


@pytest.fixture
def fakes() -> tuple[FakeJira, FakeGitHub]:
    return FakeJira(), FakeGitHub()


def make_manager(settings: Settings, jiras: dict[str, FakeJira], gh: FakeGitHub, credentials: Any = None) -> JobManager:
    factory = ConnectionFactory(
        settings,
        credentials,
        jira_transport=lambda ws: httpx.MockTransport(jiras[ws.id].handler),
        gh_transport=lambda ws: httpx.MockTransport(gh.handler),
    )
    return JobManager(settings, Store(settings.db_url), factory, backend_factory=lambda: DryRunBackend(delay=0))


@pytest.fixture
def manager(settings: Settings, fakes: tuple[FakeJira, FakeGitHub]) -> JobManager:
    fj, fg = fakes
    return make_manager(settings, {"alchemica": fj}, fg)


# ---- databases ------------------------------------------------------------------------------

PG_URL = os.environ.get("ALCHEMICA_TEST_DATABASE_URL")


@pytest.fixture(params=["sqlite", "postgres"])
def database_url(request: pytest.FixtureRequest, tmp_path: Path):
    """A fresh, empty database: always SQLite; Postgres too when ALCHEMICA_TEST_DATABASE_URL is set."""
    if request.param == "sqlite":
        yield str(tmp_path / "alchemica-test.db")
        return
    if not PG_URL:
        pytest.skip("set ALCHEMICA_TEST_DATABASE_URL to also run against Postgres")
    admin = sa.create_engine(PG_URL, isolation_level="AUTOCOMMIT")
    name = f"alchemica_test_{uuid.uuid4().hex[:10]}"
    with admin.connect() as c:
        c.execute(sa.text(f'CREATE DATABASE "{name}"'))
    yield sa.make_url(PG_URL).set(database=name).render_as_string(hide_password=False)
    with admin.connect() as c:
        c.execute(sa.text(f'DROP DATABASE IF EXISTS "{name}" WITH (FORCE)'))
    admin.dispose()


# ---- people ---------------------------------------------------------------------------------

@pytest.fixture
def alice() -> Principal:
    return Principal("alice", "alice@alchemica.test", "Alice", memberships={"alchemica": "member", "acme": "member"})


@pytest.fixture
def bob() -> Principal:
    return Principal("bob", "bob@alchemica.test", "Bob", memberships={"alchemica": "member"})


@pytest.fixture
def acme_admin() -> Principal:
    return Principal("carol", "carol@acme.test", "Carol", memberships={"acme": "admin"})


@pytest.fixture
def group_admin() -> Principal:
    return Principal("gina", "gina@alchemica.test", "Gina", is_group_admin=True)


@pytest.fixture(autouse=True)
def web_app(tmp_path_factory, monkeypatch):
    """The built web app (web/ -> alchemica/static/app), stood in by its two pages."""
    import alchemica.server as server

    built = tmp_path_factory.getbasetemp() / "web-app"
    if not (built / "index.html").exists():
        built.mkdir(exist_ok=True)
        (built / "index.html").write_text('<!doctype html><div id="root"></div><script type="module" src="/static/app/assets/app.js"></script>')
        root = Path(__file__).resolve().parents[1]
        (built / "login.html").write_text((root / "web" / "login.html").read_text())
        (built / "handoff.html").write_text((root / "web" / "handoff.html").read_text())
    monkeypatch.setattr(server, "APP_DIR", built)
    return built
