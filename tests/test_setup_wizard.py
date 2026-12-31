"""`alchemica setup`: the checks against Jira, GitHub and Anthropic (mocked), what it writes, and
a whole run with typed answers."""

from __future__ import annotations

import stat
from pathlib import Path

import httpx
import pytest
from typer.testing import CliRunner

from alchemica import setup_wizard as w
from alchemica.cli import app
from alchemica.config import load_settings

SITE = "https://code-alchemica.atlassian.net"


def services(req: httpx.Request) -> httpx.Response:
    """Jira Cloud, GitHub and Anthropic, as far as the wizard asks them."""
    url, auth = req.url, req.headers.get("authorization", "")
    if url.host == "code-alchemica.atlassian.net":
        if auth != "Basic " + __import__("base64").b64encode(b"me@alchemica.co:jira-token").decode():
            return httpx.Response(401, json={"errorMessages": ["no"]})
        if url.path == "/rest/api/3/myself":
            return httpx.Response(200, json={"displayName": "Mia"})
        if url.path == "/rest/api/3/project/search":
            return httpx.Response(200, json={"values": [{"key": "WEB", "name": "Website"}, {"key": "API", "name": "API"}], "isLast": True})
    if url.host == "api.github.com":
        if auth != "Bearer gh-token":
            return httpx.Response(401, json={"message": "Bad credentials"})
        if url.path == "/user":
            return httpx.Response(200, json={"login": "mia"})
        if url.path == "/orgs/code-alchemica/repos":
            return httpx.Response(200, json=[{"name": "web-app", "default_branch": "main"}, {"name": "api", "default_branch": "develop"},
                                             {"name": "old", "archived": True}])
        if url.path == "/orgs/nope/repos":
            return httpx.Response(404, json={"message": "Not Found"})
        if url.path == "/repos/code-alchemica/web-app/contents/":
            return httpx.Response(200, json=[{"name": "package.json"}, {"name": "pnpm-lock.yaml"}])
        if url.path == "/repos/code-alchemica/api/contents/":
            return httpx.Response(200, json=[{"name": "pyproject.toml"}, {"name": "uv.lock"}])
    if url.host == "api.anthropic.com" and url.path == "/v1/models":
        return httpx.Response(200 if req.headers.get("x-api-key") == "sk-ant-good" else 401, json={})
    return httpx.Response(404)


@pytest.fixture
def client() -> httpx.Client:
    return httpx.Client(transport=httpx.MockTransport(services))


def test_the_checks(client) -> None:
    assert w.normalize_site("code-alchemica") == SITE and w.normalize_site(f"{SITE}/") == SITE
    with pytest.raises(w.SetupError):
        w.normalize_site("http://jira.example.com")
    assert w.check_jira(client, SITE, "me@alchemica.co", "jira-token") == ("Mia", [{"key": "WEB", "name": "Website"}, {"key": "API", "name": "API"}])
    with pytest.raises(w.SetupError, match="didn't accept"):
        w.check_jira(client, SITE, "me@alchemica.co", "wrong")
    login, repos = w.check_github(client, "gh-token", "code-alchemica")
    assert login == "mia" and [r["name"] for r in repos] == ["web-app", "api"]  # archived ones left out
    with pytest.raises(w.SetupError, match="no organization"):
        w.check_github(client, "gh-token", "nope")
    assert w.suggest_commands(client, "gh-token", "code-alchemica", "web-app") == ("pnpm install --frozen-lockfile", "pnpm test")
    assert w.suggest_commands(client, "gh-token", "code-alchemica", "api") == ("uv sync", "uv run pytest -q")
    w.check_anthropic(client, "sk-ant-good")
    with pytest.raises(w.SetupError):
        w.check_anthropic(client, "sk-ant-bad")


def test_what_it_writes_is_what_alchemica_reads(tmp_path: Path, monkeypatch) -> None:
    a = w.Answers(jira_site=SITE, jira_email="me@alchemica.co", jira_token="jira-token", projects=["WEB", "API"],
                  github_token="gh-token", anthropic_key="sk-ant-good", default_repo="web-app", max_budget_usd=3, monthly_usd=40,
                  rules=[w.Rule("web-app", ["WEB"], "pnpm install", "pnpm test"), w.Rule("api", ["API"], "", 'uv run pytest -q -k "not slow"')])
    toml_path, env_path = w.write_files(a, tmp_path)
    assert stat.S_IMODE(env_path.stat().st_mode) == 0o600
    for name in ("JIRA_EMAIL", "JIRA_API_TOKEN", "GITHUB_TOKEN", "ANTHROPIC_API_KEY"):
        monkeypatch.delenv(name, raising=False)
    monkeypatch.chdir(tmp_path)
    s = load_settings(toml_path)
    ws = s.find_workspace("alchemica")
    assert ws.jira_base_url == SITE and ws.jira_projects == ["WEB", "API"] and ws.org == "code-alchemica"
    assert ws.jira_token == "jira-token" and ws.github_token == "gh-token"
    assert [(r.repo, r.projects, r.test_command) for r in ws.repos] == [
        ("code-alchemica/web-app", ["WEB"], "pnpm test"), ("code-alchemica/api", ["API"], 'uv run pytest -q -k "not slow"')]
    assert ws.default_repo == "code-alchemica/web-app" and s.agent.max_budget_usd == 3 and s.budgets.person_monthly_usd == 40
    assert s.sandbox.mode == "local" and not s.auto_publish


def test_a_whole_run(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.setattr(w, "make_client", lambda: httpx.Client(transport=httpx.MockTransport(services)))
    monkeypatch.setattr(w, "gh_cli_token", lambda: "")
    answers = [
        SITE, "me@alchemica.co", "wrong",        # a bad token first: told so, and asked again
        SITE, "me@alchemica.co", "jira-token",
        "all",                                   # both projects
        "code-alchemica", "gh-token",
        "1", "api",                              # WEB → web-app, API → api
        "", "",                                  # web-app: keep the suggested commands
        "", "",                                  # api: the same
        "", "",                                  # company id and name: the suggestions
        "sk-ant-good", "4", "60",
    ]
    result = CliRunner().invoke(app, ["setup", "--folder", str(tmp_path)], input="\n".join(answers) + "\n")
    assert result.exit_code == 0, result.output
    assert "didn't accept" in result.output and "Signed in to Jira as Mia" in result.output and "jira-token" not in result.output
    toml = (tmp_path / "alchemica.toml").read_text()
    assert 'projects = ["WEB", "API"]' in toml and 'test_command = "pnpm test"' in toml and 'test_command = "uv run pytest -q"' in toml
    assert "max_budget_usd = 4" in toml and "person_monthly_usd = 60" in toml
    env = (tmp_path / ".env").read_text()
    assert "JIRA_API_TOKEN=jira-token" in env and "GITHUB_TOKEN=gh-token" in env and "ANTHROPIC_API_KEY=sk-ant-good" in env
