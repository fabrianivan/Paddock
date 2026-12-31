"""zrb-style custom steps that plug into the alchemica pipeline.

Define them in `alchemica.toml`:

    [[tasks]]
    name = "lint"
    cmd = "npm run lint"
    hook = "after_checks"
    on_fail = "fix"

or in Python, in an `alchemica_init.py` next to the config file (like zrb's `zrb_init.py`):

    from alchemica.tasks import CmdTask, LLMTask, pipeline

    lint = CmdTask("lint", cmd="npm run lint", on_fail="fix", repos=["web-app"])
    audit = CmdTask("audit", cmd="npm audit --audit-level=high", on_fail="warn")
    changelog = LLMTask("changelog", message="Add a CHANGELOG.md entry for {key}: {title}.")
    e2e = CmdTask("e2e", cmd="npm run e2e", hook="manual")

    lint >> changelog          # changelog only runs if lint passed
    pipeline.add(lint, audit, changelog, e2e)

Hooks (where in the job a task runs):
    after_workspace  after the worktree and setup command are ready
    after_agent      right after the agent's first pass, before tests
    after_checks     after tests pass (the usual place for lint, audits, docs)
    before_publish   after you approve, before the push
    after_publish    after the PR exists (notify, deploy a preview, …)
    manual           only when you run it from the dashboard or `alchemica step`

Commands run in the job's worktree with job details in the environment
(ALCHEMICA_KEY, ALCHEMICA_TITLE, ALCHEMICA_REPO, ALCHEMICA_BRANCH, ALCHEMICA_BASE,
ALCHEMICA_WORKSPACE, ALCHEMICA_JOB, ALCHEMICA_PR_URL). LLM task messages are formatted with
the same fields as {key}, {title}, {repo}, … and run in the agent's session.
"""

from __future__ import annotations

import importlib.util
import string
import sys
from collections.abc import Iterable
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

HOOKS = ("after_workspace", "after_agent", "after_checks", "before_publish", "after_publish", "manual")
ON_FAIL = ("fail", "warn", "fix")


@dataclass
class Task:
    name: str
    hook: str = "after_checks"
    needs: list[str] = field(default_factory=list)
    workspaces: list[str] = field(default_factory=list)  # empty = every workspace
    repos: list[str] = field(default_factory=list)  # "web-app" or "owner/web-app"; empty = every repo
    on_fail: str = "fail"  # fail the job | warn and continue | hand the failure to the agent, then retry
    timeout: int = 1800
    description: str = ""

    def __post_init__(self) -> None:
        if self.hook not in HOOKS:
            raise ValueError(f"Task {self.name!r}: hook must be one of {HOOKS}")
        if self.on_fail not in ON_FAIL:
            raise ValueError(f"Task {self.name!r}: on_fail must be one of {ON_FAIL}")

    @property
    def kind(self) -> str:
        return "task"

    def __rshift__(self, other: "Task") -> "Task":
        """`a >> b`: b runs after a, and only if a succeeded (zrb's upstream/downstream)."""
        if self.name not in other.needs:
            other.needs.append(self.name)
        return other

    def applies(self, workspace: str, repo: str) -> bool:
        if self.workspaces and workspace.lower() not in {w.lower() for w in self.workspaces}:
            return False
        if self.repos:
            name = repo.split("/")[-1].lower()
            return any(r.lower() in (repo.lower(), name) for r in self.repos)
        return True

    def describe(self) -> dict[str, Any]:
        return {
            "name": self.name, "kind": self.kind, "hook": self.hook, "needs": self.needs, "on_fail": self.on_fail,
            "workspaces": self.workspaces, "repos": self.repos, "description": self.description,
        }


@dataclass
class CmdTask(Task):
    cmd: str = ""

    @property
    def kind(self) -> str:
        return "cmd"

    def describe(self) -> dict[str, Any]:
        return super().describe() | {"cmd": self.cmd}


@dataclass
class LLMTask(Task):
    message: str = ""

    @property
    def kind(self) -> str:
        return "llm"

    def render(self, ctx: dict[str, Any]) -> str:
        return string.Formatter().vformat(self.message, (), _Missing(ctx))

    def describe(self) -> dict[str, Any]:
        return super().describe() | {"message": self.message}


class _Missing(dict):
    def __missing__(self, key: str) -> str:
        return "{" + key + "}"


class TaskRegistry:
    def __init__(self) -> None:
        self.tasks: dict[str, Task] = {}

    def add(self, *tasks: Task) -> None:
        for t in tasks:
            self.tasks[t.name] = t

    def clear(self) -> None:
        self.tasks.clear()

    def get(self, name: str) -> Task | None:
        return self.tasks.get(name)

    def for_hook(self, hook: str, workspace: str, repo: str) -> list[Task]:
        """Tasks for this hook, workspace and repo, ordered so dependencies come first."""
        chosen = [t for t in self.tasks.values() if t.hook == hook and t.applies(workspace, repo)]
        return _toposort(chosen)

    def manual(self, workspace: str, repo: str) -> list[Task]:
        return [t for t in self.tasks.values() if t.hook == "manual" and t.applies(workspace, repo)]

    def describe(self) -> list[dict[str, Any]]:
        return [t.describe() for t in self.tasks.values()]


def _toposort(tasks: list[Task]) -> list[Task]:
    by_name = {t.name: t for t in tasks}
    out: list[Task] = []
    state: dict[str, int] = {}

    def visit(t: Task) -> None:
        if state.get(t.name) == 2:
            return
        if state.get(t.name) == 1:
            raise ValueError(f"Task dependency cycle at {t.name!r}")
        state[t.name] = 1
        for dep in t.needs:
            if dep in by_name:
                visit(by_name[dep])
        state[t.name] = 2
        out.append(t)

    for t in tasks:
        visit(t)
    return out


# The registry `alchemica_init.py` files add to (like zrb's `cli.add_task`).
pipeline = TaskRegistry()


def from_toml(entries: Iterable[dict[str, Any]]) -> list[Task]:
    tasks: list[Task] = []
    for e in entries:
        common = {
            k: e[k] for k in ("name", "hook", "needs", "workspaces", "repos", "on_fail", "timeout", "description") if k in e
        }
        if "cmd" in e:
            tasks.append(CmdTask(cmd=e["cmd"], **common))
        elif "message" in e:
            tasks.append(LLMTask(message=e["message"], **common))
        else:
            raise ValueError(f"Task {e.get('name')!r} needs either `cmd` or `message`.")
    return tasks


def load_tasks(toml_entries: Iterable[dict[str, Any]], init_file: Path | None) -> TaskRegistry:
    """Build the registry from `[[tasks]]` plus an optional trusted `alchemica_init.py`.

    The init file is only read from next to your config (never from a target repo the agent
    can edit), because it runs inside the alchemica process.
    """
    pipeline.clear()
    pipeline.add(*from_toml(toml_entries))
    if init_file and init_file.is_file():
        spec = importlib.util.spec_from_file_location("alchemica_init", init_file)
        assert spec and spec.loader
        module = importlib.util.module_from_spec(spec)
        sys.modules["alchemica_init"] = module
        spec.loader.exec_module(module)
    for t in pipeline.tasks.values():
        unknown = [d for d in t.needs if d not in pipeline.tasks]
        if unknown:
            raise ValueError(f"Task {t.name!r} needs unknown task(s): {unknown}")
    registry = TaskRegistry()
    registry.add(*pipeline.tasks.values())
    return registry
