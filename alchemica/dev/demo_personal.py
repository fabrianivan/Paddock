"""Local preview of the alchemica dashboard: three companies, mocked Jira/GitHub, dry-run agent.

The third company's Jira and GitHub are down (every call answers 503), so the dashboard shows how
a failing site looks, and the recorded contract fixtures hold error messages.

For trying the dashboard locally: nothing here talks to real Jira, GitHub, an identity provider
or Claude, and the fake sign-in is for demos only. Its data lives in a temporary folder and is
reset on every start.

    .venv/bin/python dev/demo_personal.py .        # then open http://localhost:21399
"""

import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

import httpx
import uvicorn

PROJECT = Path(sys.argv[1]) if len(sys.argv) > 1 else Path(__file__).resolve().parents[1]
sys.path.insert(0, str(PROJECT))

from alchemica.agent import DryRunBackend  # noqa: E402
from alchemica.config import AgentConfig, RepoRule, Settings, Workspace  # noqa: E402
from alchemica.connections import Connections  # noqa: E402
from alchemica.pipeline import JobManager  # noqa: E402
from alchemica.server import create_app  # noqa: E402
from alchemica.store import Store  # noqa: E402
from alchemica.tasks import CmdTask, LLMTask, TaskRegistry  # noqa: E402

ROOT = Path(tempfile.gettempdir()) / "alchemica-demo-personal"
shutil.rmtree(ROOT, ignore_errors=True)
REMOTES = ROOT / "remotes"


def git(cwd, *a):
    subprocess.run(["git", *a], cwd=cwd, check=True, capture_output=True)


for repo in ("code-alchemica/web-app", "code-alchemica/api", "acme-logistics/warehouse"):
    bare = REMOTES / f"{repo}.git"
    bare.mkdir(parents=True)
    git(bare, "init", "--bare", "-b", "main")
    seed = ROOT / "seeds" / repo
    seed.mkdir(parents=True)
    git(seed, "init", "-b", "main")
    (seed / "README.md").write_text(f"# {repo}\n")
    git(seed, "add", ".")
    git(seed, "-c", "user.name=demo", "-c", "user.email=demo@example.com", "commit", "-m", "init")
    git(seed, "push", str(bare), "main")


def issue(key, summary, status, prio, project):
    return {"key": key, "fields": {"summary": summary, "status": {"name": status}, "issuetype": {"name": "Story"},
            "priority": {"name": prio}, "project": {"key": project}, "labels": [], "components": [],
            "updated": "2026-11-14T08:00:00.000+0000",
            "description": {"type": "doc", "version": 1, "content": [{"type": "paragraph", "content": [{"type": "text", "text": "As a user I want this."}]}]},
            "comment": {"comments": []}}}


SITES = {
    "alchemica": ("Sam Demo", [issue("WEB-142", "Add a dark mode toggle to the header", "To Do", "High", "WEB"),
                              issue("API-87", "Expose /health and /ready endpoints", "To Do", "Medium", "API")]),
    "acme": ("Sam Demo (Acme)", [issue("OPS-7", "Pallet scanner times out on slow Wi-Fi", "In Progress", "Highest", "OPS"),
                                issue("WMS-31", "Show bin location on pick list", "To Do", "Medium", "WMS"),
                                issue("WMS-29", "Export daily stock report as CSV", "To Do", "Low", "WMS")]),
}


def down(req):
    return httpx.Response(503, text="site down")


def jira_handler_for(ws_id):
    if ws_id == "globex":
        return down
    name, issues = SITES[ws_id]

    def handler(req):
        p = req.url.path
        if p.endswith("/myself"):
            return httpx.Response(200, json={"displayName": name, "accountId": "1"})
        if p.endswith("/search/jql"):
            return httpx.Response(200, json={"issues": issues})
        for i in issues:
            if p.endswith(f"/issue/{i['key']}"):
                return httpx.Response(200, json=i)
        if p.endswith("/comment"):
            return httpx.Response(201, json={})
        if p.endswith("/transitions"):
            return httpx.Response(200, json={"transitions": []})
        return httpx.Response(404, json={})

    return handler


def gh_handler_for(ws_id):
    if ws_id == "globex":
        return down
    org = {"alchemica": "code-alchemica", "acme": "acme-logistics"}[ws_id]

    def handler(req):
        p, q = req.url.path, req.url.params.get("q", "")
        if p == "/user":
            return httpx.Response(200, json={"login": "sam-demo"})
        if p == "/search/issues":
            if "is:issue" in q:
                items = [{"number": 31, "title": "Rate-limit the login endpoint", "html_url": f"https://github.com/{org}/api/issues/31",
                          "repository_url": f"https://api.github.com/repos/{org}/api", "state": "open", "body": "", "labels": [], "updated_at": "2026-11-13T09:00:00Z"}] if ws_id == "alchemica" else []
                return httpx.Response(200, json={"items": items})
            if "review-requested" in q:
                items = [{"number": 12, "title": "WMS-20: Batch picking", "html_url": f"https://github.com/{org}/warehouse/pull/12",
                          "repository_url": f"https://api.github.com/repos/{org}/warehouse", "draft": False, "user": {"login": "dimas"}, "updated_at": "2026-11-14T01:00:00Z"}] if ws_id == "acme" else []
                return httpx.Response(200, json={"items": items})
            repo = "web-app" if ws_id == "alchemica" else "warehouse"
            return httpx.Response(200, json={"items": [{"number": 58, "title": "Infinite scroll for the orders table" if ws_id == "alchemica" else "OPS-3: Retry scanner uploads",
                "html_url": f"https://github.com/{org}/{repo}/pull/58", "repository_url": f"https://api.github.com/repos/{org}/{repo}",
                "draft": False, "user": {"login": "sam-demo"}, "updated_at": "2026-11-14T03:00:00Z"}]})
        if "/pulls/" in p and p.count("/") == 5:
            return httpx.Response(200, json={"head": {"ref": "x", "sha": "sha-" + ws_id}})
        if "/check-runs" in p:
            fail = "acme" in p
            return httpx.Response(200, json={"check_runs": [{"name": "test", "status": "completed", "conclusion": "failure" if fail else "success"}]})
        if p.endswith("/pulls") and req.method == "GET":
            return httpx.Response(200, json=[])
        if p.endswith("/pulls"):
            return httpx.Response(201, json={"html_url": f"https://github.com/{org}/x/pull/60", "number": 60, "draft": True})
        if p.startswith("/repos/"):
            return httpx.Response(200, json={"default_branch": "main"})
        return httpx.Response(404, json={})

    return handler


common = dict(jira_email="x", jira_token="x", github_token="x", git_base_url=f"file://{REMOTES}")
s = Settings(
    title="Alchemica Group",
    workspaces=[
        Workspace(id="alchemica", name="Code Alchemica", org="code-alchemica", jira_base_url="https://code-alchemica.atlassian.net",
                  repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"], test_command="test -f ALCHEMICA_NOTES.md"),
                         RepoRule(repo="code-alchemica/api", projects=["API"])], **common),
        Workspace(id="acme", name="Acme Logistics", org="acme-logistics", jira_base_url="https://acme-logistics.atlassian.net",
                  repos=[RepoRule(repo="acme-logistics/warehouse", projects=["OPS", "WMS"])], **common),
        Workspace(id="globex", name="Globex Retail", org="globex-retail", jira_base_url="https://globex-retail.atlassian.net", **common),
    ],
    home=ROOT / "home", git_author_name="alchemica demo", git_author_email="demo@example.com",
    agent=AgentConfig(backend="dry-run"),
)
lint = CmdTask("lint", cmd="test -f ALCHEMICA_NOTES.md")
changelog = LLMTask("changelog", message="Add a CHANGELOG entry for {key}: {title}")
audit = CmdTask("audit", cmd="exit 2", on_fail="warn", workspaces=["acme"])
e2e = CmdTask("e2e", cmd="echo running e2e for $ALCHEMICA_KEY && sleep 1 && echo 12 passed", hook="manual")
lint >> changelog
s.tasks = TaskRegistry()
s.tasks.add(lint, changelog, audit, e2e)

conn = Connections(s, jira_transport=lambda ws: httpx.MockTransport(jira_handler_for(ws.id)),
                   gh_transport=lambda ws: httpx.MockTransport(gh_handler_for(ws.id)))
mgr = JobManager(s, Store(s.db_path), conn, backend_factory=lambda: DryRunBackend(delay=0.6))
uvicorn.run(create_app(s, manager=mgr), host="127.0.0.1", port=21399, log_level="warning")
