"""Where a job's untrusted work runs: the agent, setup and test commands, and custom steps.

LocalSandbox runs them directly on this machine (personal mode, as before).

DockerSandbox runs them in one locked-down container per job:
- the job's own checkout mounted at /work, and a per-job home (so Claude sessions can resume);
- no secrets: no Jira/GitHub tokens, no database, no real Anthropic key. Claude is reached
  through the LLM proxy with a throwaway, budget-capped job key; everything else only through
  the egress proxy;
- its own `--internal` network (no route out), which only the two proxies join: other jobs'
  containers are unreachable;
- no root, no capabilities, no privilege escalation, read-only root filesystem, CPU / memory /
  process limits, and gVisor (`runsc`) if configured.
Git clone/push and all Jira/GitHub calls stay outside, in the worker, with the owner's tokens.
"""

from __future__ import annotations

import asyncio
import json
import os
import tempfile
from collections import deque
from collections.abc import Awaitable, Callable
from dataclasses import asdict
from pathlib import Path
from typing import Any, Protocol
from urllib.parse import urlparse

from .agent import AgentBackend, AgentContext, AgentOutcome
from .config import Settings
from .gitops import LogFn, run
from .store import Store

Emit = Callable[[str, dict[str, Any]], Awaitable[None]]

AGENT_EVENTS = {"agent.init", "agent.text", "agent.thinking", "agent.tool", "agent.tool_result", "agent.denied", "agent.task", "agent.result"}
MAX_EVENTS_PER_RUN = 20_000
MAX_STRING = 20_000
MAX_LINE = 1 << 20


class SandboxError(RuntimeError):
    pass


class Sandbox(Protocol):
    isolated_checkout: bool
    metered: bool

    async def open(self, job: dict[str, Any], owner: dict[str, Any] | None) -> None: ...

    async def exec(self, job: dict[str, Any], command: str, log: LogFn | None = None,
                   env: dict[str, str] | None = None, timeout: float | None = None) -> tuple[int, str]: ...

    async def agent(self, job: dict[str, Any], prompt: str, ctx: AgentContext, emit: Emit, resume: str | None) -> AgentOutcome: ...

    async def interrupt(self, job: dict[str, Any]) -> None: ...

    async def close(self, job: dict[str, Any]) -> None: ...

    async def sweep(self, is_live: Callable[[str], bool]) -> list[str]: ...


# ---- local --------------------------------------------------------------------------------


class LocalSandbox:
    """Personal mode: run in the job's worktree on this machine."""

    isolated_checkout = False
    metered = False  # cost comes from the agent's own report

    def __init__(self, backend_factory: Callable[[], AgentBackend]):
        self.backend_factory = backend_factory
        self._backends: dict[str, AgentBackend] = {}

    async def open(self, job: dict[str, Any], owner: dict[str, Any] | None) -> None:
        return None

    async def exec(self, job, command, log=None, env=None, timeout=None):  # type: ignore[no-untyped-def]
        return await run(command, Path(job["worktree"]), log=log, env=env, check=False, timeout=timeout)

    async def agent(self, job, prompt, ctx, emit, resume):  # type: ignore[no-untyped-def]
        backend = self.backend_factory()
        self._backends[job["id"]] = backend
        try:
            return await backend.run(prompt, Path(job["worktree"]), ctx, emit, resume=resume)
        finally:
            self._backends.pop(job["id"], None)

    async def interrupt(self, job: dict[str, Any]) -> None:
        backend = self._backends.get(job["id"])
        if backend:
            await backend.interrupt()

    async def close(self, job: dict[str, Any]) -> None:
        return None

    async def sweep(self, is_live: Callable[[str], bool]) -> list[str]:
        return []


# ---- untrusted output from a container ----------------------------------------------------


def _clip(value: Any, depth: int = 0) -> Any:
    if isinstance(value, str):
        return value if len(value) <= MAX_STRING else value[:MAX_STRING] + f"… (+{len(value) - MAX_STRING} chars)"
    if isinstance(value, bool) or value is None or isinstance(value, (int, float)):
        return value
    if depth >= 4:
        return "…"
    if isinstance(value, list):
        return [_clip(v, depth + 1) for v in value[:200]]
    if isinstance(value, dict):
        return {str(k)[:64]: _clip(v, depth + 1) for k, v in list(value.items())[:50]}
    return str(value)[:200]


def clean_event(obj: Any) -> tuple[str, dict[str, Any]] | None:
    """Accept only known agent event types with a dict payload; clip everything else."""
    if not isinstance(obj, dict) or obj.get("type") not in AGENT_EVENTS or not isinstance(obj.get("data"), dict):
        return None
    return obj["type"], _clip(obj["data"])


def parse_outcome(data: Any) -> AgentOutcome:
    if not isinstance(data, dict):
        raise SandboxError("The agent container returned an unreadable result.")
    session = data.get("session_id")
    return AgentOutcome(
        session_id=str(session)[:200] if session else None,
        result=str(data.get("result") or "")[:MAX_STRING],
        cost_usd=float(data.get("cost_usd") or 0.0) if isinstance(data.get("cost_usd"), (int, float)) else 0.0,
        turns=int(data.get("turns") or 0) if isinstance(data.get("turns"), int) else 0,
        is_error=bool(data.get("is_error", True)),
        subtype=str(data.get("subtype") or "unknown")[:64],
    )


# ---- docker -------------------------------------------------------------------------------


class DockerSandbox:
    isolated_checkout = True  # a separate clone per job, not a worktree of a shared clone
    metered = True  # cost comes from the LLM proxy's usage records

    def __init__(self, settings: Settings, store: Store):
        self.s, self.cfg, self.store = settings, settings.sandbox, store

    @staticmethod
    def name(job: dict[str, Any]) -> str:
        return f"alchemica-job-{job['id']}"

    @property
    def per_job_network(self) -> bool:
        return self.cfg.network == "per-job"

    def network(self, job: dict[str, Any]) -> str:
        return f"alchemica-net-{job['id']}" if self.per_job_network else self.cfg.network

    def _proxies(self) -> list[tuple[str, str, str]]:
        """(container, alias on the job network, setting name) for the two proxies."""
        return [
            (self.cfg.llm_proxy_container, urlparse(self.cfg.llm_proxy_url).hostname or "llm-proxy", "llm_proxy_container"),
            (self.cfg.egress_proxy_container, urlparse(self.cfg.egress_proxy_url).hostname or "egress-proxy", "egress_proxy_container"),
        ]

    async def _open_network(self, job: dict[str, Any]) -> None:
        """A fresh internal network for this job, joined by the two proxies and nothing else."""
        net = self.network(job)
        await self._drop_network(net)  # a leftover from a worker that crashed mid-job
        code, out = await self._docker("network", "create", "--internal", "--label", f"alchemica.job={job['id']}", net, check=False)
        if code != 0:
            hint = (" Docker has run out of network address ranges: give it smaller ones with "
                    '"default-address-pools" in daemon.json (see the README).') if "subnet" in out or "address pool" in out else ""
            raise SandboxError(f"Couldn't create the job's network: {out.strip()[-300:]}{hint}")
        for container, alias, setting in self._proxies():
            code, out = await self._docker("network", "connect", "--alias", alias, net, container, check=False)
            if code != 0:
                await self._drop_network(net)
                raise SandboxError(f"Couldn't attach the proxy container {container!r} to the job's network. Is it running? "
                                   f"(set [sandbox] {setting} if it has another name) {out.strip()[-200:]}")

    async def _drop_network(self, net: str) -> None:
        if not self.per_job_network or not net.startswith("alchemica-net-"):
            return  # never touch a shared network
        code, out = await self._docker("network", "inspect", "-f", "{{range .Containers}}{{.Name}} {{end}}", net, check=False)
        if code != 0:
            return  # already gone
        for container in out.split():
            await self._docker("network", "disconnect", "-f", net, container, check=False)
        await self._docker("network", "rm", net, check=False)

    def job_home(self, job: dict[str, Any]) -> Path:
        return self.s.home / "jobhome" / job["id"]

    def _host(self, path: Path) -> str:
        """Paths as the Docker daemon sees them (differs when the worker itself runs in a container)."""
        if self.cfg.host_home:
            try:
                return str(Path(self.cfg.host_home) / Path(path).resolve().relative_to(self.s.home.resolve()))
            except ValueError:
                pass
        return str(Path(path).resolve())

    def _user(self) -> str:
        return self.cfg.user or f"{os.getuid()}:{os.getgid()}"

    async def _docker(self, *args: str, check: bool = True, timeout: float | None = 120) -> tuple[int, str]:
        code, out = await run([self.cfg.docker, *args], self.s.home, check=False, timeout=timeout)
        if check and code != 0:
            raise SandboxError(f"docker {args[0]} failed ({code}): {out[-600:]}")
        return code, out

    async def running(self, job: dict[str, Any]) -> bool:
        code, out = await self._docker("inspect", "-f", "{{.State.Running}}", self.name(job), check=False)
        return code == 0 and out.strip().endswith("true")

    def container_env(self, job: dict[str, Any], owner: dict[str, Any] | None, key: str) -> dict[str, str]:
        llm_host = urlparse(self.cfg.llm_proxy_url).hostname or ""
        who = (owner or {}).get("name") or "alchemica"
        email = (owner or {}).get("email") or "alchemica@localhost"
        return {
            "ANTHROPIC_BASE_URL": self.cfg.llm_proxy_url,
            "ANTHROPIC_API_KEY": key,  # throwaway, budget-capped, revoked when the container stops
            "HTTPS_PROXY": self.cfg.egress_proxy_url, "https_proxy": self.cfg.egress_proxy_url,
            "HTTP_PROXY": self.cfg.egress_proxy_url, "http_proxy": self.cfg.egress_proxy_url,
            "NO_PROXY": llm_host, "no_proxy": llm_host,
            "HOME": "/home/runner",
            "ALCHEMICA_WORKDIR": "/work",
            "GIT_AUTHOR_NAME": who, "GIT_AUTHOR_EMAIL": email, "GIT_COMMITTER_NAME": who, "GIT_COMMITTER_EMAIL": email,
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
            "DISABLE_AUTOUPDATER": "1",
        }

    async def open(self, job: dict[str, Any], owner: dict[str, Any] | None) -> None:
        if await self.running(job):
            return
        await self._docker("rm", "-f", self.name(job), check=False)
        home = self.job_home(job)
        home.mkdir(parents=True, exist_ok=True)
        if self.per_job_network:
            await self._open_network(job)
        key = self.store.create_job_key(job["id"], job.get("owner_id") or "local", job.get("workspace") or "", self.s.agent.max_budget_usd)
        # The env goes in a private file, not on the command line where `ps` would show it.
        fd, env_path = tempfile.mkstemp(prefix="alchemica-env-", dir=str(self.s.home))
        try:
            with os.fdopen(fd, "w") as f:
                for k, v in self.container_env(job, owner, key).items():
                    f.write(f"{k}={v}\n")
            args = [
                "run", "-d", "--name", self.name(job), "--label", f"alchemica.job={job['id']}",
                "--network", self.network(job), "--user", self._user(),
                "--cpus", str(self.cfg.cpus), "--memory", self.cfg.memory, "--pids-limit", str(self.cfg.pids),
                "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
                "--read-only", "--tmpfs", "/tmp:rw,exec,size=1g",
                "-v", f"{self._host(Path(job['worktree']))}:/work",
                "-v", f"{self._host(home)}:/home/runner",
                "-w", "/work", "--env-file", env_path,
            ]
            if self.cfg.runtime:
                args += ["--runtime", self.cfg.runtime]
            try:
                await self._docker(*args, self.cfg.image, "sleep", "infinity")
            except SandboxError:
                await self.close(job)
                raise
        finally:
            os.unlink(env_path)

    async def exec(self, job, command, log=None, env=None, timeout=None):  # type: ignore[no-untyped-def]
        args = [self.cfg.docker, "exec", "-i", "-w", "/work"]
        for k, v in (env or {}).items():
            args += ["-e", f"{k}={v}"]
        args += [self.name(job), "sh", "-c", command]
        return await run(args, self.s.home, log=log, check=False, timeout=timeout or self.cfg.timeout_minutes * 60)

    async def agent(self, job, prompt, ctx, emit, resume):  # type: ignore[no-untyped-def]
        envelope = {"prompt": prompt, "ctx": asdict(ctx), "agent": asdict(self.s.agent), "resume": resume}
        proc = await asyncio.create_subprocess_exec(
            self.cfg.docker, "exec", "-i", self.name(job), "python", "-m", "alchemica.runner",
            stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE, limit=MAX_LINE,
        )
        assert proc.stdin and proc.stdout and proc.stderr
        proc.stdin.write(json.dumps(envelope).encode() + b"\n")
        await proc.stdin.drain()
        proc.stdin.close()
        stderr_tail: deque[str] = deque(maxlen=20)

        async def read_stderr() -> None:
            async for raw in proc.stderr:  # type: ignore[union-attr]
                stderr_tail.append(raw.decode(errors="replace").rstrip())

        stderr_task = asyncio.create_task(read_stderr())
        outcome: AgentOutcome | None = None
        error = ""
        count = 0
        try:
            async for raw in proc.stdout:
                try:
                    obj = json.loads(raw)
                except ValueError:
                    continue  # not ours: ignore stray output
                if isinstance(obj, dict) and obj.get("type") == "outcome":
                    outcome = parse_outcome(obj.get("data"))
                elif isinstance(obj, dict) and obj.get("type") == "error":
                    error = str((obj.get("data") or {}).get("message", ""))[:2000]
                elif (event := clean_event(obj)) and count < MAX_EVENTS_PER_RUN:
                    count += 1
                    await emit(*event)
            await asyncio.wait_for(proc.wait(), timeout=self.cfg.timeout_minutes * 60)
        except (asyncio.CancelledError, asyncio.TimeoutError):
            proc.kill()
            raise
        finally:
            await asyncio.gather(stderr_task, return_exceptions=True)
        if outcome is None:
            detail = error or "\n".join(stderr_tail) or f"exit code {proc.returncode}"
            raise SandboxError(f"The agent container stopped without a result: {detail}")
        return outcome

    async def interrupt(self, job: dict[str, Any]) -> None:
        await self._docker("exec", self.name(job), "pkill", "-TERM", "-f", "alchemica.runner", check=False, timeout=20)

    async def close(self, job: dict[str, Any]) -> None:
        await self._docker("rm", "-f", self.name(job), check=False, timeout=60)
        self.store.revoke_job_keys(job["id"])
        await self._drop_network(self.network(job))

    async def sweep(self, is_live: Callable[[str], bool]) -> list[str]:
        """Remove containers and networks left behind by jobs no worker is running (a crash, a redeploy)."""
        ids: set[str] = set()
        for args in (("ps", "-a"), ("network", "ls")):
            code, out = await self._docker(*args, "--filter", "label=alchemica.job", "--format", '{{.Label "alchemica.job"}}', check=False)
            if code == 0:
                ids |= {line.strip() for line in out.splitlines() if line.strip()}
        stale = sorted(jid for jid in ids if not is_live(jid))
        for jid in stale:
            await self.close({"id": jid})
        return stale


def make_sandbox(settings: Settings, store: Store, backend_factory: Callable[[], AgentBackend]) -> Sandbox:
    if settings.sandbox.mode == "docker":
        return DockerSandbox(settings, store)
    if settings.sandbox.mode == "paddock":
        from .paddock import PaddockSandbox

        return PaddockSandbox(settings)
    if settings.sandbox.mode != "local":
        raise ValueError(f'[sandbox] mode is "local", "paddock" or "docker", not {settings.sandbox.mode!r}.')
    return LocalSandbox(backend_factory)
