"""Git plumbing: one cached clone per repo, one worktree per job branch."""

from __future__ import annotations

import asyncio
import base64
import os
import re
import shutil
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from pathlib import Path

try:
    import fcntl
except ImportError:  # Windows: one process only, the asyncio lock is enough
    fcntl = None  # type: ignore[assignment]

from .config import Settings, Workspace

LogFn = Callable[[str], Awaitable[None]]


class GitError(RuntimeError):
    pass


async def run(
    cmd: list[str] | str,
    cwd: Path,
    log: LogFn | None = None,
    env: dict[str, str] | None = None,
    check: bool = True,
    timeout: float | None = None,
    redact: list[str] | None = None,
) -> tuple[int, str]:
    """Run a command, streaming combined output lines to `log`. Returns (exit_code, output)."""
    shell = isinstance(cmd, str)
    full_env = {**os.environ, "GIT_TERMINAL_PROMPT": "0", **(env or {})}
    if shell:
        proc = await asyncio.create_subprocess_shell(
            cmd, cwd=cwd, env=full_env, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT
        )
    else:
        proc = await asyncio.create_subprocess_exec(
            *cmd, cwd=cwd, env=full_env, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT
        )
    lines: list[str] = []

    async def pump() -> None:
        assert proc.stdout
        async for raw in proc.stdout:
            line = raw.decode(errors="replace").rstrip()
            for secret in redact or []:
                if secret:
                    line = line.replace(secret, "***")
            lines.append(line)
            if log:
                await log(line)

    try:
        await asyncio.wait_for(asyncio.gather(pump(), proc.wait()), timeout)
    except (asyncio.TimeoutError, asyncio.CancelledError):
        proc.kill()
        await proc.wait()
        raise
    out = "\n".join(lines)
    if check and proc.returncode != 0:
        shown = cmd if shell else " ".join(c for c in cmd if "extraheader" not in c)
        raise GitError(f"`{shown}` failed ({proc.returncode}): {out[-800:]}")
    return proc.returncode or 0, out


class Git:
    """Git operations. Anything that talks to a remote takes the workspace whose credentials to use."""

    def __init__(self, settings: Settings):
        self.s = settings
        self._locks: dict[str, asyncio.Lock] = {}

    @asynccontextmanager
    async def _lock(self, repo_path: Path) -> AsyncIterator[None]:
        """One writer per shared local repo (clone or mirror) at a time: across this process's jobs,
        and across worker processes on this host (a file lock next to it)."""
        lock = self._locks.setdefault(str(repo_path), asyncio.Lock())
        async with lock:
            if fcntl is None:
                yield
                return
            repo_path.parent.mkdir(parents=True, exist_ok=True)
            fd = os.open(f"{repo_path}.lock", os.O_CREAT | os.O_RDWR, 0o600)
            try:
                while True:
                    try:
                        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                        break
                    except BlockingIOError:
                        await asyncio.sleep(0.2)  # polled, so a cancelled job never leaves a thread holding it
                yield
            finally:
                os.close(fd)  # releases the lock

    # ---- auth / urls ---------------------------------------------------------------------
    @staticmethod
    def clone_url(ws: Workspace, repo: str) -> str:
        if ws.git_base_url:
            return f"{ws.git_base_url.rstrip('/')}/{repo}.git"
        if ws.git_protocol == "ssh":
            host = re.sub(r"^https?://", "", ws.github_web_url)
            return f"git@{host}:{repo}.git"
        return f"{ws.github_web_url}/{repo}.git"

    @staticmethod
    def _auth(ws: Workspace, token: str | None) -> list[str]:
        """Per-command auth header so the token is never written into .git/config."""
        if ws.git_base_url or ws.git_protocol == "ssh" or not token:
            return []
        basic = base64.b64encode(f"x-access-token:{token}".encode()).decode()
        return ["-c", f"http.{ws.github_web_url}/.extraheader=AUTHORIZATION: basic {basic}"]

    def _identity(self) -> list[str]:
        args = []
        if self.s.git_author_name:
            args += ["-c", f"user.name={self.s.git_author_name}"]
        if self.s.git_author_email:
            args += ["-c", f"user.email={self.s.git_author_email}"]
        return args

    async def git(
        self, cwd: Path, *args: str, log: LogFn | None = None, check: bool = True,
        ws: Workspace | None = None, token: str | None = None,
    ) -> str:
        """Run git; pass `ws` + `token` to authenticate against that workspace's GitHub."""
        cmd = ["git", *(self._auth(ws, token) if ws else []), *self._identity(), *args]
        _, out = await run(cmd, cwd, log=log, check=check, redact=[token] if token else None)
        return out

    # ---- clone + worktree ----------------------------------------------------------------
    def mirror_path(self, ws: Workspace, repo: str) -> Path:
        host = "local" if ws.git_base_url else re.sub(r"^\w+://", "", ws.github_web_url).strip("/")
        return self.s.repos_dir / host / repo

    async def _is_repo(self, git_dir: Path) -> bool:
        if not git_dir.exists():
            return False
        code, _ = await run(["git", "rev-parse", "--resolve-git-dir", str(git_dir)], git_dir.parent, check=False)
        return code == 0

    async def _clone(self, path: Path, url: str, *args: str, log: LogFn | None, ws: Workspace | None = None, token: str | None = None) -> None:
        """Clone next to `path` and move it there when it is whole. A clone that is cut off (a cancelled
        job, a server that stops) must not leave half a repository that every later job trips over."""
        part = path.parent / f".{path.name}.part"
        shutil.rmtree(part, ignore_errors=True)
        part.mkdir(parents=True)
        try:
            await self.git(part, "clone", *args, url, path.name, log=log, ws=ws, token=token)
            if path.exists() and any(path.iterdir()):  # half a clone, from before this was done in two steps
                broken = path.parent / f".{path.name}.broken"
                shutil.rmtree(broken, ignore_errors=True)
                path.rename(broken)
            (part / path.name).replace(path)
        finally:
            shutil.rmtree(part, ignore_errors=True)

    async def ensure_clone(self, ws: Workspace, repo: str, log: LogFn | None = None, token: str | None = None) -> Path:
        path = self.mirror_path(ws, repo)
        if await self._is_repo(path / ".git"):
            await self.git(path, "fetch", "origin", "--prune", log=log, ws=ws, token=token)
        else:
            await self._clone(path, self.clone_url(ws, repo), "--filter=blob:none", log=log, ws=ws, token=token)
        return path

    async def remote_branch_exists(self, clone: Path, branch: str) -> bool:
        code, _ = await run(["git", "rev-parse", "--verify", "--quiet", f"refs/remotes/origin/{branch}"], clone, check=False)
        return code == 0

    async def prepare_worktree(
        self, ws: Workspace, repo: str, branch: str, base: str, log: LogFn | None = None, token: str | None = None
    ) -> Path:
        async with self._lock(self.mirror_path(ws, repo)):  # jobs on the same repo share this clone
            return await self._prepare_worktree(ws, repo, branch, base, log, token)

    async def _prepare_worktree(
        self, ws: Workspace, repo: str, branch: str, base: str, log: LogFn | None = None, token: str | None = None
    ) -> Path:
        clone = await self.ensure_clone(ws, repo, log, token=token)
        wt = self.s.worktrees_dir / ws.id / repo.replace("/", "__") / branch.replace("/", "__")
        if (wt / ".git").exists():
            if log:
                await log(f"reusing existing worktree {wt}")
            return wt
        wt.parent.mkdir(parents=True, exist_ok=True)
        await self.git(clone, "worktree", "prune", log=log, check=False)
        start = f"origin/{branch}" if await self.remote_branch_exists(clone, branch) else f"origin/{base}"
        await self.git(clone, "worktree", "add", "-B", branch, str(wt), start, log=log)
        return wt

    # ---- isolated per-job checkouts (Docker sandbox) -------------------------------------
    def mirror_cache(self, ws: Workspace, repo: str) -> Path:
        host = "local" if ws.git_base_url else re.sub(r"^\w+://", "", ws.github_web_url).strip("/")
        return self.s.repos_dir / host / f"{repo}.mirror.git"

    async def ensure_mirror(self, ws: Workspace, repo: str, log: LogFn | None = None, token: str | None = None) -> Path:
        """A bare mirror of every branch, refreshed before each job (fast local clones from it)."""
        path = self.mirror_cache(ws, repo)
        if await self._is_repo(path):
            await self.git(path, "fetch", "--prune", "origin", log=log, ws=ws, token=token)
        else:
            await self._clone(path, self.clone_url(ws, repo), "--mirror", log=log, ws=ws, token=token)
        return path

    async def prepare_job_checkout(
        self, ws: Workspace, repo: str, branch: str, base: str, dest: Path, log: LogFn | None = None, token: str | None = None
    ) -> Path:
        """A full clone just for this job: nothing on disk is shared with other jobs, so a job's
        container can't touch another job's history. Pushes still go to the real remote."""
        if await self._is_repo(dest / ".git"):
            if log:
                await log(f"reusing this job's checkout {dest}")
            return dest
        async with self._lock(self.mirror_cache(ws, repo)):  # concurrent jobs on one repo share the mirror
            mirror = await self.ensure_mirror(ws, repo, log, token)
            await self._clone(dest, str(mirror), "--no-hardlinks", "--no-checkout", log=log)
        await self.git(dest, "remote", "set-url", "origin", self.clone_url(ws, repo))
        start = f"origin/{branch}" if await self.remote_branch_exists(dest, branch) else f"origin/{base}"
        await self.git(dest, "checkout", "-B", branch, start, log=log)
        return dest

    # ---- inspection ----------------------------------------------------------------------
    async def is_dirty(self, wt: Path) -> bool:
        return bool((await self.git(wt, "status", "--porcelain")).strip())

    async def commits_ahead(self, wt: Path, base: str) -> int:
        out = await self.git(wt, "rev-list", "--count", f"origin/{base}..HEAD", check=False)
        try:
            return int(out.strip().splitlines()[-1])
        except (ValueError, IndexError):
            return 0

    async def diff(self, wt: Path, base: str, max_bytes: int = 400_000) -> dict[str, str]:
        """Everything this job changed vs. the base branch, including uncommitted work."""
        await self.git(wt, "add", "-A", "--intent-to-add", check=False)
        fork_point = (await self.git(wt, "merge-base", f"origin/{base}", "HEAD", check=False)).strip()
        since = fork_point if re.fullmatch(r"[0-9a-f]{40,64}", fork_point) else f"origin/{base}"
        stat = await self.git(wt, "diff", "--stat", since, check=False)
        patch = await self.git(wt, "diff", since, check=False)
        if len(patch) > max_bytes:
            patch = patch[:max_bytes] + "\n\n… diff truncated …"
        return {"stat": stat, "patch": patch}

    # ---- publishing ----------------------------------------------------------------------
    async def commit_all(self, wt: Path, message: str, log: LogFn | None = None, author: tuple[str, str] | None = None) -> bool:
        if not await self.is_dirty(wt):
            return False
        await self.git(wt, "add", "-A", log=log)
        who = ["-c", f"user.name={author[0]}", "-c", f"user.email={author[1]}"] if author else []
        await self.git(wt, *who, "commit", "-m", message, log=log)
        return True

    async def push(self, ws: Workspace, wt: Path, branch: str, log: LogFn | None = None, token: str | None = None) -> None:
        await self.git(wt, "push", "-u", "origin", f"HEAD:refs/heads/{branch}", log=log, ws=ws, token=token)

    async def head_sha(self, wt: Path) -> str:
        return (await self.git(wt, "rev-parse", "HEAD")).strip()
