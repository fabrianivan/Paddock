"""A clone that is cut off must not break the repository for the jobs after it."""

import asyncio
import subprocess
from pathlib import Path

import pytest

from alchemica.config import Settings, Workspace
from alchemica.gitops import Git, GitError


@pytest.fixture
def place(tmp_path):
    remote = tmp_path / "remotes" / "o" / "r.git"
    seed = tmp_path / "seed"
    commit = ["-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "first"]
    subprocess.run(["git", "init", "-q", "-b", "main", str(seed)], check=True)
    (seed / "a.txt").write_text("a\n")
    subprocess.run(["git", "add", "."], cwd=seed, check=True)
    subprocess.run(["git", *commit], cwd=seed, check=True)
    subprocess.run(["git", "clone", "-q", "--bare", str(seed), str(remote)], check=True)
    ws = Workspace(id="w", org="o", git_base_url=f"file://{tmp_path}/remotes")
    return Git(Settings(home=tmp_path / "home")), ws


def leftovers(path: Path) -> list[str]:
    return sorted(p.name for p in path.parent.iterdir() if p.name.endswith(".part"))


async def test_a_job_cancelled_while_cloning_leaves_nothing_behind(place):
    git, ws = place
    path = git.mirror_path(ws, "o/r")

    async def stop_here(line: str) -> None:
        raise asyncio.CancelledError  # the first line is "Cloning into 'r'..."

    with pytest.raises(asyncio.CancelledError):
        await git.prepare_worktree(ws, "o/r", "b1", "main", log=stop_here)
    assert not path.exists() and leftovers(path) == []
    wt = await git.prepare_worktree(ws, "o/r", "b1", "main")
    assert (wt / "a.txt").read_text() == "a\n"


async def test_half_a_clone_from_before_is_replaced(place, tmp_path):
    git, ws = place
    for path in (git.mirror_path(ws, "o/r") / ".git", git.mirror_cache(ws, "o/r"), tmp_path / "job" / ".git"):
        (path / "objects").mkdir(parents=True)
    wt = await git.prepare_worktree(ws, "o/r", "b1", "main")
    assert (wt / "a.txt").exists()
    # the second job fetches into the same clone
    assert (await git.prepare_worktree(ws, "o/r", "b2", "main") / "a.txt").exists()
    assert (await git.prepare_job_checkout(ws, "o/r", "b1", "main", tmp_path / "job") / "a.txt").exists()


async def test_a_clone_that_fails_says_why_and_leaves_nothing(place):
    git, ws = place
    with pytest.raises(GitError, match="missing"):
        await git.prepare_worktree(ws, "o/missing", "b", "main")
    path = git.mirror_path(ws, "o/missing")
    assert not path.exists() and leftovers(path) == []
