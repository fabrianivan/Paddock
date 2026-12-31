from __future__ import annotations

import asyncio
from pathlib import Path

from alchemica.adf import adf_to_text
from alchemica.config import RepoRule
from alchemica.models import JobSpec
from alchemica.pipeline import JobManager

from .conftest import git


def types(mgr: JobManager, jid: str) -> list[str]:
    return [e["type"] for e in mgr.store.events(jid)]


async def test_jira_ticket_end_to_end(manager: JobManager, fakes, remote: Path) -> None:
    fj, fg = fakes
    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await manager.wait(job["id"])

    j = manager.store.get_job(job["id"])
    assert j["status"] == "awaiting_approval", j["error"]
    assert j["repo"] == "code-alchemica/web-app" and j["base_branch"] == "main"
    assert j["branch"] == "alchemica/web-1-add-a-dark-mode-toggle"
    assert j["title"] == "Add a dark mode toggle"
    wt = Path(j["worktree"])
    notes = (wt / "ALCHEMICA_NOTES.md").read_text()
    assert "Users want a **dark mode**" in notes  # ticket description reached the agent prompt
    assert "Use the system default first." in notes  # and so did the comments
    ev = types(manager, job["id"])
    assert ev.index("ticket") < ev.index("agent.init") < ev.index("agent.result") < ev.index("diff")
    assert fg.prs == [] and fj.comments == []  # nothing outward-facing before approval

    diff = await manager.diff(job["id"])
    assert "ALCHEMICA_NOTES.md" in diff["stat"]

    await manager.approve(job["id"])
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "done", j["error"]
    assert j["pr_url"] == "https://github.com/code-alchemica/web-app/pull/7"
    assert fg.prs[0]["head"] == j["branch"] and fg.prs[0]["base"] == "main" and fg.prs[0]["draft"] is True
    assert fg.prs[0]["title"] == "WEB-1: Add a dark mode toggle"
    assert "Jira: [WEB-1]" in fg.prs[0]["body"]
    # the branch landed on the "GitHub" remote
    branches = git(remote / "code-alchemica" / "web-app.git", "branch", "--list")
    assert j["branch"] in branches
    # Jira got the PR link and was moved to In Review
    assert "pull/7" in adf_to_text(fj.comments[0])
    assert fj.transitions == ["31"]


async def test_failing_checks_are_handed_back_to_agent(manager: JobManager, settings) -> None:
    # passes only once the notes file has two sections, i.e. after one fix round
    settings.workspaces[0].repos[0] = RepoRule(
        repo="code-alchemica/web-app", projects=["WEB"], test_command='test "$(grep -c "^## WEB-1$" ALCHEMICA_NOTES.md)" -ge 2'
    )
    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    checks = [e["data"]["passed"] for e in manager.store.events(job["id"]) if e["type"] == "checks"]
    assert checks == [False, True]
    assert j["checks"]["passed"] is True and j["status"] == "awaiting_approval"
    assert types(manager, job["id"]).count("agent.init") == 2


async def test_followup_and_auto_publish(manager: JobManager, fakes) -> None:
    _, fg = fakes
    job = await manager.submit(JobSpec(source="adhoc", repo="code-alchemica/web-app", instructions="Add a CHANGELOG", auto_publish=False))
    await manager.wait(job["id"])
    assert manager.store.get_job(job["id"])["status"] == "awaiting_approval"

    await manager.follow_up(job["id"], "also mention the date")
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "awaiting_approval"
    assert "user.message" in types(manager, job["id"])
    assert "also mention the date" in (Path(j["worktree"]) / "ALCHEMICA_NOTES.md").read_text()

    job2 = await manager.submit(JobSpec(source="adhoc", repo="web-app", instructions="Fix typo", auto_publish=True))
    await manager.wait(job2["id"])
    assert manager.store.get_job(job2["id"])["status"] == "done"
    assert len(fg.prs) == 1


async def test_cancel_running_job(manager: JobManager) -> None:
    started = asyncio.Event()

    class Slow:
        async def interrupt(self) -> None: ...

        async def run(self, prompt, cwd, ctx, emit, resume=None):
            started.set()
            await asyncio.sleep(60)

    manager.backend_factory = lambda: Slow()
    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await asyncio.wait_for(started.wait(), 30)
    await manager.cancel(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "cancelled"
    # the worktree survives, so a retry can resume
    assert Path(j["worktree"]).exists()


async def test_unmapped_ticket_fails_with_guidance(manager: JobManager, settings) -> None:
    settings.workspaces[0].repos.clear()
    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "failed" and "No repository mapped" in j["error"]


async def test_concurrent_jobs_on_one_repo_share_its_clone_safely(manager: JobManager) -> None:
    """Both jobs fetch into, and add a worktree to, the same local clone at the same moment."""
    jobs = [await manager.submit(JobSpec(source="adhoc", instructions=f"task {i}", repo="code-alchemica/web-app")) for i in range(3)]
    await asyncio.gather(*(manager.wait(j["id"]) for j in jobs))
    done = [manager.store.get_job(j["id"]) for j in jobs]
    assert [j["status"] for j in done] == ["awaiting_approval"] * 3, [j["error"] for j in done]
    assert len({j["worktree"] for j in done}) == 3
