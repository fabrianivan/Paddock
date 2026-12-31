"""Runs inside a job container: one agent run.

Reads a JSON envelope on stdin ({prompt, ctx, agent, resume}), runs the agent in the job's
checkout (/work), and writes one JSON object per line on stdout: agent events, then
{"type": "outcome", ...}. The container holds no secrets: its Claude key is the job's
throwaway key, used through the LLM proxy.

    docker exec -i alchemica-job-<id> python -m alchemica.runner < envelope.json
"""

from __future__ import annotations

import asyncio
import json
import os
import sys
from dataclasses import asdict
from pathlib import Path
from typing import Any

from .agent import AgentContext, make_backend
from .config import AgentConfig


def main() -> int:
    out = sys.stdout

    def write(obj: dict[str, Any]) -> None:
        out.write(json.dumps(obj, default=str) + "\n")
        out.flush()

    try:
        envelope = json.loads(sys.stdin.readline() or "{}")
        cfg = AgentConfig(**{k: v for k, v in (envelope.get("agent") or {}).items() if k in AgentConfig.__dataclass_fields__})
        ctx = AgentContext(**envelope["ctx"])
        workdir = Path(os.environ.get("ALCHEMICA_WORKDIR", "/work"))
    except (ValueError, KeyError, TypeError) as e:
        write({"type": "error", "data": {"message": f"bad envelope: {e}"}})
        return 2

    async def emit(type_: str, data: dict[str, Any]) -> None:
        write({"type": type_, "data": data})

    async def go() -> Any:
        backend = make_backend(cfg, ctx.org)
        return await backend.run(envelope.get("prompt", ""), workdir, ctx, emit, resume=envelope.get("resume"))

    try:
        outcome = asyncio.run(go())
    except Exception as e:  # noqa: BLE001 - report, don't hang
        write({"type": "error", "data": {"message": str(e)[:4000]}})
        return 1
    write({"type": "outcome", "data": asdict(outcome)})
    return 0


if __name__ == "__main__":
    sys.exit(main())
