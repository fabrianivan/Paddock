"""Tokens come from providers, per user and company; a job always uses its owner's."""

from __future__ import annotations

import base64
from pathlib import Path

import httpx
import pytest

from alchemica import gitops
from alchemica.config import AgentConfig, RepoRule, Settings, Workspace
from alchemica.credentials import JiraAuth, static_token
from alchemica.github import GitHubClient
from alchemica.gitops import Git
from alchemica.jira import JiraClient
from alchemica.models import JobSpec

from .conftest import FakeGitHub, FakeJira, ISSUE, make_manager, make_remote, workspace


class Provider:
    """Hands out `old` until asked to refresh, then `new`; records each call."""

    def __init__(self) -> None:
        self.calls: list[bool] = []

    async def __call__(self, force_refresh: bool = False) -> str:
        self.calls.append(force_refresh)
        return "new" if force_refresh else "old"


def _ws() -> Workspace:
    return Workspace(id="acme", org="acme-logistics", jira_base_url="https://acme.atlassian.test", jira_token="x")


async def test_jira_bearer_basic_and_refresh_on_401() -> None:
    seen: list[str] = []

    def handler(req: httpx.Request) -> httpx.Response:
        auth = req.headers["authorization"]
        seen.append(auth)
        if auth == "Bearer old":
            return httpx.Response(401, json={"message": "expired"})
        return httpx.Response(200, json={"displayName": "Alice", "accountId": "a"})

    provider = Provider()
    client = JiraClient(_ws(), auth=JiraAuth(provider, cloud_id="c-1"), transport=httpx.MockTransport(handler))
    assert (await client.myself())["name"] == "Alice"
    assert seen == ["Bearer old", "Bearer new"] and provider.calls == [False, True]  # exactly one refresh + retry
    assert str(client.http.base_url).startswith("https://api.atlassian.com/ex/jira/c-1")

    basic = JiraClient(_ws(), auth=JiraAuth(static_token("tok"), email="me@acme.test"),
                       transport=httpx.MockTransport(lambda r: (seen.append(r.headers["authorization"]), httpx.Response(200, json={}))[1]))
    await basic.myself()
    assert seen[-1] == "Basic " + base64.b64encode(b"me@acme.test:tok").decode()


async def test_static_token_401_is_not_retried() -> None:
    calls: list[int] = []

    def handler(req: httpx.Request) -> httpx.Response:
        calls.append(1)
        return httpx.Response(401, json={})

    client = GitHubClient(_ws(), token=static_token("dead"), transport=httpx.MockTransport(handler))
    with pytest.raises(Exception, match="401"):
        await client.viewer()
    assert len(calls) == 1


async def test_github_asks_provider_per_request() -> None:
    provider = Provider()
    client = GitHubClient(_ws(), token=provider, transport=httpx.MockTransport(lambda r: httpx.Response(200, json={"login": "alice"})))
    await client.viewer()
    await client.viewer()
    assert provider.calls == [False, False]


async def test_git_uses_the_given_token_and_redacts_it(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> None:
    calls: list[tuple[list[str], list[str] | None]] = []

    async def fake_run(cmd, cwd, log=None, env=None, check=True, timeout=None, redact=None):  # noqa: ANN001
        calls.append((cmd, redact))
        return 0, ""

    monkeypatch.setattr(gitops, "run", fake_run)
    git = Git(Settings(home=tmp_path))
    ws = Workspace(id="acme", org="acme-logistics")
    await git.push(ws, tmp_path, "alchemica/ops-7", token="s3cret")
    cmd, redact = calls[-1]
    header = next(a for a in cmd if "extraheader" in a)
    assert base64.b64encode(b"x-access-token:s3cret").decode() in header and redact == ["s3cret"]
    assert "s3cret" not in " ".join(cmd)  # only ever inside the base64 header

    await git.push(ws, tmp_path, "b", token=None)  # no token (ssh / credential helper): no header
    assert not any("extraheader" in a for a in calls[-1][0])


class PerUserCredentials:
    """Each person has their own tokens: jira-<user> / gh-<user>."""

    def __init__(self) -> None:
        self.asked: list[tuple[str, str, str]] = []

    def jira(self, user_id: str, ws: Workspace) -> JiraAuth:
        self.asked.append(("jira", user_id, ws.id))
        return JiraAuth(static_token(f"jira-{user_id}"))

    def github(self, user_id: str, ws: Workspace):
        self.asked.append(("github", user_id, ws.id))
        return static_token(f"gh-{user_id}")


async def test_a_job_always_acts_as_its_owner(tmp_path: Path, alice, group_admin) -> None:
    remotes = tmp_path / "remotes"
    make_remote(remotes, "code-alchemica/web-app")
    s = Settings(
        workspaces=[workspace("alchemica", "code-alchemica", remotes, repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"])],
                              jira_transition_on_pr="In Review")],
        home=tmp_path / "home", agent=AgentConfig(backend="dry-run"),
    )
    fj, fg = FakeJira([ISSUE]), FakeGitHub()
    mgr = make_manager(s, {"alchemica": fj}, fg, credentials=PerUserCredentials())

    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"), by=alice)
    await mgr.wait(job["id"])
    await mgr.approve(job["id"], by=group_admin)  # someone else presses Approve…
    await mgr.wait(job["id"])
    assert mgr.store.get_job(job["id"])["status"] == "done"

    # …but every Jira and GitHub call was made with Alice's tokens
    assert {a for _, _, a in fj.requests} == {"Bearer jira-alice"}
    assert {a for _, _, a in fg.requests} == {"Bearer gh-alice"}
    assert any(m == "POST" and p.endswith("/comment") for m, p, _ in fj.requests)
    assert any(m == "POST" and p.endswith("/pulls") for m, p, _ in fg.requests)
