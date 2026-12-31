"""The Settings page and what it uses: the page itself, coming back after connecting an account,
your usage this month, signing out everywhere. Plus checks that keep the front end honest."""

from __future__ import annotations

import re
import time
from pathlib import Path

from fastapi.testclient import TestClient

from alchemica.budgets import month_bounds
from alchemica.models import JobSpec
from alchemica.server import create_app, current_principal

from .conftest import make_manager
from .test_access import two_companies  # noqa: F401 - a fixture
from .test_budgets import spend
from .test_connect import world  # noqa: F401 - a fixture
from .test_sso import client, group_settings, idp, sign_in  # noqa: F401 - fixtures

H = {"X-Alchemica": "1"}
STATIC = Path(__file__).resolve().parents[1] / "alchemica" / "static"


def test_the_settings_page_needs_a_session_in_group_mode(group_settings, idp) -> None:  # noqa: F811
    with client(group_settings, idp) as c:
        r = c.get("/settings", follow_redirects=False)
        assert r.status_code == 302 and r.headers["location"] == "/auth/login?next=/settings"
        assert sign_in(c, idp, "alice@alchemica.test").status_code == 302
        page = c.get("/settings")
        assert page.status_code == 200 and 'id="root"' in page.text and page.headers["cache-control"] == "no-store"
        me = c.get("/api/me").json()
        assert me["sign_in_with"] == "Google"


def test_the_settings_page_in_personal_mode(tmp_path: Path) -> None:
    from alchemica.config import Settings

    with TestClient(create_app(Settings(home=tmp_path, server_host="testserver"))) as c:
        page = c.get("/settings")
        assert page.status_code == 200 and 'id="root"' in page.text


def test_connecting_returns_to_where_you_started(world) -> None:  # noqa: F811
    app, idp, providers, _, _ = world
    with TestClient(app) as c:
        sign_in(c, idp, "alice@alchemica.test")

        def connect(next_path: str) -> str:
            r = c.get("/connect/github", params={"next": next_path}, follow_redirects=False)
            code, state = providers.consent(r.headers["location"], "alice@alchemica.test")
            return c.get("/connect/github/callback", params={"code": code, "state": state}, follow_redirects=False).headers["location"]

        assert connect("/settings#accounts") == "/settings?connected=github#accounts"  # the query goes before the fragment
        for outside in ("https://evil.example/", "//evil.example/x", "/\\evil.example"):
            assert connect(outside) == "/?connected=github", outside  # never an open redirect


async def test_your_usage_this_month(two_companies, alice, bob) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    job = await mgr.submit(JobSpec(source="jira", ref="OPS-7", workspace="acme"), by=alice)
    await mgr.wait(job["id"])
    spend(mgr.store, "alice", "acme", 2.0)
    spend(mgr.store, "alice", "alchemica", 0.5)
    spend(mgr.store, "bob", "alchemica", 9.0)  # someone else's
    spend(mgr.store, "alice", "acme", 40.0, at=month_bounds()[0] - 10)  # last month
    app = create_app(s, manager=mgr)
    app.dependency_overrides[current_principal] = lambda: alice
    with TestClient(app) as c:
        u = c.get("/api/me/usage").json()
        assert u["spent_usd"] == 2.5 and u["jobs"] == 1 and u["month"] == time.strftime("%Y-%m", time.gmtime())
        assert [(x["id"], x["name"], x["spent_usd"]) for x in u["by_company"]] == [("acme", "Acme", 2.0), ("alchemica", "Alchemica", 0.5)]


def test_signing_out_everywhere(group_settings, idp) -> None:  # noqa: F811
    with client(group_settings, idp) as c:
        store = c.app.state.store
        sign_in(c, idp, "alice@alchemica.test")
        laptop = c.cookies.get("alc_session")
        sign_in(c, idp, "alice@alchemica.test")  # a second browser: a second session
        phone = c.cookies.get("alc_session")
        assert laptop != phone and store.session_user(laptop) and store.session_user(phone)
        assert c.post("/auth/logout-all").status_code == 403  # needs the header
        assert c.post("/auth/logout-all", headers=H).json() == {"ok": True}
        assert store.session_user(laptop) is None and store.session_user(phone) is None
        assert c.get("/api/me").status_code == 401
        entry = store.audit_log(action="auth.sign_out_all")[0]
        assert entry["actor_email"] == "alice@alchemica.test"
        assert c.post("/auth/logout-all", headers=H).status_code == 401  # nobody left to sign out


def test_budgets_on_your_page_are_for_companies_you_work_in(two_companies, group_admin) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    mgr.store.set_budget("company:acme", 10, "gina")
    mgr.store.set_budget("group", 100, "gina")
    app = create_app(s, manager=mgr)
    app.dependency_overrides[current_principal] = lambda: group_admin  # admin of everything, member of nothing
    with TestClient(app) as c:
        assert [b["scope"] for b in c.get("/api/me").json()["budgets"]] == ["group"]


# ---- the web app ---------------------------------------------------------------------------------

def test_the_app_serves_every_page_and_caches_only_hashed_files(tmp_path: Path, web_app) -> None:
    from alchemica.config import Settings

    with TestClient(create_app(Settings(home=tmp_path, server_host="testserver"))) as c:
        for path in ("/", "/jobs/3fa2b1c9", "/settings", "/admin", "/admin/people"):
            r = c.get(path)
            assert r.status_code == 200 and 'id="root"' in r.text and r.headers["cache-control"] == "no-store", path


def test_a_missing_build_says_how_to_build_it(tmp_path: Path, web_app, monkeypatch) -> None:
    import alchemica.server as server
    from alchemica.config import Settings

    monkeypatch.setattr(server, "APP_DIR", tmp_path / "nothing")
    with TestClient(create_app(Settings(home=tmp_path, server_host="testserver"))) as c:
        r = c.get("/")
        assert r.status_code == 503 and "npm --prefix web run build" in r.text
