"""zrb-style custom steps: CmdTask / LLMTask, `>>` dependencies, hooks, on_fail, manual runs."""

from __future__ import annotations

from pathlib import Path

import pytest

from alchemica.models import JobSpec
from alchemica.pipeline import JobManager
from alchemica.tasks import CmdTask, LLMTask, TaskRegistry, from_toml, load_tasks


def statuses(mgr: JobManager, jid: str) -> dict[str, str]:
    return {k: v["status"] for k, v in (mgr.store.get_job(jid)["steps"] or {}).items()}


def test_registry_orders_dependencies_and_filters_scope() -> None:
    lint = CmdTask("lint", cmd="true", repos=["web-app"])
    docs = LLMTask("docs", message="Document {key}")
    audit = CmdTask("audit", cmd="true", workspaces=["acme"])
    lint >> docs  # zrb: docs runs after lint
    reg = TaskRegistry()
    reg.add(docs, audit, lint)
    assert [t.name for t in reg.for_hook("after_checks", "alchemica", "code-alchemica/web-app")] == ["lint", "docs"]
    assert [t.name for t in reg.for_hook("after_checks", "acme", "acme-logistics/warehouse")] == ["docs", "audit"]
    assert docs.render({"key": "WEB-1"}) == "Document WEB-1"
    assert LLMTask("x", message="{unknown} stays").render({}) == "{unknown} stays"
    with pytest.raises(ValueError):
        CmdTask("bad", cmd="true", hook="whenever")


def test_load_tasks_from_toml_and_init_file(tmp_path: Path) -> None:
    init = tmp_path / "alchemica_init.py"
    init.write_text(
        "from alchemica.tasks import CmdTask, LLMTask, pipeline\n"
        "scan = CmdTask('secret-scan', cmd='true', hook='before_publish')\n"
        "notes = LLMTask('notes', message='Release notes for {key}', hook='after_checks')\n"
        "pipeline.tasks['lint'] >> notes\n"  # can chain onto a TOML-defined task
        "pipeline.add(scan, notes)\n"
    )
    reg = load_tasks([{"name": "lint", "cmd": "npm run lint", "on_fail": "fix"}], init)
    assert set(reg.tasks) == {"lint", "secret-scan", "notes"}
    assert reg.get("notes").needs == ["lint"] and reg.get("lint").on_fail == "fix"
    with pytest.raises(ValueError, match="unknown task"):
        load_tasks([{"name": "a", "cmd": "true", "needs": ["ghost"]}], None)
    with pytest.raises(ValueError, match="cmd"):
        from_toml([{"name": "empty"}])


async def test_steps_run_at_hooks_with_fix_warn_and_dependencies(manager: JobManager, settings) -> None:
    lint = CmdTask("lint", cmd='grep -q "lint-ok" ALCHEMICA_NOTES.md', on_fail="fix")  # fails until the agent "fixes" it
    changelog = LLMTask("changelog", message="Write a changelog line for {key} in {company}")
    flaky = CmdTask("flaky-audit", cmd="exit 3", on_fail="warn")
    never = CmdTask("after-flaky", cmd="true")
    env = CmdTask("env", cmd='echo "$ALCHEMICA_KEY|$ALCHEMICA_WORKSPACE|$ALCHEMICA_REPO" > step-env.txt', hook="after_workspace")
    lint >> changelog
    flaky >> never
    settings.tasks.add(lint, changelog, flaky, never, env)

    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "awaiting_approval", j["error"]
    assert statuses(manager, job["id"]) == {"env": "done", "lint": "done", "changelog": "done", "flaky-audit": "warn", "after-flaky": "done"}
    wt = Path(j["worktree"])
    assert (wt / "step-env.txt").read_text().strip() == "WEB-1|alchemica|code-alchemica/web-app"
    notes = (wt / "ALCHEMICA_NOTES.md").read_text()
    assert "Write a changelog line for WEB-1 in Code Alchemica" in notes  # LLM step ran in the agent session
    events = [e["data"]["name"] for e in manager.store.events(job["id"]) if e["type"] == "step" and e["data"]["status"] == "start"]
    assert events == ["env", "lint", "changelog", "flaky-audit", "after-flaky"]


async def test_failing_step_stops_the_job_and_skips_dependents(manager: JobManager, settings) -> None:
    gate = CmdTask("gate", cmd="exit 1")
    after = CmdTask("after-gate", cmd="true")
    gate >> after
    settings.tasks.add(gate, after)
    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "failed" and "Step 'gate' failed" in j["error"]
    assert statuses(manager, job["id"]) == {"gate": "fail"}


async def test_before_publish_failure_and_retry(manager: JobManager, settings, fakes) -> None:
    _, gh = fakes
    marker = settings.home / "allow-publish"
    settings.tasks.add(CmdTask("release-gate", cmd=f'test -f "{marker}"', hook="before_publish"))
    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await manager.wait(job["id"])
    await manager.approve(job["id"])
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "failed" and j["stage"] == "publish" and gh.prs == []  # nothing pushed

    marker.write_text("ok")
    await manager.retry(job["id"])  # retries the publish, not the whole job
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "done" and j["pr_url"] and len(gh.prs) == 1
    assert "release-gate ✅" in gh.prs[0]["body"]


async def test_manual_step_on_demand(manager: JobManager, settings) -> None:
    settings.tasks.add(CmdTask("e2e", cmd="echo ran > e2e.txt", hook="manual"))
    announced: list[str] = []
    manager.notifier.job_event = lambda event, job, note="": announced.append(event) or 0
    job = await manager.submit(JobSpec(source="jira", ref="WEB-1"))
    await manager.wait(job["id"])
    assert announced == ["awaiting_approval"]
    await manager.run_step(job["id"], "e2e")
    await manager.wait(job["id"])
    j = manager.store.get_job(job["id"])
    assert j["status"] == "awaiting_approval" and (Path(j["worktree"]) / "e2e.txt").exists()
    assert announced == ["awaiting_approval"]  # still waiting for review: no second "ready for review" message
    assert statuses(manager, job["id"]) == {"e2e": "done"}
    assert "user.step" in [e["type"] for e in manager.store.events(job["id"])]
