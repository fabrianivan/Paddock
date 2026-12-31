"""Jobs in paddock workspaces. The first tests need nothing; the others drive a real paddock daemon
(ALCHEMICA_TEST_AGENT_CTL, or agent-ctl on PATH) and are skipped without one."""

from __future__ import annotations

import asyncio
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any

import pytest

from alchemica import config as config_module
from alchemica.agent import ToolPolicy
from alchemica.config import AgentConfig, RepoRule, SandboxConfig, Settings, load_dotenv
from alchemica.job_pane import Tail, append, clean, render_agent, status_sequence, tool_line, wrap
from alchemica.models import JobSpec
from alchemica.paddock import BLOCKED, PaddockError, PaddockSandbox, pane_name, workspace_name
from alchemica.pipeline import JobManager
from alchemica.sandbox import make_sandbox

from .conftest import FakeGitHub, FakeJira, git, make_manager

CTL = os.environ.get("ALCHEMICA_TEST_AGENT_CTL") or shutil.which("agent-ctl")
needs_paddock = pytest.mark.skipif(not CTL, reason="paddock isn't built (set ALCHEMICA_TEST_AGENT_CTL)")


# ---- without paddock ---------------------------------------------------------------------------


def test_names_fit_paddocks_rules_and_keep_jobs_apart() -> None:
    assert pane_name({"id": "3f2a9c", "source": "jira", "ref": "WEB-12"}) == "web-12-3f2a"
    assert pane_name({"id": "abcdef", "source": "github", "ref": "acme/warehouse#3"}) == "warehouse-3-abcd"
    assert pane_name({"id": "0123ab", "source": "adhoc", "ref": ""}) == "task-0123"
    assert workspace_name({"source": "github", "ref": "acme/warehouse#3"}) == "warehouse#3"
    assert workspace_name({"source": "adhoc", "title": "Add a /health endpoint\x1b[2J to the api"}) == "Add a /health endpoint"
    long = pane_name({"id": "0123ab", "source": "github", "ref": "acme/42-" + "x" * 80 + "#1"})
    assert len(long) <= 32 and long[0].isalpha()


def test_nothing_from_a_ticket_or_the_agent_drives_the_terminal() -> None:
    hostile = "ok\x1b]52;c;ZXZpbA==\x07\x1b[2J\x1b]7501;done\x07\x9b31m\rend\x00"
    assert clean(hostile) == "ok31mend"
    assert status_sequence("blocked", "50%; sure?\x07") == "\x1b]7501;blocked;agent=job;message=50%25%3B sure?\x07"
    shown = render_agent("agent.text", {"text": hostile}, {}) + render_agent("agent.denied", {"reason": hostile}, {})
    assert "\x1b]" not in shown and "\x07" not in shown


def test_tool_calls_read_as_one_line() -> None:
    assert tool_line({"name": "Bash", "command": "npm test\n --watch=false"}) == "$ npm test --watch=false"
    assert tool_line({"name": "Edit", "path": "cart.py"}) == "edit cart.py"
    assert "✓" in render_agent("agent.tool", {"id": "1", "name": "TodoWrite", "todos": [{"content": "a", "status": "completed"}]}, {})


def test_text_wraps_between_words() -> None:
    assert wrap("one two three", 8) == "one two\nthree"
    assert wrap("- a list item that is long\n\n    code  stays", 16) == "- a list item\n  that is long\n\n    code  stays"
    assert wrap("https://example.com/" + "x" * 30, 20) == "https://example.com/" + "x" * 30


def test_half_written_lines_wait_for_their_end(tmp_path: Path) -> None:
    f = tmp_path / "in.jsonl"
    tail = Tail(f)
    assert tail.read() == []
    append(f, {"a": 1})
    with f.open("a") as out:
        out.write('{"b": ')
    assert tail.read() == [{"a": 1}]
    with f.open("a") as out:
        out.write('"ü"}\nnot json\n[1]\n')
    assert tail.read() == [{"b": "ü"}]
    assert Tail(f, at_end=True).read() == []


def test_the_agent_may_not_steer_paddock_or_approve_itself(tmp_path: Path) -> None:
    policy = ToolPolicy(tmp_path, AgentConfig(blocked_commands=[*AgentConfig().blocked_commands, *BLOCKED]))
    for command in ("agent-ctl pane run --pane p2 ls", "paddock approve 3f2a", "cd x && alchemica  say 3f2a hi", "paddock do approve 3f2a"):
        assert not policy.check("Bash", {"command": command})[0], command
    for command in ("pytest alchemica/tests", "git log --grep alchemica"):
        assert policy.check("Bash", {"command": command})[0], command


def test_what_came_from_dotenv_stays_out_of_paddock(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.setattr(config_module, "DOTENV_KEYS", set())
    for key in ("JIRA_API_TOKEN", "GITHUB_TOKEN"):
        monkeypatch.delenv(key, raising=False)
    monkeypatch.setenv("GITHUB_TOKEN", "from-the-shell")
    (tmp_path / ".env").write_text("JIRA_API_TOKEN=secret\nGITHUB_TOKEN=other\n")
    load_dotenv(tmp_path / ".env")
    try:
        env = PaddockSandbox._clean_env()
        assert "JIRA_API_TOKEN" not in env and env["GITHUB_TOKEN"] == "from-the-shell"
    finally:
        os.environ.pop("JIRA_API_TOKEN", None)


def test_modes(settings: Settings) -> None:
    settings.sandbox = SandboxConfig(mode="paddock", agent_ctl="/nowhere/agent-ctl")
    box = make_sandbox(settings, None, lambda: None)  # type: ignore[arg-type,return-value]
    assert isinstance(box, PaddockSandbox)
    with pytest.raises(PaddockError, match="isn't installed"):
        _ = box.ctl
    settings.sandbox = SandboxConfig(mode="padock")
    with pytest.raises(ValueError, match="padock"):
        make_sandbox(settings, None, lambda: None)  # type: ignore[arg-type,return-value]


# ---- with a real paddock -------------------------------------------------------------------------


class Paddock:
    def __init__(self, folder: Path):
        self.env = {"PADDOCK_SOCKET": str(folder / "s"), "PADDOCK_STATE_DIR": str(folder / "state"),
                    "PADDOCK_CONFIG_DIR": str(folder / "config"), "SHELL": "/bin/sh"}

    def call(self, method: str, **params: Any) -> Any:
        out = subprocess.run([str(CTL), "api", "call", method, json.dumps(params)], capture_output=True, text=True, timeout=30)
        assert out.returncode == 0, out.stderr
        return json.loads(out.stdout or "null")

    def agent(self) -> dict[str, Any]:
        agents = self.call("agent.list")["agents"]
        assert len(agents) == 1, agents
        return agents[0]

    async def shows(self, text: str, state: str | None = None) -> None:
        deadline = time.time() + 30
        while time.time() < deadline:
            agent = self.agent()
            seen = self.call("pane.read", pane=agent["pane"], lines=200)["text"]
            if text in seen and state in (None, agent["state"]["state"]):
                return
            await asyncio.sleep(0.1)
        raise AssertionError(f"waited for {text!r} ({state}); {agent['state']}, the pane shows:\n{seen}")

    def type(self, text: str) -> None:
        self.call("pane.send_text", pane=self.agent()["pane"], text=text, enter=True)


@pytest.fixture
def paddock(monkeypatch: pytest.MonkeyPatch):
    folder = Path(tempfile.mkdtemp(prefix="alc-", dir="/tmp"))  # a socket's path must be short
    p = Paddock(folder)
    for key, value in p.env.items():
        monkeypatch.setenv(key, value)
    monkeypatch.delenv("PADDOCK_PANE_ID", raising=False)
    yield p
    subprocess.run([str(CTL), "server", "stop", "--force", "--forget"], capture_output=True, timeout=30)
    shutil.rmtree(folder, ignore_errors=True)


@pytest.fixture
def in_paddock(settings: Settings, paddock: Paddock) -> Settings:
    settings.sandbox = SandboxConfig(mode="paddock", agent_ctl=str(CTL))
    return settings


async def until(manager: JobManager, jid: str, status: str) -> dict[str, Any]:
    deadline = time.time() + 40
    while time.time() < deadline:
        job = manager.store.get_job(jid)
        if job and job["status"] == status and jid not in manager._tasks:
            return job
        await asyncio.sleep(0.05)
    raise AssertionError(f"{status} never came: {job and (job['status'], job['error'])}")


@needs_paddock
async def test_a_ticket_from_start_to_pull_request_in_a_pane(in_paddock: Settings, fakes, remote: Path, paddock: Paddock, monkeypatch) -> None:
    fj, fg = fakes
    monkeypatch.setenv("JIRA_API_TOKEN", "jira-secret")
    monkeypatch.setattr(config_module, "DOTENV_KEYS", {"JIRA_API_TOKEN"})
    in_paddock.workspaces[0].repos[0] = RepoRule(
        repo="code-alchemica/web-app", projects=["WEB"],
        # a repository can't slip its own module into Paddock's process, and no secret is in reach
        setup_command="echo 'raise SystemExit(9)' > json.py; env > env.txt", test_command="echo checked && test -f ALCHEMICA_NOTES.md && rm -f json.py")
    mgr = make_manager(in_paddock, {"alchemica": fj}, fg)
    await mgr.start()
    try:
        job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"))
        jid = job["id"]
        job = await until(mgr, jid, "awaiting_approval")
        await paddock.shows("Ready for your review.", state="blocked")
        assert paddock.agent()["name"] == pane_name(job) and paddock.agent()["running"]
        workspace = paddock.call("workspace.list")["workspaces"][0]
        assert workspace["path"] == job["worktree"] and workspace["branch"] == "alchemica/web-1-add-a-dark-mode-toggle"
        env = (Path(job["worktree"]) / "env.txt").read_text()
        assert "jira-secret" not in env and "PADDOCK" not in env
        types = [e["type"] for e in mgr.store.events(jid)]
        assert types.index("agent.init") < types.index("agent.result") < types.index("checks") < types.index("diff")
        assert job["checks"]["passed"] and "checked" in job["checks"]["tail"]
        assert fg.prs == []

        # what is typed in the pane goes to the agent, several lines as one message
        paddock.type("also add a changelog line\nand a date")
        deadline = time.time() + 20
        while "add a changelog line" not in (Path(job["worktree"]) / "ALCHEMICA_NOTES.md").read_text():
            assert time.time() < deadline
            await asyncio.sleep(0.1)
        await until(mgr, jid, "awaiting_approval")
        said = [e["data"]["text"] for e in mgr.store.events(jid) if e["type"] == "user.message"]
        assert said == ["also add a changelog line\nand a date"]

        paddock.type("/retry")  # refused with the dashboard's own words
        await paddock.shows("Only failed or cancelled jobs can be retried")

        paddock.type("/approve")
        job = await until(mgr, jid, "done")
        await paddock.shows("Pull request: https://github.com/code-alchemica/web-app/pull/7", state="done")
        assert fg.prs[0]["head"] == job["branch"]
        assert job["branch"] in git(remote / "code-alchemica" / "web-app.git", "branch", "--list")
    finally:
        await mgr.shutdown()
    paddock.type("one more thing")
    await paddock.shows("Paddock isn't running, so nothing was sent.")


@needs_paddock
async def test_cancel_retry_and_a_closed_pane(in_paddock: Settings, fakes, paddock: Paddock) -> None:
    fj, fg = fakes
    slow = RepoRule(repo="code-alchemica/web-app", projects=["WEB"], setup_command="echo waiting; sleep 61")
    in_paddock.workspaces[0].repos[0] = slow
    mgr = make_manager(in_paddock, {"alchemica": fj}, fg)
    await mgr.start()

    def sleeping() -> bool:
        return subprocess.run(["pgrep", "-f", "^sleep 61$"], capture_output=True).returncode == 0

    try:
        jid = (await mgr.submit(JobSpec(source="jira", ref="WEB-1")))["id"]
        for how in ("typed", "closed"):
            deadline = time.time() + 30
            while not sleeping():
                assert time.time() < deadline, "the setup command never ran"
                await asyncio.sleep(0.1)
            if how == "typed":
                paddock.type("/cancel")
                await until(mgr, jid, "cancelled")
                await paddock.shows("Cancelled.", state="idle")
                assert not sleeping()
                paddock.type("/retry")
            else:
                paddock.call("pane.close", pane=paddock.agent()["pane"])
                job = await until(mgr, jid, "failed")
                assert "pane was closed" in job["error"]
                deadline = time.time() + 10
                while sleeping():
                    assert time.time() < deadline, "the command outlived its pane"
                    await asyncio.sleep(0.1)
        slow.setup_command = "true"
        await mgr.retry(jid)
        await until(mgr, jid, "awaiting_approval")
        await paddock.shows("Ready for your review.", state="blocked")
    finally:
        await mgr.shutdown()


@needs_paddock
async def test_a_restarted_server_picks_the_panes_up_again(in_paddock: Settings, fakes, paddock: Paddock) -> None:
    fj, fg = fakes
    first = make_manager(in_paddock, {"alchemica": fj}, fg)
    await first.start()
    jid = (await first.submit(JobSpec(source="jira", ref="WEB-1")))["id"]
    await until(first, jid, "awaiting_approval")
    await paddock.shows("Ready for your review.")
    pane = paddock.agent()["pane"]
    await first.shutdown()

    second = make_manager(in_paddock, {"alchemica": fj}, fg)
    await second.start()
    try:
        await asyncio.sleep(0.5)
        paddock.type("/approve")
        await until(second, jid, "done")
        assert paddock.agent()["pane"] == pane and len(fg.prs) == 1
    finally:
        await second.shutdown()


@needs_paddock
def test_doctor(in_paddock: Settings, paddock: Paddock) -> None:
    from alchemica.paddock import problems

    ok, detail = asyncio.run(problems(in_paddock))
    assert ok and "daemon" in detail, detail
    in_paddock.sandbox.agent_ctl = sys.executable  # something, but not paddock
    ok, _ = asyncio.run(problems(in_paddock))
    assert not ok
