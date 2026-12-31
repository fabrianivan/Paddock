"""Monthly budgets: where limits come from, and the three places they stop spending."""

from __future__ import annotations

import time
from pathlib import Path

import httpx
import pytest
from fastapi.testclient import TestClient

from alchemica.agent import AgentOutcome, DryRunBackend
from alchemica.budgets import Budget, Budgets, month_bounds
from alchemica.config import BudgetConfig, Settings
from alchemica.db import usage
from alchemica.llm_proxy import create_proxy_app
from alchemica.models import JobSpec
from alchemica.pipeline import OverBudget
from alchemica.server import create_app, current_principal
from alchemica.store import Store

from .conftest import make_manager
from .test_access import two_companies  # noqa: F401 - a fixture
from .test_llm_proxy import COST, Upstream, call

H = {"X-Alchemica": "1"}


def spend(store: Store, user: str, workspace: str, cost: float, at: float | None = None) -> None:
    with store.engine.begin() as conn:
        conn.execute(usage.insert().values(job_id="x", key_id="k", user_id=user, workspace=workspace, model="claude-opus-5-5",
                                           cost_usd=cost, at=at if at is not None else time.time()))


def test_months_are_calendar_months_in_utc() -> None:
    start, end, label = month_bounds("2028-02")
    assert label == "2028-02" and (end - start) == 29 * 86400  # a leap year
    start, end, _ = month_bounds("2026-12")
    assert month_bounds(now=end - 1)[2] == "2026-12" and month_bounds(now=end)[2] == "2027-01"
    for bad in ("2026-13", "26-01", "soon"):
        with pytest.raises(ValueError):
            month_bounds(bad)


def test_limits_come_from_admins_then_config_then_defaults(tmp_path: Path) -> None:
    s = Settings(home=tmp_path, budgets=BudgetConfig(person_monthly_usd=50, company_monthly_usd=200,
                                                     companies={"acme": 300}, people={"alice@alchemica.test": 80}))
    store = Store(tmp_path / "b.db")
    b = Budgets(s, store)
    assert b.limit("person:bob", "bob@alchemica.test") == (50, "default")
    assert b.limit("person:alice", "Alice@alchemica.test") == (80, "config")
    assert b.limit("company:acme") == (300, "config") and b.limit("company:alchemica") == (200, "default")
    assert b.limit("group") == (0, "default")  # 0 = no limit
    store.set_budget("person:alice", 0, "gina")  # an admin lifts Alice's limit
    store.set_budget("group", 1000, "gina")
    assert b.limit("person:alice", "alice@alchemica.test") == (0, "admin") and b.limit("group") == (1000, "admin")

    start, _, _ = month_bounds()
    spend(store, "alice", "acme", 250)
    spend(store, "alice", "acme", 999, at=start - 60)  # last month doesn't count
    acme = b.budget("company:acme")
    assert acme.spent_usd == 250 and acme.state == "warn" and acme.to_dict()["remaining_usd"] == 50
    assert b.budget("person:alice").state == "none"
    assert Budget("group", "x", 10, 10, "admin").state == "over"


async def test_used_up_budgets_refuse_new_work(two_companies, alice, bob) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    store = mgr.store
    spend(store, "alice", "acme", 1.5)
    store.set_budget("person:alice", 1, "gina")

    with pytest.raises(OverBudget, match=r"Your monthly budget \(\$1.00 a month\) is used up: \$1.50 spent"):
        await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"), by=bob)  # Bob has his own budget
    await mgr.wait(job["id"])

    store.clear_budget("person:alice")
    store.set_budget("company:acme", 1, "gina")  # now Acme as a whole is out
    with pytest.raises(OverBudget, match="Acme's monthly budget"):
        await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    ok = await mgr.submit(JobSpec(source="jira", ref="WEB-1"), by=alice)  # her work for another company goes on
    await mgr.wait(ok["id"])
    assert store.get_job(ok["id"])["status"] == "awaiting_approval"

    store.set_budget("group", 2, "gina")  # 1.5 (Acme) + nothing else yet... then Bob's spend tips the group over
    spend(store, "bob", "alchemica", 0.6)
    with pytest.raises(OverBudget, match="The group's monthly budget"):
        await mgr.retry(job["id"], by=bob) if store.get_job(job["id"])["status"] == "failed" else await mgr.follow_up(job["id"], "more", by=bob)

    refusals = store.audit_log(action="budget.refused")
    assert [r["detail"]["scope"] for r in refusals] == ["group", "company:acme", "person:alice"]
    assert refusals[-1]["actor_id"] == "alice" and refusals[-1]["detail"]["limit_usd"] == 1


def test_the_api_answers_402(two_companies, alice) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    mgr.store.set_budget("person:alice", 5, "gina")
    spend(mgr.store, "alice", "acme", 4.5)
    app = create_app(s, manager=mgr)
    app.dependency_overrides[current_principal] = lambda: alice
    with TestClient(app) as c:
        me = c.get("/api/me").json()
        assert me["is_admin"] is False
        assert me["budgets"] == [{"scope": "person:alice", "label": "Your monthly budget", "limit_usd": 5.0, "spent_usd": 4.5,
                                  "remaining_usd": 0.5, "state": "warn", "source": "admin"}]
        spend(mgr.store, "alice", "acme", 1)
        r = c.post("/api/jobs", json={"source": "jira", "ref": "OPS-7", "workspace": "acme"}, headers=H)
        assert r.status_code == 402 and r.json()["over_budget"] is True and "Your monthly budget" in r.json()["error"]
        assert c.get("/api/me").json()["budgets"][0]["state"] == "over"


async def test_a_job_queued_before_the_limit_stops_before_the_agent(two_companies, alice, monkeypatch) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    calls = {"n": 0}
    real = mgr.budgets.exceeded

    def exceeded(user_id, workspace, email=None):
        calls["n"] += 1
        if calls["n"] == 1:
            return real(user_id, workspace, email)  # at submit: fine
        return Budget("company:acme", "Acme's monthly budget", 10, 10.2, "admin")  # by the time it runs: used up

    monkeypatch.setattr(mgr.budgets, "exceeded", exceeded)
    job = await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    await mgr.wait(job["id"])
    j = mgr.store.get_job(job["id"])
    assert j["status"] == "failed" and "Acme's monthly budget ($10.00 a month) is used up" in j["error"]
    assert "agent.init" not in {e["type"] for e in mgr.store.events(job["id"])}


async def test_personal_mode_records_what_the_agent_reported(two_companies, alice) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)

    class Pricy(DryRunBackend):
        async def run(self, *a, **kw) -> AgentOutcome:
            out = await super().run(*a, **kw)
            out.cost_usd = 0.42
            return out

    mgr.backend_factory = lambda: Pricy(delay=0)
    job = await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    await mgr.wait(job["id"])
    start, end, _ = month_bounds()
    assert mgr.store.spent(start, end, user_id="alice", workspaces=["acme"]) == pytest.approx(0.42)
    assert mgr.store.get_job(job["id"])["cost_usd"] == pytest.approx(0.42)


def test_the_llm_proxy_stops_calls_once_a_monthly_budget_is_used(tmp_path: Path) -> None:
    store = Store(tmp_path / "proxy.db")
    upstream = Upstream()
    s = Settings(home=tmp_path, budgets=BudgetConfig(company_monthly_usd=0.01))
    app = create_proxy_app(store, "sk-ant-real", transport=httpx.MockTransport(upstream.handler), budgets=Budgets(s, store))
    key = store.create_job_key("job1", "alice", "acme", budget_usd=5.0)  # the job's own limit is far away
    with TestClient(app) as c:
        assert call(c, key).status_code == 200  # spends COST (> $0.01)
        for _ in range(2):
            r = call(c, key)
            assert r.status_code == 403 and r.json()["error"]["type"] == "permission_error"
            assert r.json()["error"]["message"].startswith("alchemica: acme's monthly budget ($0.01 a month) is used up")  # no [[workspaces]] here: the id
        assert c.post("/v1/messages/count_tokens", headers={"x-api-key": key}, json={"model": "m", "messages": []}).status_code == 200
    assert len(upstream.seen) == 2  # the refused calls never reached Anthropic
    assert store.spent(0, user_id="alice") == pytest.approx(COST)
    refused = store.audit_log(action="budget.refused")
    assert len(refused) == 1 and refused[0]["target"] == "job1" and refused[0]["actor_id"] is None  # logged once, not per call
