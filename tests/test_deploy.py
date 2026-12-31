"""Running alchemica as a service: config checks per role, doctor, a clean worker stop,
security headers, and the deploy/ files agreeing with each other."""

from __future__ import annotations

import asyncio
import os
import re
import shutil
import subprocess
from pathlib import Path

import pytest
from fastapi.testclient import TestClient
from typer.testing import CliRunner

from alchemica.agent import DryRunBackend
from alchemica.auth.crypto import Cipher
from alchemica.cli import app as cli_app
from alchemica.config import AtlassianAppConfig, GroupConfig, SandboxConfig, Settings
from alchemica.models import JobSpec
from alchemica.pipeline import WORKER_STOPPED
from alchemica.runtime import settings_problems
from alchemica.server import create_app

from .conftest import make_manager
from .test_access import two_companies  # noqa: F401 - a fixture

DEPLOY = Path(__file__).resolve().parents[1] / "deploy"


def test_every_cli_command_is_registered() -> None:
    names = [c.name or c.callback.__name__ for c in cli_app.registered_commands]
    assert "doctor" in names and "worker" in names and "serve" in names
    assert not [n for n in names if n.startswith(("_", "-"))], names  # a helper must never become a command
    assert CliRunner().invoke(cli_app, ["doctor", "--help"]).exit_code == 0


def _group(**kw) -> Settings:
    return Settings(sandbox=SandboxConfig(mode="docker"), group=GroupConfig(
        enabled=True, public_url="https://alchemica.example", admins=["it@example.com"],
        atlassian=AtlassianAppConfig(client_id="atl", client_secret="atl-secret"), encryption_keys=[Cipher.generate_key()], **kw))


def test_a_worker_needs_fewer_secrets_than_the_web_server() -> None:
    s = _group()
    assert settings_problems(s, "worker") == []
    web = settings_problems(s, "web")
    assert any("ALCHEMICA_OIDC_CLIENT_SECRET" in p for p in web) and any("ALCHEMICA_SECRET_KEY" in p for p in web)
    assert settings_problems(s) == web  # "all" is the strictest


def test_doctor_checks_the_configuration_for_a_role(tmp_path: Path, monkeypatch) -> None:
    cfg = tmp_path / "alchemica.toml"
    cfg.write_text('[group]\nenabled = true\npublic_url = "https://alchemica.example"\nadmins = ["it@example.com"]\n'
                   '[group.oidc]\nissuer = "https://accounts.google.com"\n[group.atlassian]\nclient_id = "atl"\n'
                   '[sandbox]\nmode = "docker"\n[[workspaces]]\nid = "acme"\nname = "Acme"\ngithub_org = "acme"\n')
    for k in ("ALCHEMICA_OIDC_CLIENT_ID", "ALCHEMICA_OIDC_CLIENT_SECRET", "ALCHEMICA_SECRET_KEY"):
        monkeypatch.delenv(k, raising=False)
    monkeypatch.setenv("ALCHEMICA_ATLASSIAN_CLIENT_SECRET", "s")
    monkeypatch.setenv("ALCHEMICA_ENCRYPTION_KEY", Cipher.generate_key())
    runner = CliRunner()
    worker = runner.invoke(cli_app, ["doctor", "--config", str(cfg), "--role", "worker", "--quick"])
    assert worker.exit_code == 0, worker.output
    assert "group settings" in worker.output and "people can connect" in worker.output
    web = runner.invoke(cli_app, ["doctor", "--config", str(cfg), "--role", "web", "--quick"])
    assert web.exit_code == 1 and "ALCHEMICA_OIDC_CLIENT_SECRET" in web.output and "ALCHEMICA_SECRET_KEY" in web.output


async def test_stopping_a_worker_leaves_its_jobs_retryable(two_companies, alice) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    mgr.backend_factory = lambda: DryRunBackend(delay=5)
    job = await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    for _ in range(100):
        if "agent.init" in {e["type"] for e in mgr.store.events(job["id"])}:
            break
        await asyncio.sleep(0.05)
    await mgr.shutdown()  # what SIGTERM does: an upgrade or a restart
    j = mgr.store.get_job(job["id"])
    assert j["status"] == "failed" and j["error"] == WORKER_STOPPED
    mgr2 = make_manager(s, jiras, gh)  # the next worker
    retried = await mgr2.retry(job["id"], by=alice)
    assert retried["status"] in ("queued", "running")
    await mgr2.wait(job["id"])
    assert mgr2.store.get_job(job["id"])["status"] == "awaiting_approval"


def test_security_headers(tmp_path: Path) -> None:
    s = Settings(home=tmp_path, server_host="testserver")
    with TestClient(create_app(s)) as c:
        page = c.get("/")
        csp = page.headers["content-security-policy"]
        assert "script-src 'self'" in csp and "frame-ancestors 'none'" in csp and "unsafe-inline" not in csp
        assert page.headers["x-frame-options"] == "DENY" and page.headers["x-content-type-options"] == "nosniff"
        assert c.get("/api/health").headers["referrer-policy"] == "same-origin"
        assert "content-security-policy" not in c.get("/api/docs").headers  # Swagger UI needs its CDN


def test_the_deploy_files_agree() -> None:
    compose = (DEPLOY / "compose.yaml").read_text()
    env_keys = set(re.findall(r"^#?\s*([A-Z][A-Z0-9_]+)=", (DEPLOY / ".env.example").read_text(), re.M))
    for name, default in re.findall(r"\$\{([A-Z][A-Z0-9_]*)(:-[^}]*|:\?[^}]*)?\}", compose):
        if not default.startswith(":-"):
            assert name in env_keys, f"{name} is required by compose.yaml but missing from .env.example"
    # the worker attaches the proxies by name: the containers must be named that way
    sandbox = SandboxConfig()
    assert f"container_name: {sandbox.llm_proxy_container}" in compose and f"container_name: {sandbox.egress_proxy_container}" in compose
    # only the LLM proxy gets the Anthropic key; the web server never gets the Docker socket
    services = re.split(r"\n  (?=[a-z-]+:\n)", compose.split("\nservices:\n", 1)[1].split("\nnetworks:\n", 1)[0])
    by_name = {block.split(":", 1)[0].strip(): block for block in services}
    assert [n for n, b in by_name.items() if "ANTHROPIC_API_KEY" in b] == ["llm-proxy"]
    assert [n for n, b in by_name.items() if "docker.sock" in b] == ["worker"]
    assert [n for n, b in by_name.items() if "ALCHEMICA_ENCRYPTION_KEY" in b] == ["web", "worker"]
    for script in ("setup.sh", "backup.sh", "restore.sh"):
        assert subprocess.run(["sh", "-n", str(DEPLOY / script)]).returncode == 0, script


@pytest.mark.skipif(shutil.which("docker") is None, reason="needs the docker CLI")
def test_compose_file_is_valid(tmp_path: Path) -> None:
    env = {"PATH": os.environ.get("PATH", "/usr/local/bin:/usr/bin:/bin"), "HOME": os.environ.get("HOME", str(tmp_path)),
           "DOCKER_CONFIG": os.environ.get("DOCKER_CONFIG", str(Path.home() / ".docker")), "ALCHEMICA_DOMAIN": "alchemica.example",
           "ALCHEMICA_DATA": "/srv/alchemica", "POSTGRES_PASSWORD": "pw", "ALCHEMICA_SECRET_KEY": "k" * 48,
           "ALCHEMICA_ENCRYPTION_KEY": "e", "DOCKER_GID": "999", "ANTHROPIC_API_KEY": "sk-ant-x"}
    args = ["docker", "compose", "--project-directory", str(DEPLOY), "-f", str(DEPLOY / "compose.yaml"), "--env-file", "/dev/null", "config"]
    r = subprocess.run(args, env=env, capture_output=True, text=True)
    if "unknown flag" in r.stderr or "is not a docker command" in r.stderr:
        pytest.skip("docker compose v2 isn't installed")
    assert r.returncode == 0, r.stderr
    assert "https://alchemica.example" in r.stdout  # ALCHEMICA_PUBLIC_URL defaults from the domain
    missing = subprocess.run(args, env={k: v for k, v in env.items() if k != "ANTHROPIC_API_KEY"}, capture_output=True, text=True)
    assert missing.returncode != 0 and "ANTHROPIC_API_KEY" in missing.stderr
