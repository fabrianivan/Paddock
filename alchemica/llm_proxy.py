"""The LLM proxy: job containers talk to Claude through here, never with the real key.

Each job container gets a throwaway key (`alc-job-…`) with a spending limit. The proxy:
- accepts only live job keys, and only the Messages, token-counting and Models endpoints;
- swaps in the group's real Anthropic API key (which never enters a container);
- reads token usage from every response (streamed or not), prices it, and records it
  against the job, its owner and its company;
- refuses further calls once the job's limit is reached, or a monthly budget it counts against
  (its owner's, its company's, the group's) is used up, so the agent stops cleanly.

Run it with `alchemica llm-proxy` on the job network (ANTHROPIC_API_KEY set for it only).
"""

from __future__ import annotations

import json
import logging
from collections.abc import AsyncIterator
from typing import Any

import httpx
from contextlib import asynccontextmanager

from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, Response, StreamingResponse

from .budgets import Budgets
from .pricing import Price, price_for
from .store import Store

log = logging.getLogger("alchemica.llm_proxy")

ALLOWED = {("POST", "messages"), ("POST", "messages/count_tokens"), ("GET", "models")}
FORWARD_HEADERS = ("anthropic-version", "anthropic-beta", "content-type", "accept")


def _error(status: int, kind: str, message: str) -> JSONResponse:
    return JSONResponse({"type": "error", "error": {"type": kind, "message": message}}, status_code=status)


def _tokens(usage: dict[str, Any]) -> dict[str, int]:
    return {
        "input": int(usage.get("input_tokens") or 0),
        "output": int(usage.get("output_tokens") or 0),
        "cache_write": int(usage.get("cache_creation_input_tokens") or 0),
        "cache_read": int(usage.get("cache_read_input_tokens") or 0),
    }


def create_proxy_app(
    store: Store,
    api_key: str,
    upstream: str = "https://api.anthropic.com",
    transport: httpx.AsyncBaseTransport | None = None,
    prices: dict[str, Price] | None = None,
    budgets: Budgets | None = None,
) -> FastAPI:
    if not api_key:
        raise ValueError("The LLM proxy needs the group's ANTHROPIC_API_KEY.")
    client = httpx.AsyncClient(base_url=upstream, transport=transport, timeout=httpx.Timeout(600, connect=15))

    @asynccontextmanager
    async def lifespan(_: FastAPI):
        yield
        await client.aclose()

    app = FastAPI(title="alchemica llm-proxy", docs_url=None, redoc_url=None, lifespan=lifespan)
    refused: set[tuple[str, str]] = set()  # (job, scope) already written to the audit log

    def record(key_row: dict[str, Any], model: str, usage: dict[str, Any]) -> None:
        tokens = _tokens(usage)
        if any(tokens.values()):
            cost = price_for(model, prices).cost(tokens)
            store.record_usage(key_row, model, tokens, cost)
            log.info("job %s %s %s $%.4f", key_row["job_id"], model, tokens, cost)

    @app.get("/health")
    async def health() -> dict[str, bool]:
        return {"ok": True}

    @app.api_route("/v1/{path:path}", methods=["GET", "POST"])
    async def forward(path: str, request: Request):
        auth = request.headers.get("authorization", "")
        key = request.headers.get("x-api-key") or (auth[7:] if auth.lower().startswith("bearer ") else "")
        key_row = store.job_key(key)
        if key_row is None:
            return _error(401, "authentication_error", "Not a live alchemica job key.")
        endpoint = "models" if path.startswith("models") else path
        if (request.method, endpoint) not in ALLOWED:
            return _error(404, "not_found_error", f"alchemica's proxy doesn't forward /v1/{path}.")
        if key_row["spent_usd"] >= key_row["budget_usd"]:
            return _error(403, "permission_error",
                          f"alchemica: this job reached its spending limit (${key_row['budget_usd']:.2f}). Ask for a follow-up to continue.")
        if budgets is not None and endpoint == "messages":
            over = budgets.exceeded(key_row["user_id"], key_row["workspace"])
            if over is not None:
                if (key_row["job_id"], over.scope) not in refused:
                    refused.add((key_row["job_id"], over.scope))
                    store.audit(None, "budget.refused", key_row["workspace"], key_row["job_id"],
                                {"scope": over.scope, "limit_usd": over.limit_usd, "spent_usd": round(over.spent_usd, 4), "owner": key_row["user_id"]})
                return _error(403, "permission_error", f"alchemica: {over.refusal()}")

        headers = {h: request.headers[h] for h in FORWARD_HEADERS if h in request.headers}
        headers["x-api-key"] = api_key
        body = await request.body()
        params = dict(request.query_params)
        payload: dict[str, Any] = {}
        if body:
            try:
                payload = json.loads(body)
            except ValueError:
                return _error(400, "invalid_request_error", "Request body must be JSON.")
        model = str(payload.get("model", "unknown"))

        if path != "messages" or not payload.get("stream"):
            r = await client.request(request.method, f"/v1/{path}", content=body, headers=headers, params=params)
            if path == "messages" and r.status_code == 200:
                data = r.json()
                record(key_row, data.get("model", model), data.get("usage") or {})
            return Response(r.content, status_code=r.status_code, media_type=r.headers.get("content-type"),
                            headers={k: v for k, v in r.headers.items() if k == "request-id"})

        upstream_req = client.build_request("POST", "/v1/messages", content=body, headers=headers, params=params)
        r = await client.send(upstream_req, stream=True)
        if r.status_code != 200:
            content = await r.aread()
            await r.aclose()
            return Response(content, status_code=r.status_code, media_type=r.headers.get("content-type"))

        async def relay() -> AsyncIterator[bytes]:
            usage: dict[str, Any] = {}
            seen_model = model
            buffer = b""
            try:
                async for chunk in r.aiter_bytes():  # decoded: we don't forward content-encoding
                    yield chunk
                    buffer += chunk
                    while b"\n" in buffer:
                        line, buffer = buffer.split(b"\n", 1)
                        if not line.startswith(b"data:"):
                            continue
                        try:
                            event = json.loads(line[5:].strip() or b"{}")
                        except ValueError:
                            continue
                        if event.get("type") == "message_start":
                            message = event.get("message") or {}
                            seen_model = message.get("model", seen_model)
                            usage.update(message.get("usage") or {})
                        elif event.get("type") == "message_delta":
                            usage.update({k: v for k, v in (event.get("usage") or {}).items() if v is not None})
            finally:
                await r.aclose()
                record(key_row, seen_model, usage)  # even if the client hung up mid-stream

        return StreamingResponse(relay(), status_code=200, media_type="text/event-stream",
                                 headers={k: v for k, v in r.headers.items() if k == "request-id"})

    return app
