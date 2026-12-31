"""Drive ClaudeBackend with real claude_agent_sdk message objects (no network, no model calls)."""

from __future__ import annotations

from pathlib import Path
from typing import Any

import claude_agent_sdk as sdk
import pytest

from alchemica.agent import AgentContext, ClaudeBackend
from alchemica.config import AgentConfig


class FakeClient:
    last: "FakeClient"

    def __init__(self, options: Any) -> None:
        self.options = options
        FakeClient.last = self

    async def __aenter__(self) -> "FakeClient":
        return self

    async def __aexit__(self, *exc: Any) -> bool:
        return False

    async def query(self, prompt: str) -> None:
        self.prompt = prompt

    async def interrupt(self) -> None: ...

    async def receive_response(self):
        gate = self.options.hooks["PreToolUse"][0].hooks[0]
        self.push_decision = await gate({"tool_name": "Bash", "tool_input": {"command": "git push origin HEAD"}}, "t0", None)
        self.test_decision = await gate({"tool_name": "Bash", "tool_input": {"command": "npm test"}}, "t1", None)
        yield sdk.SystemMessage(subtype="init", data={"session_id": "sess-1", "model": "claude-opus-5-5"})
        yield sdk.AssistantMessage(
            content=[sdk.TextBlock(text="Looking at the code."), sdk.ToolUseBlock(id="t1", name="Bash", input={"command": "npm test"})],
            model="claude-opus-5-5",
        )
        yield sdk.UserMessage(content=[sdk.ToolResultBlock(tool_use_id="t1", content="12 passing", is_error=False)])
        yield sdk.ResultMessage(
            subtype="success", duration_ms=10, duration_api_ms=5, is_error=False, num_turns=3,
            session_id="sess-1", total_cost_usd=0.12, result="## Summary\nAdded the toggle.",
        )


async def test_claude_backend_maps_sdk_messages(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(sdk, "ClaudeSDKClient", FakeClient)
    events: list[tuple[str, dict[str, Any]]] = []

    async def emit(t: str, d: dict[str, Any]) -> None:
        events.append((t, d))

    ctx = AgentContext(org="code-alchemica", repo="code-alchemica/web-app", branch="alchemica/web-1-x", base="main", key="WEB-1")
    out = await ClaudeBackend(AgentConfig(), "code-alchemica").run("Build WEB-1", tmp_path, ctx, emit, resume=None)

    opts = FakeClient.last.options
    assert opts.model == "claude-opus-5-5" and opts.effort == "high"
    assert opts.cwd == str(tmp_path) and opts.setting_sources == ["project"]
    assert "code-alchemica/web-app" in opts.system_prompt["append"] and "WEB-1" in opts.system_prompt["append"]
    assert FakeClient.last.prompt == "Build WEB-1"

    assert FakeClient.last.push_decision["hookSpecificOutput"]["permissionDecision"] == "deny"
    assert FakeClient.last.test_decision["hookSpecificOutput"]["permissionDecision"] == "allow"

    kinds = [t for t, _ in events]
    assert kinds == ["agent.denied", "agent.init", "agent.text", "agent.tool", "agent.tool_result", "agent.result"]
    assert events[3][1]["command"] == "npm test"
    assert events[4][1]["output"] == "12 passing"
    assert (out.session_id, out.turns, out.cost_usd, out.is_error) == ("sess-1", 3, 0.12, False)
    assert out.result.startswith("## Summary")
