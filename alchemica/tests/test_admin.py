"""The admin page's API and the audit log: who sees what, who changes budgets, what gets logged."""

from __future__ import annotations

import time

from fastapi.testclient import TestClient

from alchemica.budgets import month_bounds
from alchemica.models import JobSpec
from alchemica.server import create_app, current_principal

from .conftest import make_manager
from .test_access import two_companies  # noqa: F401 - a fixture
from .test_budgets import spend
from .test_sso import client, group_settings, idp, sign_in  # noqa: F401 - fixtures

H = {"X-Alchemica": "1"}
ADMIN_GETS = ("/api/admin/summary", "/api/admin/people", "/api/admin/jobs", "/api/admin/audit")


async def test_admin_views_by_role(two_companies, alice, bob, acme_admin, group_admin) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    acme_job = await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    web_job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"), by=bob)
    for j in (acme_job, web_job):
        await mgr.wait(j["id"])
    for who in (alice, bob):
        mgr.store.ensure_user(who.user_id, who.email, who.name)
    spend(mgr.store, "alice", "acme", 3.0)
    spend(mgr.store, "alice", "alchemica", 1.0)  # Alice's work elsewhere: not Acme's business
    spend(mgr.store, "bob", "alchemica", 2.0)
    spend(mgr.store, "bob", "alchemica", 50.0, at=month_bounds()[0] - 10)  # last month

    app = create_app(s, manager=mgr)
    who = {"p": bob}
    app.dependency_overrides[current_principal] = lambda: who["p"]
    with TestClient(app) as c:
        for path in ADMIN_GETS:  # a member is no admin
            assert c.get(path).status_code == 403, path
        assert c.put("/api/admin/budgets", json={"scope": "group", "monthly_usd": 1}, headers=H).status_code == 403

        who["p"] = group_admin
        assert c.get("/api/me").json()["is_admin"] is True
        sm = c.get("/api/admin/summary").json()
        assert sm["total_usd"] == 6.0 and sm["is_group_admin"] and sm["group"]["state"] == "none"
        assert {x["id"]: x["spent_usd"] for x in sm["companies"]} == {"alchemica": 3.0, "acme": 3.0}
        assert [(x["id"], x["spent_usd"]) for x in sm["people"]] == [("alice", 4.0), ("bob", 2.0)]
        assert "budget" in sm["people"][0] and sm["models"][0]["model"] == "claude-opus-5-5"
        assert sum(d["spent_usd"] for d in sm["daily"]) == 6.0 and sm["daily"][0]["date"].endswith("-01")
        assert c.get(f"/api/admin/summary?month={time.strftime('%Y')}-13").status_code == 400
        assert {j["id"] for j in c.get("/api/admin/jobs").json()} == {acme_job["id"], web_job["id"]}
        assert c.get("/api/admin/jobs?owner=bob").json()[0]["owner"] == {"id": "bob", "name": "Bob", "email": "bob@alchemica.test"}

        # only group admins set budgets; every change is logged
        r = c.put("/api/admin/budgets", json={"scope": "company:ACME", "monthly_usd": 300}, headers=H)
        assert r.status_code == 200 and r.json()["source"] == "admin" and r.json()["limit_usd"] == 300
        assert c.put("/api/admin/budgets", json={"scope": "person:alice", "monthly_usd": 2.5}, headers=H).json()["state"] == "over"
        assert c.put("/api/admin/budgets", json={"scope": "person:alice", "monthly_usd": None}, headers=H).json()["source"] == "default"
        for bad, code in (({"scope": "planet", "monthly_usd": 1}, 400), ({"scope": "company:nope", "monthly_usd": 1}, 404),
                          ({"scope": "person:nobody", "monthly_usd": 1}, 404), ({"scope": "group", "monthly_usd": -5}, 400)):
            assert c.put("/api/admin/budgets", json=bad, headers=H).status_code == code, bad
        changes = [(e["action"], e["target"], e["detail"]) for e in c.get("/api/admin/audit?action=budget").json()["entries"]]
        assert changes == [("budget.clear", "person:alice", {"was": 2.5}), ("budget.set", "person:alice", {"was": None, "now": 2.5}),
                           ("budget.set", "company:acme", {"was": None, "now": 300.0})]

        # a company admin sees only their company: its spend, its jobs, its log
        who["p"] = acme_admin
        sm = c.get("/api/admin/summary").json()
        assert sm["group"] is None and sm["can_edit_budgets"] is False and sm["total_usd"] == 3.0
        assert [x["id"] for x in sm["companies"]] == ["acme"] and sm["companies"][0]["budget"]["limit_usd"] == 300
        assert sm["people"] == [{"id": "alice", "name": "Alice", "email": "alice@alchemica.test", "spent_usd": 3.0, "calls": 1}]
        assert [j["id"] for j in c.get("/api/admin/jobs").json()] == [acme_job["id"]]
        assert c.get("/api/admin/jobs?workspace=alchemica").status_code == 404
        entries = c.get("/api/admin/audit").json()["entries"]
        assert entries and {e["workspace"] for e in entries} == {"acme"}
        assert ("job.submit", acme_job["id"]) in {(e["action"], e["target"]) for e in entries}
        assert c.get("/api/admin/audit?workspace=alchemica").status_code == 404
        assert c.put("/api/admin/budgets", json={"scope": "company:acme", "monthly_usd": 1e6}, headers=H).status_code == 403


async def test_job_actions_and_refusals_are_logged(two_companies, alice, bob, acme_admin) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    job = await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    await mgr.wait(job["id"])
    try:
        await mgr.approve(job["id"], by=acme_admin)  # a company admin may not push as Alice
    except Exception:  # noqa: BLE001
        pass
    await mgr.approve(job["id"], by=alice)
    await mgr.wait(job["id"])
    log = [(e["action"], e["actor_id"]) for e in reversed(mgr.store.audit_log())]
    assert log == [("job.submit", "alice"), ("access.denied", "carol"), ("job.approve", "alice"), ("job.published", None)]
    published = mgr.store.audit_log(action="job.published")[0]
    assert published["detail"]["owner"] == "alice" and published["detail"]["branch"].startswith("alchemica/")


def test_audit_entries_are_pruned_after_the_retention_period(two_companies) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    s.audit_retention_days = 30
    mgr = make_manager(s, jiras, gh)
    mgr.store.audit(None, "old.thing")
    mgr.store.audit(None, "new.thing")
    with mgr.store.engine.begin() as conn:
        from alchemica.db import audit

        conn.execute(audit.update().where(audit.c.action == "old.thing").values(at=time.time() - 31 * 86400))
    mgr._prune_audit()
    assert [e["action"] for e in mgr.store.audit_log()] == ["new.thing"]


def test_group_mode_sign_ins_people_and_the_admin_page(group_settings, idp) -> None:  # noqa: F811
    s = group_settings
    with client(s, idp) as c:
        assert sign_in(c, idp, "mallory@elsewhere.test").status_code == 403  # refused: logged with the email it tried
        assert sign_in(c, idp, "alice@alchemica.test").status_code == 302
        assert c.get("/admin", follow_redirects=False).headers["location"] == "/"  # not an admin
        assert c.get("/api/admin/people").status_code == 403
        c.post("/auth/logout", headers=H)
        assert c.get("/admin", follow_redirects=False).headers["location"].startswith("/auth/login")

        assert sign_in(c, idp, "carol@acme.test").status_code == 302  # Acme admin (by config)
        page = c.get("/admin")
        assert page.status_code == 200 and 'id="root"' in page.text and page.headers["cache-control"] == "no-store"
        assert c.get("/admin/people").status_code == 200
        people = c.get("/api/admin/people").json()
        assert [(p["email"], p["roles"]) for p in people] == [("carol@acme.test", {"acme": "admin"})]  # Alice isn't in Acme
        assert "budget" not in people[0]
        assert c.get("/api/admin/audit").json()["entries"] == []  # sign-ins aren't about a company

        assert sign_in(c, idp, "gina@alchemica.test").status_code == 302  # group admin
        people = {p["email"]: p for p in c.get("/api/admin/people").json()}
        assert set(people) == {"alice@alchemica.test", "carol@acme.test", "gina@alchemica.test"}
        assert people["gina@alchemica.test"]["is_group_admin"] and people["alice@alchemica.test"]["roles"] == {"alchemica": "member"}
        assert people["alice@alchemica.test"]["budget"]["state"] == "none" and people["alice@alchemica.test"]["last_login_at"]
        log = [(e["action"], e["actor"]["email"]) for e in reversed(c.get("/api/admin/audit").json()["entries"])]
        assert log == [("auth.refused", "mallory@elsewhere.test"), ("auth.sign_in", "alice@alchemica.test"),
                       ("auth.sign_out", "alice@alchemica.test"), ("auth.sign_in", "carol@acme.test"), ("auth.sign_in", "gina@alchemica.test")]
        assert c.get("/api/admin/audit?limit=2").json()["next_before"] is not None
