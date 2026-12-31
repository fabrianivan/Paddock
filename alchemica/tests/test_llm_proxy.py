"""The LLM proxy: job keys in, the real key out; usage metered and capped per job."""

from __future__ import annotations

import json
from pathlib import Path

import httpx
import pytest
from fastapi.testclient import TestClient

from alchemica.llm_proxy import create_proxy_app
from alchemica.pricing import FALLBACK, price_for
from alchemica.store import Store

USAGE = {"input_tokens": 1000, "output_tokens": 500, "cache_read_input_tokens": 2000, "cache_creation_input_tokens": 0}
COST = (1000 * 4 + 500 * 20 + 2000 * 0.20) / 1_000_000  # claude-opus-5-5


def sse() -> bytes:
    events = [
        {"type": "message_start", "message": {"id": "m1", "model": "claude-opus-5-5", "usage": {**USAGE, "output_tokens": 1}}},
        {"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": "hi"}},
        {"type": "message_delta", "delta": {"stop_reason": "end_turn"}, "usage": {"output_tokens": 500}},
        {"type": "message_stop"},
    ]
    return b"".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n".encode() for e in events)


class Upstream:
    def __init__(self) -> None:
        self.seen: list[httpx.Request] = []
        self.status = 200

    def handler(self, req: httpx.Request) -> httpx.Response:
        self.seen.append(req)
        if self.status != 200:
            return httpx.Response(self.status, json={"type": "error", "error": {"type": "rate_limit_error", "message": "slow down"}})
        if req.url.path == "/v1/models":
            return httpx.Response(200, json={"data": [{"id": "claude-opus-5-5"}]})
        if req.url.path == "/v1/messages/count_tokens":
            return httpx.Response(200, json={"input_tokens": 42})
        body = json.loads(req.content)
        if body.get("stream"):
            return httpx.Response(200, content=sse(), headers={"content-type": "text/event-stream", "request-id": "req_1"})
        return httpx.Response(200, json={"id": "m1", "model": body["model"], "content": [{"type": "text", "text": "hi"}], "usage": USAGE},
                              headers={"request-id": "req_2"})


@pytest.fixture
def proxy(tmp_path: Path):
    store = Store(tmp_path / "proxy.db")
    upstream = Upstream()
    app = create_proxy_app(store, "sk-ant-real-group-key", transport=httpx.MockTransport(upstream.handler))
    key = store.create_job_key("job1", "alice", "acme", budget_usd=0.02)
    with TestClient(app) as c:
        yield c, store, upstream, key


def call(c: TestClient, key: str, **body):
    return c.post("/v1/messages", headers={"x-api-key": key, "anthropic-version": "2023-06-01"},
                  json={"model": "claude-opus-5-5", "max_tokens": 100, "messages": [{"role": "user", "content": "hi"}], **body})


def test_forwards_with_the_real_key_and_meters(proxy) -> None:
    c, store, upstream, key = proxy
    r = call(c, key)
    assert r.status_code == 200 and r.json()["content"][0]["text"] == "hi" and r.headers["request-id"] == "req_2"
    sent = upstream.seen[-1]
    assert sent.headers["x-api-key"] == "sk-ant-real-group-key" and key not in str(sent.headers)
    assert sent.headers["anthropic-version"] == "2023-06-01"
    assert store.job_spent("job1") == pytest.approx(COST)


def test_streams_through_and_meters_the_stream(proxy) -> None:
    c, store, _, key = proxy
    r = call(c, key, stream=True)
    assert r.status_code == 200 and r.content == sse()
    assert store.job_spent("job1") == pytest.approx(COST)  # output from message_delta (500), not message_start (1)


def test_job_budget_stops_further_calls(proxy) -> None:
    c, store, _, key = proxy
    assert call(c, key).status_code == 200
    assert call(c, key, stream=True).status_code == 200  # 0.0288 spent, over the 0.02 limit now
    r = call(c, key)
    assert r.status_code == 403 and r.json()["error"]["type"] == "permission_error" and "spending limit" in r.json()["error"]["message"]
    assert store.job_spent("job1") == pytest.approx(2 * COST)


def test_only_live_job_keys_and_allowed_endpoints(proxy) -> None:
    c, store, upstream, key = proxy
    assert call(c, "sk-ant-real-group-key").status_code == 401  # not a job key
    assert call(c, "").status_code == 401
    assert c.post("/v1/messages", headers={"authorization": f"Bearer {key}"},
                  json={"model": "claude-opus-5-5", "messages": []}).status_code == 200  # Bearer works too
    assert c.post("/v1/files", headers={"x-api-key": key}, json={}).status_code == 404
    assert c.get("/v1/models", headers={"x-api-key": key}).status_code == 200
    assert c.post("/v1/messages/count_tokens", headers={"x-api-key": key}, json={"model": "claude-opus-5-5", "messages": []}).json() == {"input_tokens": 42}
    store.revoke_job_keys("job1")
    assert call(c, key).status_code == 401


def test_upstream_errors_pass_through_unmetered(proxy) -> None:
    c, store, upstream, key = proxy
    upstream.status = 429
    assert call(c, key).status_code == 429 and call(c, key, stream=True).status_code == 429
    assert store.job_spent("job1") == 0


def test_pricing() -> None:
    assert price_for("claude-opus-5-5").cost({"input": 1_000_000, "output": 1_000_000}) == pytest.approx(24.0)
    assert price_for("claude-sonnet-5-5").cost({"cache_write": 1_000_000}) == pytest.approx(2.5)  # 1.25x input
    assert price_for("claude-haiku-5-5").cost({"cache_read": 1_000_000}) == pytest.approx(0.01)  # 0.1x input
    assert price_for("claude-opus-5-5-fast") == price_for("claude-opus-5-5")
    assert price_for("some-new-model") == FALLBACK
