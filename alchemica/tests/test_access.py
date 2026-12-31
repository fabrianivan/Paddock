"""Who can see and do what: owners, company admins, group admins, and everyone else."""

from __future__ import annotations

import time
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from alchemica.auth.principal import Principal
from alchemica.config import AgentConfig, RepoRule, Settings
from alchemica.models import JobSpec
from alchemica.pipeline import JobManager, JobNotFound, PermissionDenied, PipelineError
from alchemica.server import create_app, current_principal
from alchemica.tasks import CmdTask

from .conftest import ISSUE, FakeGitHub, FakeJira, make_issue, make_manager, make_remote, workspace

H = {"X-Alchemica": "1"}


@pytest.fixture
def two_companies(tmp_path: Path, database_url: str):
    remotes = tmp_path / "remotes"
    make_remote(remotes, "code-alchemica/web-app")
    make_remote(remotes, "acme-logistics/warehouse")
    s = Settings(
        workspaces=[
            workspace("alchemica", "code-alchemica", remotes, repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"])]),
            workspace("acme", "acme-logistics", remotes, repos=[RepoRule(repo="acme-logistics/warehouse", projects=["OPS"])]),
        ],
        home=tmp_path / "home", database_url=database_url, server_host="testserver",
        agent=AgentConfig(backend="dry-run"),
    )
    s.tasks.add(CmdTask("e2e", cmd="true", hook="manual"))
    jiras = {"alchemica": FakeJira([ISSUE]), "acme": FakeJira([make_issue("OPS-7", "Scanner timeout", "OPS")])}
    gh = FakeGitHub()
    return s, jiras, gh


async def _ready(mgr: JobManager, spec: JobSpec, by: Principal) -> dict:
    job = await mgr.submit(spec, by=by)
    await mgr.wait(job["id"])
    job = mgr.store.get_job(job["id"])
    assert job["status"] == "awaiting_approval", job["error"]
    return job


async def test_owner_admins_and_outsiders(two_companies, alice, bob, acme_admin, group_admin) -> None:
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    job = await _ready(mgr, JobSpec(source="jira", ref="OPS-7", workspace="acme"), alice)
    assert job["owner_id"] == "alice" and job["workspace"] == "acme"

    # Bob isn't in Acme: to him the job doesn't exist
    for attempt in (
        lambda: mgr.approve(job["id"], by=bob),
        lambda: mgr.cancel(job["id"], by=bob),
        lambda: mgr.follow_up(job["id"], "hi", by=bob),
        lambda: mgr.retry(job["id"], by=bob),
        lambda: mgr.run_step(job["id"], "e2e", by=bob),
        lambda: mgr.diff(job["id"], by=bob),
    ):
        with pytest.raises(JobNotFound):
            await attempt()
    with pytest.raises(JobNotFound):
        mgr.get_job_for(job["id"], bob)

    # Acme's admin can see it and stop it, but not push it as Alice
    assert mgr.get_job_for(job["id"], acme_admin)["id"] == job["id"]
    with pytest.raises(PermissionDenied):
        await mgr.approve(job["id"], by=acme_admin)
    with pytest.raises(PermissionDenied):
        await mgr.follow_up(job["id"], "change it", by=acme_admin)

    # A group admin can do anything
    await mgr.approve(job["id"], by=group_admin)
    await mgr.wait(job["id"])
    assert mgr.store.get_job(job["id"])["status"] == "done"

    job2 = await _ready(mgr, JobSpec(source="jira", ref="OPS-7", workspace="acme"), alice)
    assert (await mgr.cancel(job2["id"], by=acme_admin))["status"] == "cancelled"


async def test_you_can_only_start_jobs_in_your_companies(two_companies, bob) -> None:
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    with pytest.raises(PermissionDenied, match="aren't a member of Acme"):
        await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=bob)
    # Without a prefix, Bob's only company is tried; Acme's Jira is never asked about it.
    stray = await mgr.submit(JobSpec(source="jira", ref="OPS-7"), by=bob)
    await mgr.wait(stray["id"])
    stray = mgr.store.get_job(stray["id"])
    assert stray["workspace"] == "alchemica" and stray["status"] == "failed" and "404" in stray["error"]
    assert jiras["acme"].requests == []
    with pytest.raises(PipelineError):
        await mgr.submit(JobSpec(source="adhoc", repo="acme-logistics/warehouse", instructions="x"), by=bob)
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"), by=bob)
    await mgr.wait(job["id"])
    assert job["owner_id"] == "bob" and mgr.store.get_user("bob")["email"] == "bob@alchemica.test"


def test_api_enforces_the_same_rules(two_companies, alice, bob, acme_admin) -> None:
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    app = create_app(s, manager=mgr)
    who = {"p": alice}
    app.dependency_overrides[current_principal] = lambda: who["p"]
    with TestClient(app) as c:
        jid = c.post("/api/command", json={"text": "build acme:OPS-7"}, headers=H).json()["job"]["id"]
        deadline = time.time() + 30
        while c.get(f"/api/jobs/{jid}").json()["job"]["status"] != "awaiting_approval":
            assert time.time() < deadline
            time.sleep(0.1)

        who["p"] = bob
        assert c.get(f"/api/jobs/{jid}").status_code == 404
        assert c.get(f"/api/jobs/{jid}/diff").status_code == 404
        assert c.get(f"/api/jobs/{jid}/stream").status_code == 404
        assert c.get(f"/api/jobs/{jid}/steps").status_code == 404
        for action in ("approve", "cancel", "retry", "steps/e2e"):
            assert c.post(f"/api/jobs/{jid}/{action}", headers=H).status_code == 404, action
        assert c.post(f"/api/jobs/{jid}/message", json={"text": "hi"}, headers=H).status_code == 404
        assert c.post("/api/command", json={"text": f"approve {jid}"}, headers=H).status_code == 404
        assert jid not in {j["id"] for j in c.get("/api/jobs").json()}
        assert set(c.get("/api/me").json()["workspaces"]) == {"alchemica"}
        assert [w["id"] for w in c.get("/api/config").json()["workspaces"]] == ["alchemica"]
        assert {i["workspace"] for i in c.get("/api/work/jira").json()["items"]} == {"alchemica"}
        assert c.get("/api/work/jira?workspace=acme").status_code == 404
        assert c.post("/api/command", json={"text": "build acme:OPS-7"}, headers=H).status_code == 403

        who["p"] = acme_admin
        assert c.get(f"/api/jobs/{jid}").status_code == 200
        assert c.post(f"/api/jobs/{jid}/approve", headers=H).status_code == 403
        assert c.post(f"/api/jobs/{jid}/cancel", headers=H).json()["status"] == "cancelled"

        who["p"] = alice
        me = c.get("/api/me").json()
        assert me["user"]["id"] == "alice" and set(me["workspaces"]) == {"alchemica", "acme"}
        assert jid in {j["id"] for j in c.get("/api/jobs").json()}
