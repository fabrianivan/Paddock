"""PaddockSandbox: every job runs in its own paddock workspace, where you can watch and answer it.

paddock (../README.md) is a daemon that owns terminals. With `[sandbox] mode = "paddock"` a job gets a
workspace on its git worktree: one pane runs the agent, the checks and the steps (job_pane.py),
with a shell in the worktree below it. The sidebar shows which jobs are working and which wait for you, and what
you type in the pane (/approve, /diff, a follow-up) goes through the same rules as the dashboard.

Like "local", this is for one person's own machine: jobs run as you, in their own worktrees, with
the tool policy of agent.py. Only Claude's key reaches the pane, never Jira's or GitHub's.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import re
import shlex
import shutil
import sys
import time
from collections.abc import AsyncGenerator, AsyncIterator, Callable
from contextlib import aclosing
from dataclasses import asdict
from pathlib import Path
from typing import Any

from . import config as config_module
from .agent import AgentContext, AgentOutcome
from .config import Settings
from .gitops import run
from .job_pane import CLOSED, KIND, Tail, append, is_held, lock, one_line

log = logging.getLogger("alchemica.paddock")

# On top of [agent] blocked_commands: the agent may not steer paddock or approve its own work.
BLOCKED = [r"\bagent-ctl\b", r"\b(alchemica|paddock)\s+(approve|say|step|run|build|do)\b"]
# What Claude needs. Everything else in the server's environment stays here.
AGENT_ENV = ("ANTHROPIC_", "CLAUDE_", "AWS_", "GOOGLE_APPLICATION_CREDENTIALS", "CLOUD_ML_REGION")
SHOWN = {"status", "error", "checks", "step", "diff", "pr", "user.message"}
SHOWN_LOGS = {"git", "jira", "github"}
START_TIMEOUT = 20.0
POLL = 0.1


class PaddockError(RuntimeError):
    pass


def find_agent_ctl(name: str = "agent-ctl") -> str | None:
    """paddock's command line: on PATH, or where its installer puts it."""
    found = shutil.which(name)
    if found:
        return found
    guess = Path.home() / ".cargo" / "bin" / "agent-ctl"
    return str(guess) if name == "agent-ctl" and os.access(guess, os.X_OK) else None


def pane_name(job: dict[str, Any]) -> str:
    """A paddock agent name: a lowercase letter, then up to 31 of a-z 0-9 _ -. The job's id keeps
    two jobs for the same ticket apart."""
    ref = job["ref"] if job.get("source") != "adhoc" else ""
    slug = re.sub(r"[^a-z0-9]+", "-", (ref or "task").lower().rsplit("/", 1)[-1]).strip("-")[:22].strip("-") or "job"
    slug = slug if slug[0].isalpha() else f"job-{slug}"
    return f"{slug}-{job['id'][:4].lower()}"


def workspace_name(job: dict[str, Any]) -> str:
    """What the sidebar calls the job: its ticket, or the first words of a task."""
    if job.get("source") != "adhoc":
        return str(job["ref"]).rsplit("/", 1)[-1]
    words = one_line(job.get("title"), 60).split()
    return " ".join(words[:4]) or "task"


class PaddockSandbox:
    isolated_checkout = False
    metered = False  # cost comes from the agent's own report

    def __init__(self, settings: Settings):
        if os.name != "posix":
            raise PaddockError('[sandbox] mode = "paddock" needs macOS or Linux.')
        self.s = settings
        self.root = settings.home / "panes"
        self._tails: dict[str, Tail] = {}  # one reader per job, shared by runs and what is typed
        self._runs: dict[str, asyncio.Queue[dict[str, Any]]] = {}
        self._typed: asyncio.Queue[tuple[str, str, str]] = asyncio.Queue()
        self._n = int(time.time() * 1000)  # request numbers never repeat across restarts
        self._server: int | None = None

    # ---- paddock ---------------------------------------------------------------------------
    @property
    def ctl(self) -> str:
        found = find_agent_ctl(self.s.sandbox.agent_ctl)
        if not found:
            raise PaddockError("Paddock's terminal isn't installed: run ./install.sh in its folder, or set [sandbox] agent_ctl to where agent-ctl is. "
                               'mode = "local" runs jobs without it.')
        return found

    @staticmethod
    def _clean_env() -> dict[str, str]:
        """If this starts paddock's daemon, every pane inherits it: leave .env's secrets out."""
        return {k: v for k, v in os.environ.items() if k not in config_module.DOTENV_KEYS and not k.startswith("PADDOCK_PANE")}

    async def call(self, method: str, **params: Any) -> dict[str, Any]:
        cmd = [self.ctl, "api", "call", method, json.dumps(params)]
        proc = await asyncio.create_subprocess_exec(*cmd, env=self._clean_env(), stdin=asyncio.subprocess.DEVNULL,
                                                    stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE)
        try:
            out, err = await asyncio.wait_for(proc.communicate(), 20)
        except asyncio.TimeoutError:
            proc.kill()
            raise PaddockError(f"paddock didn't answer {method} within 20 seconds.") from None
        if proc.returncode != 0:
            raise PaddockError(f"paddock refused {method}: {err.decode(errors='replace').strip()[-400:]}")
        return json.loads(out or b"null") or {}

    # ---- a job's pane ------------------------------------------------------------------------
    def folder(self, jid: str) -> Path:
        return self.root / jid

    def alive(self, jid: str) -> bool:
        return is_held(self.folder(jid) / "pane.lock")

    async def open(self, job: dict[str, Any], owner: dict[str, Any] | None) -> None:
        jid = job["id"]
        if self.alive(jid):
            self._tail(jid)
            return
        folder = self.folder(jid)
        old: dict[str, Any] = {}
        if (folder / "job.json").exists():
            old = json.loads((folder / "job.json").read_text())
        self.root.mkdir(parents=True, exist_ok=True)
        os.chmod(self.root, 0o700)
        folder.mkdir(mode=0o700, exist_ok=True)
        for name in ("in.jsonl", "out.jsonl"):
            (folder / name).unlink(missing_ok=True)
            (folder / name).touch(mode=0o600)
        self._tails.pop(jid, None)

        name = pane_name(job)
        ws, pane = await self._workspace(job, old)
        info = {
            "id": jid, "name": name, "label": workspace_name(job), "ref": job["ref"] if job.get("source") != "adhoc" else f"task {jid[:6]}",
            "title": job.get("title") or "", "url": job.get("url") or "", "repo": job.get("repo") or "", "branch": job.get("branch") or "",
            "base": job.get("base_branch") or "main", "worktree": job["worktree"], "workspace_id": ws, "pane_id": pane,
            "agent_ctl": self.ctl, "socket": (await self.call("server.info")).get("socket", ""), "pr": job.get("pr_url") or "",
        }
        (folder / "job.json").write_text(json.dumps(info))
        os.chmod(folder / "job.json", 0o600)
        command = shlex.join([sys.executable, "-P", "-m", "alchemica.job_pane", str(folder)])
        inbox: asyncio.Queue[dict[str, Any]] = asyncio.Queue()
        self._runs[jid] = inbox  # before it starts, so that `typed` leaves its first words to us
        try:
            await self.call("agent.start", name=name, kind=KIND, pane=pane, command=command)
            deadline = time.monotonic() + START_TIMEOUT
            while time.monotonic() < deadline:
                self._pump(jid)
                while not inbox.empty():
                    if inbox.get_nowait().get("type") == "ready":
                        return
                await asyncio.sleep(POLL)
        finally:
            if self._runs.get(jid) is inbox:
                del self._runs[jid]
        seen = await self.call("pane.read", pane=pane, lines=15)
        raise PaddockError("The job's pane didn't start. It shows:\n" + str(seen.get("text") or ""))

    async def _workspace(self, job: dict[str, Any], old: dict[str, Any]) -> tuple[str, str]:
        """The job's workspace and the pane to run in: the ones it had, if they are still usable."""
        if old.get("workspace_id"):
            try:
                ws = await self.call("workspace.get", workspace=old["workspace_id"])
                panes = {p["id"] for p in (await self.call("pane.list", workspace=ws["id"]))["panes"] if p.get("alive")}
                if ws.get("path") and Path(ws["path"]).resolve() == Path(job["worktree"]).resolve() and old.get("pane_id") in panes:
                    return ws["id"], old["pane_id"]
            except (PaddockError, KeyError):
                pass  # closed since: open a new one
        ws = await self.call("workspace.create", name=workspace_name(job), path=job["worktree"])
        pane = (await self.call("pane.list", workspace=ws["id"]))["panes"][0]["id"]
        await self.call("pane.split", pane=pane, direction="down", ratio=0.8)  # a shell in the worktree
        return ws["id"], pane

    def _tail(self, jid: str) -> Tail:
        if jid not in self._tails:
            # A pane from before a restart: what it wrote earlier has been dealt with or lost.
            self._tails[jid] = Tail(self.folder(jid) / "out.jsonl", at_end=self.alive(jid))
        return self._tails[jid]

    def _pump(self, jid: str) -> None:
        """Sorts what a pane wrote: results to the run that waits for them, the rest to `typed`."""
        for msg in self._tail(jid).read():
            if msg.get("type") == "action":
                self._typed.put_nowait((jid, str(msg.get("action")), str(msg.get("text") or "")))
            elif jid in self._runs:
                self._runs[jid].put_nowait(msg)

    async def _request(self, job: dict[str, Any], kind: str, **fields: Any) -> AsyncGenerator[dict[str, Any], None]:
        """Sends a request and yields what comes back. Close it (aclosing) when done early."""
        jid = job["id"]
        self._n += 1
        n = self._n
        inbox: asyncio.Queue[dict[str, Any]] = asyncio.Queue()
        self._runs[jid] = inbox
        finished = False
        try:
            append(self.folder(jid) / "in.jsonl", {"type": kind, "n": n, **fields})
            while True:
                self._pump(jid)
                while not inbox.empty():
                    msg = inbox.get_nowait()
                    if msg.get("n") == n:
                        finished = msg.get("type") in ("outcome", "exit", "error", "timeout")
                        yield msg
                        if finished:
                            return
                if not self.alive(jid):
                    self._pump(jid)
                    if inbox.empty():
                        finished = True
                        raise PaddockError(CLOSED)
                    continue
                await asyncio.sleep(POLL)
        finally:
            if self._runs.get(jid) is inbox:
                del self._runs[jid]
            if not finished:  # cancelled, or the reader gave up
                append(self.folder(jid) / "in.jsonl", {"type": "stop"})

    # ---- what the pipeline calls ---------------------------------------------------------------
    async def exec(self, job, command, log=None, env=None, timeout=None):  # type: ignore[no-untyped-def]
        lines: list[str] = []
        async with aclosing(self._request(job, "exec", command=command, env=env or {}, timeout=timeout)) as messages:
            async for msg in messages:
                if msg["type"] == "line":
                    lines.append(str(msg.get("line")))
                    if log:
                        await log(lines[-1])
                elif msg["type"] == "exit":
                    return int(msg.get("code") or 0), "\n".join(lines)
                elif msg["type"] == "timeout":
                    raise asyncio.TimeoutError
                elif msg["type"] == "error":
                    raise PaddockError(str(msg.get("message")))
        raise PaddockError("The job's pane stopped without a result.")

    async def agent(self, job, prompt, ctx: AgentContext, emit, resume):  # type: ignore[no-untyped-def]
        cfg = asdict(self.s.agent)
        cfg["blocked_commands"] = [*cfg["blocked_commands"], *BLOCKED]
        envelope = {"prompt": prompt, "ctx": asdict(ctx), "agent": cfg, "resume": resume}
        secrets = f"key-{self._n + 1}.json"
        fd = os.open(self.folder(job["id"]) / secrets, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
        with os.fdopen(fd, "w") as f:
            json.dump({k: v for k, v in os.environ.items() if k.startswith(AGENT_ENV)}, f)
        try:
            async with aclosing(self._request(job, "agent", envelope=envelope, secrets=secrets)) as messages:
                async for msg in messages:
                    if msg["type"] == "event":
                        await emit(str(msg.get("event")), msg.get("data") or {})
                    elif msg["type"] == "outcome":
                        return AgentOutcome(**msg["data"])
                    elif msg["type"] == "error":
                        raise PaddockError(str(msg.get("message")))
            raise PaddockError("The job's pane stopped without a result.")
        finally:
            (self.folder(job["id"]) / secrets).unlink(missing_ok=True)

    async def interrupt(self, job: dict[str, Any]) -> None:
        if self.alive(job["id"]):
            append(self.folder(job["id"]) / "in.jsonl", {"type": "stop"})

    async def close(self, job: dict[str, Any]) -> None:
        """The pane stays: that is where the job is reviewed. `/close` in it closes the workspace."""

    async def sweep(self, is_live: Callable[[str], bool]) -> list[str]:
        """After a restart nothing reads what a pane is still running, so stop it. Folders of panes
        that are gone are removed after a week."""
        stopped = []
        if not self.root.is_dir():
            return stopped
        for folder in sorted(p for p in self.root.iterdir() if p.is_dir()):
            if self.alive(folder.name):
                if not is_live(folder.name):
                    append(folder / "in.jsonl", {"type": "stop"})
                    stopped.append(folder.name)
            elif not is_live(folder.name) and folder.stat().st_mtime < time.time() - 7 * 86400:
                shutil.rmtree(folder, ignore_errors=True)
        return stopped

    # ---- extras the pipeline uses when a sandbox has them ------------------------------------------
    def event(self, jid: str, type_: str, data: dict[str, Any]) -> None:
        """The job's progress, for its pane. (The pane shows what it runs itself.)"""
        wanted = type_ in SHOWN or (type_ == "log" and data.get("stream") in SHOWN_LOGS)
        if wanted and self.alive(jid):
            append(self.folder(jid) / "in.jsonl", {"type": "event", "event": type_, "data": data})

    def reply(self, jid: str, text: str) -> None:
        if self.alive(jid):
            append(self.folder(jid) / "in.jsonl", {"type": "reply", "text": text})

    async def typed(self) -> AsyncIterator[tuple[str, str, str]]:
        """What people type in the panes: (job id, "approve" | "cancel" | "retry" | "message", text)."""
        self.root.mkdir(parents=True, exist_ok=True)
        os.chmod(self.root, 0o700)
        self._server = lock(self.root / "server.lock", shared=True)  # tells the panes someone listens
        try:
            while True:
                for folder in self.root.iterdir():
                    if folder.is_dir() and folder.name not in self._runs and self.alive(folder.name):
                        self._pump(folder.name)
                while not self._typed.empty():
                    yield self._typed.get_nowait()
                await asyncio.sleep(3 * POLL)
        finally:
            if self._server is not None:
                os.close(self._server)
                self._server = None


async def problems(settings: Settings) -> tuple[bool, str]:
    """For `paddock doctor`: is paddock there, and does it answer?"""
    try:
        box = PaddockSandbox(settings)
        info = await box.call("server.info")
        code, out = await run([box.ctl, "--version"], Path.home(), check=False)
        return True, f"{out.strip()} · daemon {info.get('pid', '?')} · jobs open as workspaces; run `paddock` to see them"
    except (PaddockError, OSError, ValueError) as e:
        return False, str(e)
