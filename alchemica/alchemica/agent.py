"""The coding agent: Claude (via the Claude Agent SDK) working inside a job's git worktree.

Every tool call passes through `ToolPolicy`, which keeps the agent inside its worktree and
blocks outward-facing commands (push, publish, deploy). Everything the agent does is turned
into job events so the dashboard can show it live.
"""

from __future__ import annotations

import asyncio
import json
import re
from collections import deque
from collections.abc import Awaitable, Callable
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Protocol

from .config import AgentConfig

Emit = Callable[[str, dict[str, Any]], Awaitable[None]]

SYSTEM_APPEND = """\
You are alchemica, the autonomous coding agent of the {org} engineering organization.
You are working unattended in a dedicated git worktree of `{repo}` on branch `{branch}`
(based on `{base}`). A human reviews your work in the alchemica dashboard before anything
is pushed or a pull request is opened.

Ground rules:
- Stay inside the current working directory.
- Never push, open pull requests, change git remotes, publish packages, or deploy. alchemica
  does the push and PR after review; those commands are blocked.
- Before changing code, read the repo's conventions (CLAUDE.md, AGENTS.md, CONTRIBUTING, README)
  and the code around the change. Match the existing style.
- Make focused changes for this work item only. Commit as you go with clear messages that
  start with `{key}` when there is a ticket key.
- Run the relevant tests, linters, or build for what you changed, and fix failures you caused.
- If the work item is ambiguous, take the smallest reasonable interpretation and list the
  assumptions. If it cannot be done here (wrong repo, missing access), stop and say why.
- Finish with a Markdown summary for the pull request: what changed and why, how you tested
  it, and assumptions or open questions for the reviewer.
{extra}"""


@dataclass
class AgentContext:
    org: str
    repo: str
    branch: str
    base: str
    key: str


@dataclass
class AgentOutcome:
    session_id: str | None
    result: str
    cost_usd: float
    turns: int
    is_error: bool
    subtype: str


class AgentBackend(Protocol):
    async def run(self, prompt: str, cwd: Path, ctx: AgentContext, emit: Emit, resume: str | None = None) -> AgentOutcome: ...

    async def interrupt(self) -> None: ...


# ---- tool policy -------------------------------------------------------------------------

WRITE_TOOLS = {"Write", "Edit", "MultiEdit", "NotebookEdit"}
WEB_TOOLS = {"WebFetch", "WebSearch"}


class ToolPolicy:
    """Decides whether the agent may run a tool call. Returns (allowed, reason)."""

    def __init__(self, cwd: Path, cfg: AgentConfig):
        self.cwd = cwd.resolve()
        self.cfg = cfg
        self.blocked = [re.compile(p) for p in cfg.blocked_commands]

    def check(self, tool: str, tool_input: dict[str, Any]) -> tuple[bool, str]:
        if tool in WRITE_TOOLS:
            path = tool_input.get("file_path") or tool_input.get("notebook_path") or ""
            if not path or not self._inside(path):
                return False, f"{tool} outside the job worktree is not allowed: {path}"
            return True, ""
        if tool == "Bash":
            cmd = str(tool_input.get("command", ""))
            for pat in self.blocked:
                if pat.search(cmd):
                    return False, f"Command blocked by alchemica policy ({pat.pattern}). alchemica pushes and opens the PR itself after human review."
            if tool_input.get("dangerouslyDisableSandbox"):
                return False, "Running outside the sandbox is not allowed."
            return True, ""
        if tool in WEB_TOOLS and not self.cfg.allow_web:
            return False, "Web access is disabled for alchemica agents."
        return True, ""

    def _inside(self, path: str) -> bool:
        p = Path(path)
        p = (self.cwd / p) if not p.is_absolute() else p
        try:
            p.resolve().relative_to(self.cwd)
            return True
        except ValueError:
            return False


# ---- Claude backend ----------------------------------------------------------------------


def _short(value: Any, limit: int) -> str:
    s = value if isinstance(value, str) else json.dumps(value, default=str)
    return s if len(s) <= limit else s[:limit] + f"… (+{len(s) - limit} chars)"


def summarize_tool_input(name: str, tool_input: dict[str, Any], cwd: Path) -> dict[str, Any]:
    def rel(p: str) -> str:
        try:
            return str(Path(p).resolve().relative_to(cwd.resolve()))
        except (ValueError, OSError):
            return p

    if name == "Bash":
        return {"command": _short(tool_input.get("command", ""), 2000), "description": tool_input.get("description", "")}
    if name in ("Read", "Write", "Edit", "MultiEdit", "NotebookEdit"):
        return {"path": rel(tool_input.get("file_path") or tool_input.get("notebook_path") or "")}
    if name in ("Grep", "Glob"):
        return {"pattern": tool_input.get("pattern", ""), "path": rel(tool_input.get("path", "") or ".")}
    if name == "TodoWrite":
        return {"todos": [{"content": t.get("content"), "status": t.get("status")} for t in tool_input.get("todos", [])]}
    if name in ("Task", "Agent"):
        return {"description": tool_input.get("description", ""), "subagent": tool_input.get("subagent_type", "")}
    return {"input": _short(tool_input, 400)}


def _tool_result_text(content: Any) -> str:
    if content is None:
        return ""
    if isinstance(content, str):
        return content
    parts = []
    for c in content:
        if isinstance(c, dict) and c.get("type") == "text":
            parts.append(c.get("text", ""))
        elif isinstance(c, dict):
            parts.append(f"[{c.get('type', 'content')}]")
    return "\n".join(parts)


class ClaudeBackend:
    def __init__(self, cfg: AgentConfig, org: str):
        self.cfg = cfg
        self.org = org
        self._client: Any = None

    async def interrupt(self) -> None:
        if self._client is not None:
            try:
                await self._client.interrupt()
            except Exception:
                pass

    async def run(self, prompt: str, cwd: Path, ctx: AgentContext, emit: Emit, resume: str | None = None) -> AgentOutcome:
        from claude_agent_sdk import (
            AssistantMessage,
            ClaudeAgentOptions,
            ClaudeSDKClient,
            ClaudeSDKError,
            HookMatcher,
            PermissionResultAllow,
            PermissionResultDeny,
            ResultMessage,
            SystemMessage,
            TextBlock,
            ThinkingBlock,
            ToolResultBlock,
            ToolUseBlock,
            UserMessage,
        )

        policy = ToolPolicy(cwd, self.cfg)
        stderr_tail: deque[str] = deque(maxlen=40)

        async def gate(input_data: dict[str, Any], tool_use_id: str | None, context: Any) -> dict[str, Any]:
            ok, reason = policy.check(input_data.get("tool_name", ""), input_data.get("tool_input") or {})
            if not ok:
                await emit("agent.denied", {"tool": input_data.get("tool_name"), "reason": reason})
            return {
                "hookSpecificOutput": {
                    "hookEventName": "PreToolUse",
                    "permissionDecision": "allow" if ok else "deny",
                    "permissionDecisionReason": reason or "allowed by alchemica policy",
                }
            }

        async def can_use_tool(tool: str, tool_input: dict[str, Any], _ctx: Any):
            ok, reason = policy.check(tool, tool_input)
            return PermissionResultAllow() if ok else PermissionResultDeny(message=reason)

        extra = f"\nAdditional organization guidance:\n{self.cfg.extra_instructions}\n" if self.cfg.extra_instructions else ""
        options = ClaudeAgentOptions(
            cwd=str(cwd),
            model=self.cfg.model,
            effort=self.cfg.effort,  # type: ignore[arg-type]
            system_prompt={
                "type": "preset",
                "preset": "claude_code",
                "append": SYSTEM_APPEND.format(
                    org=ctx.org, repo=ctx.repo, branch=ctx.branch, base=ctx.base, key=ctx.key, extra=extra
                ),
            },
            permission_mode="default",
            can_use_tool=can_use_tool,
            hooks={"PreToolUse": [HookMatcher(matcher=None, hooks=[gate])]},
            setting_sources=["project"],  # honour the repo's CLAUDE.md and .claude/ settings
            max_turns=self.cfg.max_turns,
            max_budget_usd=self.cfg.max_budget_usd,
            resume=resume,
            stderr=stderr_tail.append,
            sandbox={"enabled": True, "allowUnsandboxedCommands": False} if self.cfg.os_sandbox else None,
        )

        outcome = AgentOutcome(session_id=resume, result="", cost_usd=0.0, turns=0, is_error=True, subtype="no_result")
        try:
            async with ClaudeSDKClient(options=options) as client:
                self._client = client
                await client.query(prompt)
                async for msg in client.receive_response():
                    sub = bool(getattr(msg, "parent_tool_use_id", None))
                    if isinstance(msg, AssistantMessage):
                        for block in msg.content:
                            if isinstance(block, TextBlock) and block.text.strip():
                                await emit("agent.text", {"text": block.text, "sub": sub})
                            elif isinstance(block, ThinkingBlock) and block.thinking.strip():
                                await emit("agent.thinking", {"text": block.thinking, "sub": sub})
                            elif isinstance(block, ToolUseBlock):
                                await emit(
                                    "agent.tool",
                                    {"id": block.id, "name": block.name, "sub": sub, **summarize_tool_input(block.name, block.input, cwd)},
                                )
                    elif isinstance(msg, UserMessage) and isinstance(msg.content, list):
                        for block in msg.content:
                            if isinstance(block, ToolResultBlock):
                                await emit(
                                    "agent.tool_result",
                                    {"id": block.tool_use_id, "is_error": bool(block.is_error), "output": _short(_tool_result_text(block.content), 3000), "sub": sub},
                                )
                    elif isinstance(msg, ResultMessage):
                        outcome = AgentOutcome(
                            session_id=msg.session_id,
                            result=msg.result or "",
                            cost_usd=msg.total_cost_usd or 0.0,
                            turns=msg.num_turns,
                            is_error=msg.is_error,
                            subtype=msg.subtype,
                        )
                        await emit(
                            "agent.result",
                            {
                                "subtype": msg.subtype,
                                "is_error": msg.is_error,
                                "cost_usd": msg.total_cost_usd,
                                "turns": msg.num_turns,
                                "duration_ms": msg.duration_ms,
                                "result": msg.result,
                            },
                        )
                    elif isinstance(msg, SystemMessage):
                        if msg.subtype == "init":
                            outcome.session_id = msg.data.get("session_id", outcome.session_id)
                            await emit("agent.init", {"model": msg.data.get("model"), "session_id": outcome.session_id})
                        elif hasattr(msg, "task_id") and hasattr(msg, "description"):
                            await emit("agent.task", {"subtype": msg.subtype, "description": getattr(msg, "description", "")})
        except ClaudeSDKError as e:
            tail = "\n".join(stderr_tail)
            raise RuntimeError(f"Claude agent failed: {e}\n{tail}".strip()) from e
        finally:
            self._client = None
        return outcome


# ---- dry-run backend (no LLM) ------------------------------------------------------------


class DryRunBackend:
    """Pretends to be the agent: writes a notes file and narrates. For demos and tests."""

    def __init__(self, delay: float = 0.4):
        self.delay = delay
        self._stop = asyncio.Event()

    async def interrupt(self) -> None:
        self._stop.set()

    async def run(self, prompt: str, cwd: Path, ctx: AgentContext, emit: Emit, resume: str | None = None) -> AgentOutcome:
        session = resume or f"dry-{ctx.branch.replace('/', '-')}"
        await emit("agent.init", {"model": "dry-run", "session_id": session})
        steps = [
            ("agent.text", {"text": f"Dry run: reading the work item and exploring `{ctx.repo}`."}),
            ("agent.tool", {"id": "t1", "name": "TodoWrite", "todos": [
                {"content": "Understand the ticket", "status": "completed"},
                {"content": "Write ALCHEMICA_NOTES.md", "status": "in_progress"},
            ]}),
            ("agent.tool", {"id": "t2", "name": "Write", "path": "ALCHEMICA_NOTES.md"}),
        ]
        for type_, data in steps:
            if self._stop.is_set():
                break
            await emit(type_, data)
            await asyncio.sleep(self.delay)
        notes = cwd / "ALCHEMICA_NOTES.md"
        with notes.open("a") as f:
            f.write(f"## {ctx.key}\n\nDry-run agent received this prompt:\n\n```\n{prompt[:2000]}\n```\n\n")
        await emit("agent.tool_result", {"id": "t2", "is_error": False, "output": f"wrote {notes.name}"})
        summary = f"Dry run for {ctx.key}: added ALCHEMICA_NOTES.md. No model was called."
        await emit("agent.text", {"text": summary})
        await emit("agent.result", {"subtype": "success", "is_error": False, "cost_usd": 0, "turns": 1, "duration_ms": 0, "result": summary})
        return AgentOutcome(session_id=session, result=summary, cost_usd=0.0, turns=1, is_error=False, subtype="success")


def make_backend(cfg: AgentConfig, org: str) -> AgentBackend:
    if cfg.backend == "dry-run":
        return DryRunBackend()
    return ClaudeBackend(cfg, org)
