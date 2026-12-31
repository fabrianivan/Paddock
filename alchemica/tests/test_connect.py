"""Phase 2: people connect their own Atlassian and GitHub accounts; tokens are encrypted,
refreshed (rotating), and every job uses its owner's accounts."""

from __future__ import annotations

import asyncio
import json
import time
from typing import Any
from urllib.parse import parse_qs, urlparse

import httpx
import pytest
import sqlalchemy as sa
from fastapi.testclient import TestClient

from alchemica.adf import adf_to_text
from alchemica.auth.crypto import Cipher, CipherError
from alchemica.auth.tokens import CredentialError
from alchemica.config import Settings
from alchemica.server import create_app

from .conftest import ISSUE, FakeGitHub, FakeJira, make_issue
from .test_sso import FakeIdP, group_settings, idp, sign_in  # noqa: F401 - fixtures

H = {"X-Alchemica": "1"}
SITES = {
    "alchemica": {"id": "cloud-alchemica", "url": "https://alchemica.atlassian.test", "name": "Code Alchemica"},
    "acme": {"id": "cloud-acme", "url": "https://acme.atlassian.test/", "name": "Acme Logistics"},
    "other": {"id": "cloud-other", "url": "https://someone-else.atlassian.test", "name": "Not ours"},
}


class FakeProviders:
    """auth.atlassian.com + api.atlassian.com + github.com OAuth, with rotating refresh tokens."""

    def __init__(self) -> None:
        self.codes: dict[str, dict[str, Any]] = {}
        self.access: dict[str, str] = {}  # current valid access token -> user email
        self.refresh: dict[str, str] = {}  # current valid refresh token -> user email
        self.sites_for: dict[str, list[str]] = {}
        self.refresh_calls = 0
        self.reject_refresh = False
        self.n = 0

    def _issue(self, kind: str, who: str) -> dict[str, Any]:
        self.n += 1
        access, refresh = f"{kind}-access-{self.n}", f"{kind}-refresh-{self.n}"
        self.access[access] = who
        self.refresh[refresh] = who
        out = {"access_token": access, "refresh_token": refresh, "expires_in": 3600, "scope": "x"}
        if kind == "gh":
            out["refresh_token_expires_in"] = 15897600
        return out

    def consent(self, authorize_url: str, who: str) -> tuple[str, str]:
        q = {k: v[0] for k, v in parse_qs(urlparse(authorize_url).query).items()}
        code = f"code-{len(self.codes)}"
        self.codes[code] = {"who": who, "redirect_uri": q["redirect_uri"]}
        return code, q["state"]

    def handler(self, req: httpx.Request) -> httpx.Response:
        host, path = req.url.host, req.url.path
        bearer = req.headers.get("authorization", "").removeprefix("Bearer ")
        if host == "auth.atlassian.com" and path == "/oauth/token":
            body = json.loads(req.content)
            assert (body["client_id"], body["client_secret"]) == ("atl-client", "atl-secret")
            if body["grant_type"] == "authorization_code":
                entry = self.codes.pop(body["code"])
                assert body["redirect_uri"] == entry["redirect_uri"] == "http://testserver/connect/atlassian/callback"
                return httpx.Response(200, json=self._issue("atl", entry["who"]))
            self.refresh_calls += 1
            who = self.refresh.pop(body["refresh_token"], None)  # rotating: each refresh token works once
            if who is None or self.reject_refresh:
                return httpx.Response(403, json={"error": "unauthorized_client", "error_description": "refresh_token is invalid"})
            return httpx.Response(200, json=self._issue("atl", who))
        if host == "api.atlassian.com" and path == "/me":
            who = self.access.get(bearer)
            return httpx.Response(200, json={"account_id": f"atl-{who}", "email": who, "name": who.split("@")[0].title()}) if who else httpx.Response(401)
        if host == "api.atlassian.com" and path == "/oauth/token/accessible-resources":
            who = self.access.get(bearer)
            if not who:
                return httpx.Response(401)
            return httpx.Response(200, json=[SITES[s] | {"scopes": ["read:jira-work"]} for s in self.sites_for.get(who, [])])
        if host == "github.com" and path == "/login/oauth/access_token":
            form = {k: v[0] for k, v in parse_qs(req.content.decode()).items()}
            assert (form["client_id"], form["client_secret"]) == ("gh-app-client", "gh-app-secret")
            if "code" in form:
                entry = self.codes.pop(form["code"], None)
                if entry is None:
                    return httpx.Response(200, json={"error": "bad_verification_code"})
                return httpx.Response(200, json=self._issue("gh", entry["who"]))
            who = self.refresh.pop(form.get("refresh_token", ""), None)
            return httpx.Response(200, json=self._issue("gh", who)) if who else httpx.Response(200, json={"error": "bad_refresh_token"})
        if host == "api.github.com" and path == "/user":
            who = self.access.get(bearer)
            return httpx.Response(200, json={"id": 4242, "login": who.split("@")[0] + "-gh", "name": who}) if who else httpx.Response(401)
        return httpx.Response(404, json={"unhandled": f"{host}{path}"})


def gateway(providers: FakeProviders, jiras: dict[str, FakeJira]):
    """Jira through api.atlassian.com/ex/jira/<cloudId>, only for a currently valid access token."""
    def for_ws(ws):
        def handler(req: httpx.Request) -> httpx.Response:
            assert req.url.host == "api.atlassian.com" and req.url.path.startswith(f"/ex/jira/{SITES[ws.id]['id']}/")
            if req.headers.get("authorization", "").removeprefix("Bearer ") not in providers.access:
                return httpx.Response(401, json={"message": "Unauthorized"})
            return jiras[ws.id].handler(req)
        return httpx.MockTransport(handler)
    return for_ws


def github_api(providers: FakeProviders, gh: FakeGitHub):
    def for_ws(ws):
        def handler(req: httpx.Request) -> httpx.Response:
            if req.headers.get("authorization", "").removeprefix("Bearer ") not in providers.access:
                return httpx.Response(401, json={"message": "Bad credentials"})
            return gh.handler(req)
        return httpx.MockTransport(handler)
    return for_ws


@pytest.fixture
def world(group_settings: Settings, idp: FakeIdP):  # noqa: F811
    providers = FakeProviders()
    jiras = {"alchemica": FakeJira([ISSUE]), "acme": FakeJira([make_issue("OPS-7", "Scanner timeout", "OPS")])}
    gh = FakeGitHub()
    app = create_app(
        group_settings,
        oidc_transport=httpx.MockTransport(idp.handler),
        oauth_transport=httpx.MockTransport(providers.handler),
        jira_transport=gateway(providers, jiras),
        gh_transport=github_api(providers, gh),
        embedded_worker=True,  # group mode: jobs run in a worker, here in-process
    )
    return app, idp, providers, jiras, gh


def connect(c: TestClient, providers: FakeProviders, provider: str, who: str) -> httpx.Response:
    r = c.get(f"/connect/{provider}", follow_redirects=False)
    assert r.status_code == 302, r.text
    code, state = providers.consent(r.headers["location"], who)
    return c.get(f"/connect/{provider}/callback", params={"code": code, "state": state}, follow_redirects=False)


def test_connecting_atlassian_brings_your_companies_and_tickets(world) -> None:
    app, idp, providers, jiras, _ = world
    providers.sites_for["erin@partners.test"] = ["alchemica", "acme", "other"]
    with TestClient(app) as c:
        sign_in(c, idp, "erin@partners.test")  # allowed to sign in, but in no company by config
        assert c.get("/api/me").json()["user"]["memberships"] == {}
        accounts = c.get("/api/accounts").json()["providers"]
        assert accounts["atlassian"]["connected"] is False and accounts["github"]["install_url"].endswith("/apps/alchemica-test/installations/new")

        r = c.get("/connect/atlassian", follow_redirects=False)
        q = {k: v[0] for k, v in parse_qs(urlparse(r.headers["location"]).query).items()}
        assert r.headers["location"].startswith("https://auth.atlassian.com/authorize?")
        assert q["audience"] == "api.atlassian.com" and q["prompt"] == "consent" and "offline_access" in q["scope"].split()

        code, state = providers.consent(r.headers["location"], "erin@partners.test")
        done = c.get("/connect/atlassian/callback", params={"code": code, "state": state}, follow_redirects=False)
        assert done.headers["location"] == "/?connected=atlassian"

        me = c.get("/api/me").json()
        assert me["user"]["memberships"] == {"alchemica": "member", "acme": "member"}  # from the sites she can open
        sites = c.get("/api/accounts").json()["providers"]["atlassian"]["sites"]
        assert {s["name"]: s["workspace"] for s in sites} == {"Code Alchemica": "alchemica", "Acme Logistics": "acme", "Not ours": None}

        work = c.get("/api/work/jira").json()
        assert {(i["workspace"], i["key"]) for i in work["items"]} == {("alchemica", "WEB-1"), ("acme", "OPS-7")}
        assert all(auth == "Bearer atl-access-1" for _, _, auth in jiras["acme"].requests)  # her token, via the gateway

        with app.state.store.engine.connect() as conn:  # tokens are encrypted at rest
            stored = conn.execute(sa.text("SELECT access_token, refresh_token FROM accounts")).one()
        assert "atl-access-1" not in stored[0] and "atl-refresh-1" not in stored[1]
        assert app.state.tokens.cipher.decrypt(stored[1]) == "atl-refresh-1"


def test_tokens_refresh_once_and_rotate(world) -> None:
    app, idp, providers, _, _ = world
    providers.sites_for["alice@alchemica.test"] = ["alchemica"]
    with TestClient(app) as c:
        sign_in(c, idp, "alice@alchemica.test")
        connect(c, providers, "atlassian", "alice@alchemica.test")
        store, tokens = app.state.store, app.state.tokens
        acct = next(a for a in store.list_accounts(c.get("/api/me").json()["user"]["id"]))
        store.update_account(acct["id"], expires_at=time.time() - 10)  # expired

        async def many() -> list[str]:
            return await asyncio.gather(*(tokens.access_token(acct["id"]) for _ in range(5)))

        assert set(asyncio.run(many())) == {"atl-access-2"}
        assert providers.refresh_calls == 1  # five callers, one refresh
        fresh = store.get_account_by_id(acct["id"])
        assert tokens.cipher.decrypt(fresh["refresh_token"]) == "atl-refresh-2" and fresh["expires_at"] > time.time()
        assert c.get("/api/work/jira?refresh=true").json()["items"][0]["key"] == "WEB-1"  # works with the new token

        # the provider revokes it: the account asks to be reconnected instead of failing silently
        providers.reject_refresh = True
        store.update_account(acct["id"], expires_at=time.time() - 10)
        with pytest.raises(CredentialError, match="Reconnect"):
            asyncio.run(tokens.access_token(acct["id"]))
        assert c.get("/api/accounts").json()["providers"]["atlassian"]["status"] == "reconnect"
        assert c.get("/api/me").json()["user"]["memberships"] == {"alchemica": "member"}  # still in the company

        providers.reject_refresh = False
        assert connect(c, providers, "atlassian", "alice@alchemica.test").headers["location"] == "/?connected=atlassian"
        assert c.get("/api/accounts").json()["providers"]["atlassian"]["status"] == "ok"
        assert c.get("/api/work/jira?refresh=true").json()["enabled"] is True


def test_a_401_triggers_one_forced_refresh(world) -> None:
    app, idp, providers, _, _ = world
    providers.sites_for["alice@alchemica.test"] = ["alchemica"]
    with TestClient(app) as c:
        sign_in(c, idp, "alice@alchemica.test")
        connect(c, providers, "atlassian", "alice@alchemica.test")
        providers.access.pop("atl-access-1")  # revoked early at Atlassian, although not "expired" for us
        assert c.get("/api/work/jira?refresh=true").json()["items"][0]["key"] == "WEB-1"
        assert providers.refresh_calls == 1


def test_connect_callbacks_are_bound_to_the_browser_and_person(world) -> None:
    app, idp, providers, _, _ = world
    with TestClient(app) as c:
        assert c.get("/connect/atlassian", follow_redirects=False).headers["location"] == "/"  # must sign in first
        sign_in(c, idp, "alice@alchemica.test")
        r = c.get("/connect/atlassian", follow_redirects=False)
        code, _ = providers.consent(r.headers["location"], "alice@alchemica.test")
        bad = c.get("/connect/atlassian/callback", params={"code": code, "state": "forged"}, follow_redirects=False)
        assert "connect_error" in bad.headers["location"]
        cancelled = c.get("/connect/github/callback", params={"error": "access_denied"}, follow_redirects=False)
        assert "cancelled" in parse_qs(urlparse(cancelled.headers["location"]).query)["connect_error"][0]

        # a connect started by Alice can't be finished in Bob's session
        r = c.get("/connect/github", follow_redirects=False)
        code, state = providers.consent(r.headers["location"], "alice@alchemica.test")
        sign_in(c, idp, "bob@alchemica.test")
        hijack = c.get("/connect/github/callback", params={"code": code, "state": state}, follow_redirects=False)
        assert "connect_error" in hijack.headers["location"]
        assert c.get("/api/accounts").json()["providers"]["github"]["connected"] is False
        assert c.post("/connect/github/disconnect").status_code == 403  # CSRF header required


def test_jobs_run_with_the_owners_own_accounts(world) -> None:
    app, idp, providers, jiras, gh = world
    providers.sites_for["alice@alchemica.test"] = ["alchemica"]
    with TestClient(app) as c:
        sign_in(c, idp, "alice@alchemica.test")
        connect(c, providers, "atlassian", "alice@alchemica.test")
        assert connect(c, providers, "github", "alice@alchemica.test").headers["location"] == "/?connected=github"
        gh_login = c.get("/api/accounts").json()["providers"]["github"]["login"]
        assert gh_login == "alice-gh"

        job = c.post("/api/command", json={"text": "build WEB-1"}, headers=H).json()["job"]
        deadline = time.time() + 30
        while c.get(f"/api/jobs/{job['id']}").json()["job"]["status"] != "awaiting_approval":
            assert time.time() < deadline, c.get(f"/api/jobs/{job['id']}").json()["job"]["error"]
            time.sleep(0.1)
        assert c.post(f"/api/jobs/{job['id']}/approve", headers=H).status_code == 200
        while c.get(f"/api/jobs/{job['id']}").json()["job"]["status"] != "done":
            assert time.time() < deadline, c.get(f"/api/jobs/{job['id']}").json()["job"]["error"]
            time.sleep(0.1)

        pr_posts = [a for m, p, a in gh.requests if m == "POST" and p.endswith("/pulls")]
        assert pr_posts and all(a.startswith("Bearer gh-access-") for a in pr_posts)  # PR opened as Alice
        comments = [a for m, p, a in jiras["alchemica"].requests if m == "POST" and p.endswith("/comment")]
        assert comments == ["Bearer atl-access-1"] and "pull/7" in adf_to_text(jiras["alchemica"].comments[0])


def test_disconnecting_removes_access_and_derived_membership(world) -> None:
    app, idp, providers, _, _ = world
    providers.sites_for["erin@partners.test"] = ["acme"]
    with TestClient(app) as c:
        sign_in(c, idp, "erin@partners.test")
        connect(c, providers, "atlassian", "erin@partners.test")
        assert c.get("/api/me").json()["user"]["memberships"] == {"acme": "member"}
        assert c.post("/connect/atlassian/disconnect", headers=H).json() == {"ok": True}
        assert c.get("/api/me").json()["user"]["memberships"] == {}
        assert c.get("/api/accounts").json()["providers"]["atlassian"]["connected"] is False
        assert app.state.store.list_accounts(c.get("/api/me").json()["user"]["id"]) == []


def test_cipher_rotation_and_bad_keys() -> None:
    old, new = Cipher.generate_key(), Cipher.generate_key()
    secret = Cipher([old]).encrypt("ghu_token")
    rotated = Cipher([new, old])  # new key first: still reads old tokens, writes with the new one
    assert rotated.decrypt(secret) == "ghu_token"
    assert Cipher([new]).decrypt(rotated.encrypt("x")) == "x"
    with pytest.raises(CipherError):
        Cipher([new]).decrypt(secret)
    with pytest.raises(CipherError):
        Cipher(["not-a-key"])
