"""Several companies, each with its own Jira site and GitHub org, behind one alchemica."""

from __future__ import annotations

from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from alchemica.adf import adf_to_text
from alchemica.config import AgentConfig, RepoRule, Settings, load_settings
from alchemica.models import JobSpec
from alchemica.pipeline import JobManager, PipelineError
from alchemica.server import create_app

from .conftest import ISSUE, FakeGitHub, FakeJira, git, make_issue, make_manager, make_remote, workspace


@pytest.fixture
def group(tmp_path: Path):
    remotes = tmp_path / "remotes"
    make_remote(remotes, "code-alchemica/web-app")
    make_remote(remotes, "acme-logistics/warehouse")
    alchemica = workspace("alchemica", "code-alchemica", remotes, name="Code Alchemica",
                          repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"])])
    acme = workspace("acme", "acme-logistics", remotes, name="Acme Logistics", jira_transition_on_pr="In Review",
                     repos=[RepoRule(repo="acme-logistics/warehouse", projects=["OPS", "WEB"])])
    s = Settings(workspaces=[alchemica, acme], home=tmp_path / "home", server_host="testserver",
                 agent=AgentConfig(backend="dry-run", fix_attempts=1))
    jiras = {
        "alchemica": FakeJira([ISSUE], name="Dev @ Alchemica"),
        "acme": FakeJira([make_issue("OPS-7", "Pallet scanner times out", "OPS")], name="Dev @ Acme"),
    }
    gh = FakeGitHub()
    return s, jiras, gh, remotes


async def test_ticket_is_routed_to_its_company(group) -> None:
    s, jiras, gh, remotes = group
    mgr = make_manager(s, jiras, gh)
    job = await mgr.submit(JobSpec(source="jira", ref="OPS-7"))  # no prefix: found by asking each site
    assert job["workspace"] == "acme"
    await mgr.wait(job["id"])
    j = mgr.store.get_job(job["id"])
    assert j["status"] == "awaiting_approval", j["error"]
    assert j["repo"] == "acme-logistics/warehouse" and "/acme/" in j["worktree"]

    await mgr.approve(job["id"])
    await mgr.wait(job["id"])
    j = mgr.store.get_job(job["id"])
    assert j["status"] == "done", j["error"]
    assert gh.prs[0]["repo"] == "acme-logistics/warehouse" and gh.prs[0]["title"] == "OPS-7: Pallet scanner times out"
    assert j["branch"] in git(remotes / "acme-logistics" / "warehouse.git", "branch", "--list")
    # the comment + transition went to Acme's Jira, not Alchemica's
    assert jiras["acme"].commented == ["OPS-7"] and jiras["alchemica"].commented == []
    assert "pull/7" in adf_to_text(jiras["acme"].comments[0])
    assert jiras["acme"].transitions == ["31"] and jiras["alchemica"].transitions == []


async def test_same_key_in_two_companies_needs_a_prefix(group) -> None:
    s, jiras, gh, _ = group
    jiras["acme"].issues["WEB-1"] = make_issue("WEB-1", "Acme's own WEB-1", "WEB")
    mgr = make_manager(s, jiras, gh)
    with pytest.raises(PipelineError, match="several companies"):
        await mgr.submit(JobSpec(source="jira", ref="WEB-1"))
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1", workspace="acme"))
    await mgr.wait(job["id"])
    assert mgr.store.get_job(job["id"])["title"] == "Acme's own WEB-1"


async def test_project_hints_skip_the_probe(group) -> None:
    s, jiras, gh, _ = group
    s.find_workspace("acme").jira_projects = ["OPS"]
    mgr = make_manager(s, jiras, gh)
    job = await mgr.submit(JobSpec(source="jira", ref="OPS-7"))
    await mgr.wait(job["id"])
    assert job["workspace"] == "acme"
    assert jiras["alchemica"].lookups == []  # never asked the other company's Jira


async def test_unknown_key_and_repo_owner(group) -> None:
    s, jiras, gh, _ = group
    mgr = make_manager(s, jiras, gh)
    with pytest.raises(PipelineError, match="wasn't found in any Jira site"):
        await mgr.submit(JobSpec(source="jira", ref="NOPE-1"))
    job = await mgr.submit(JobSpec(source="adhoc", repo="acme-logistics/warehouse", instructions="Add a README badge"))
    assert job["workspace"] == "acme"
    job2 = await mgr.submit(JobSpec(source="adhoc", repo="web-app", instructions="Fix typo"))  # mapped in one company only
    assert job2["workspace"] == "alchemica" and job2["spec"]["repo"] == "code-alchemica/web-app"
    with pytest.raises(PipelineError, match="No workspace has GitHub org"):
        await mgr.submit(JobSpec(source="adhoc", repo="globex/thing", instructions="x"))
    await mgr.wait(job["id"])
    await mgr.wait(job2["id"])


def test_dashboard_aggregates_companies_and_survives_a_down_site(group) -> None:
    s, jiras, gh, _ = group
    jiras["acme"].fail_search = True
    mgr = make_manager(s, jiras, gh)
    with TestClient(create_app(s, manager=mgr)) as c:
        cfg = c.get("/api/config").json()
        assert [w["id"] for w in cfg["workspaces"]] == ["alchemica", "acme"]
        assert all(w["color"] for w in cfg["workspaces"])

        me = c.get("/api/me").json()["workspaces"]
        assert me["alchemica"]["jira"]["name"] == "Dev @ Alchemica" and me["acme"]["jira"]["name"] == "Dev @ Acme"

        work = c.get("/api/work/jira").json()
        assert [(i["workspace"], i["key"]) for i in work["items"]] == [("alchemica", "WEB-1")]
        assert "503" in work["errors"]["acme"]

        jiras["acme"].fail_search = False
        work = c.get("/api/work/jira?refresh=true").json()
        assert {(i["workspace"], i["key"]) for i in work["items"]} == {("alchemica", "WEB-1"), ("acme", "OPS-7")}
        assert work["errors"] == {}
        only = c.get("/api/work/jira?workspace=acme").json()
        assert [i["key"] for i in only["items"]] == ["OPS-7"]

        res = c.post("/api/command", json={"text": "build acme:OPS-7"}, headers={"X-Alchemica": "1"}).json()
        assert res["job"]["workspace"] == "acme" and "Acme Logistics" in res["message"]
        assert c.post("/api/command", json={"text": "companies"}, headers={"X-Alchemica": "1"}).json()["message"].count("jira:✓") == 2


def test_load_multi_company_config(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    for k in ("JIRA_API_TOKEN", "JIRA_EMAIL", "GITHUB_TOKEN", "GH_TOKEN", "JIRA_BASE_URL", "ALCHEMICA_AGENT_BACKEND"):
        monkeypatch.delenv(k, raising=False)
    monkeypatch.chdir(tmp_path)
    cfg = tmp_path / "alchemica.toml"
    cfg.write_text(
        '[general]\nname = "Alchemica Group"\n'
        '[jira]\ntransition_on_pr = "In Review"\n'
        '[[workspaces]]\nid = "alchemica"\nname = "Code Alchemica"\ngithub_org = "code-alchemica"\n'
        '[workspaces.jira]\nbase_url = "https://code-alchemica.atlassian.net"\nprojects = ["web"]\n'
        '[[workspaces.repos]]\nrepo = "web-app"\nprojects = ["WEB"]\n'
        '[[workspaces]]\nid = "acme-corp"\ngithub_org = "acme"\n'
        '[workspaces.jira]\nbase_url = "https://acme.atlassian.net"\ntransition_on_pr = "Code Review"\ncloud_id = "c-123"\n'
        '[workspaces.github]\napi_url = "https://ghe.acme.test/api/v3"\nweb_url = "https://ghe.acme.test"\n'
    )
    (tmp_path / ".env").write_text(
        "JIRA_EMAIL=me@example.com\nJIRA_API_TOKEN=shared\nGITHUB_TOKEN=gh-shared\n"
        "JIRA_EMAIL_ACME_CORP=me@acme.test\nJIRA_API_TOKEN_ACME_CORP=acme-token\nGITHUB_TOKEN_ACME_CORP=gh-acme\n"
    )
    s = load_settings(cfg)
    a, b = s.workspaces
    assert s.title == "Alchemica Group"
    assert (a.id, a.name, a.org, a.jira_token, a.jira_email, a.github_token) == ("alchemica", "Code Alchemica", "code-alchemica", "shared", "me@example.com", "gh-shared")
    assert a.jira_projects == ["WEB"] and a.repos[0].repo == "code-alchemica/web-app" and a.jira_transition_on_pr == "In Review"
    assert (b.jira_token, b.jira_email, b.github_token) == ("acme-token", "me@acme.test", "gh-acme")
    assert b.jira_transition_on_pr == "Code Review" and b.github_api_url == "https://ghe.acme.test/api/v3"
    assert b.jira_api_base == "https://api.atlassian.com/ex/jira/c-123" and b.jira_base_url == "https://acme.atlassian.net"
    assert a.color != b.color
