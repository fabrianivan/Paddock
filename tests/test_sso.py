"""Group mode: signing in with the group's identity provider, sessions, roles, and refusals."""

from __future__ import annotations

import base64
import hashlib
import json
import secrets
import time
from pathlib import Path
from typing import Any
from urllib.parse import parse_qs, urlparse

import httpx
import pytest
import sqlalchemy as sa
from fastapi.testclient import TestClient
from typer.testing import CliRunner

from alchemica.auth.oidc import safe_next, sign, unsign
from alchemica.cli import app as cli_app
from alchemica.auth.crypto import Cipher
from alchemica.config import AgentConfig, AtlassianAppConfig, GitHubAppConfig, GroupConfig, OIDCConfig, RepoRule, Settings
from alchemica.server import create_app

from .conftest import ISSUE, FakeGitHub, FakeJira, make_manager, make_remote, workspace

ISSUER = "https://idp.test"
CLIENT_ID, CLIENT_SECRET = "alchemica-web", "idp-secret"
H = {"X-Alchemica": "1"}


def _b64(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


class FakeIdP:
    """Plays Google/Entra: discovery, consent, and a token endpoint that checks PKCE and the client."""

    def __init__(self) -> None:
        self.codes: dict[str, dict[str, Any]] = {}
        self.token_requests = 0

    def consent(self, authorize_url: str, email: str, sub: str | None = None, **overrides: Any) -> tuple[str, str]:
        q = {k: v[0] for k, v in parse_qs(urlparse(authorize_url).query).items()}
        assert authorize_url.startswith(f"{ISSUER}/authorize?")
        assert q["client_id"] == CLIENT_ID and q["response_type"] == "code" and q["code_challenge_method"] == "S256"
        assert "openid" in q["scope"].split() and q["redirect_uri"] == "http://testserver/auth/callback"
        code = secrets.token_hex(8)
        claims = {"sub": sub or f"sub-{email}", "email": email, "email_verified": True, "name": email.split("@")[0].title(), "nonce": q["nonce"]}
        self.codes[code] = {"challenge": q["code_challenge"], "redirect_uri": q["redirect_uri"], "claims": claims | overrides}
        return code, q["state"]

    def handler(self, req: httpx.Request) -> httpx.Response:
        if req.url.path == "/.well-known/openid-configuration":
            return httpx.Response(200, json={
                "issuer": ISSUER, "authorization_endpoint": f"{ISSUER}/authorize",
                "token_endpoint": f"{ISSUER}/token", "userinfo_endpoint": f"{ISSUER}/userinfo",
            })
        if req.url.path == "/token":
            self.token_requests += 1
            form = {k: v[0] for k, v in parse_qs(req.content.decode()).items()}
            entry = self.codes.pop(form.get("code", ""), None)
            ok = (
                entry is not None
                and form["grant_type"] == "authorization_code"
                and (form["client_id"], form["client_secret"]) == (CLIENT_ID, CLIENT_SECRET)
                and form["redirect_uri"] == entry["redirect_uri"]
                and _b64(hashlib.sha256(form["code_verifier"].encode()).digest()) == entry["challenge"]
            )
            if not ok:
                return httpx.Response(400, json={"error": "invalid_grant"})
            now = time.time()
            claims = {"iss": ISSUER, "aud": CLIENT_ID, "iat": now, "exp": now + 600} | entry["claims"]
            id_token = ".".join([_b64(b'{"alg":"RS256"}'), _b64(json.dumps(claims).encode()), "sig"])
            return httpx.Response(200, json={"access_token": "at", "token_type": "Bearer", "id_token": id_token})
        return httpx.Response(404)


@pytest.fixture
def group_settings(tmp_path: Path) -> Settings:
    remotes = tmp_path / "remotes"
    make_remote(remotes, "code-alchemica/web-app")
    return Settings(
        workspaces=[
            workspace("alchemica", "code-alchemica", remotes, email_domains=["alchemica.test"],
                      repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"])]),
            workspace("acme", "acme-logistics", remotes, email_domains=["acme.test"], admins=["Carol@acme.test"]),
        ],
        home=tmp_path / "home", server_host="127.0.0.1", agent=AgentConfig(backend="dry-run"),
        group=GroupConfig(
            enabled=True, public_url="http://testserver", admins=["gina@alchemica.test"],
            allowed_domains=["alchemica.test", "acme.test", "partners.test"], secret_key="k" * 48,
            oidc=OIDCConfig(issuer=ISSUER, client_id=CLIENT_ID, client_secret=CLIENT_SECRET, label="Google"),
            atlassian=AtlassianAppConfig(client_id="atl-client", client_secret="atl-secret"),
            github=GitHubAppConfig(client_id="gh-app-client", client_secret="gh-app-secret", slug="alchemica-test"),
            encryption_keys=[Cipher.generate_key()],
        ),
    )


@pytest.fixture
def idp() -> FakeIdP:
    return FakeIdP()


def client(settings: Settings, idp: FakeIdP, manager: Any = None) -> TestClient:
    return TestClient(create_app(settings, manager=manager, oidc_transport=httpx.MockTransport(idp.handler)))


def replace_cookie(c: TestClient, name: str, value: str) -> None:
    """Change the value of a cookie the server set (adding a second one wouldn't replace it)."""
    matches = [ck for ck in c.cookies.jar if ck.name == name]
    assert matches, f"no {name} cookie"
    for ck in matches:
        ck.value = value


def sign_in(c: TestClient, idp: FakeIdP, email: str, next_path: str = "/", **overrides: Any) -> httpx.Response:
    r = c.get("/auth/login", params={"next": next_path}, follow_redirects=False)
    assert r.status_code == 302, r.text
    code, state = idp.consent(r.headers["location"], email, **overrides)
    return c.get("/auth/callback", params={"code": code, "state": state}, follow_redirects=False)


def test_sign_in_session_and_sign_out(group_settings: Settings, idp: FakeIdP) -> None:
    with client(group_settings, idp) as c:
        assert c.get("/api/me").status_code == 401
        page = c.get("/")
        assert page.status_code == 200 and "Sign in with Google" in page.text and 'id="root"' not in page.text
        assert "{{" not in page.text  # every placeholder filled in

        r = sign_in(c, idp, "alice@alchemica.test")
        assert r.status_code == 302 and r.headers["location"] == "/"
        home = c.get("/")
        assert 'id="root"' in home.text and home.headers["cache-control"] == "no-store"
        assert page.headers["cache-control"] == "no-store"  # the sign-in page too: "/" depends on the session
        me = c.get("/api/me").json()
        assert me["mode"] == "group" and me["user"]["email"] == "alice@alchemica.test"
        assert me["user"]["memberships"] == {"alchemica": "member"} and set(me["workspaces"]) == {"alchemica"}

        token = c.cookies.get("alc_session")
        with c.app.state.store.engine.connect() as conn:  # only a hash of the cookie is stored
            ids = [r[0] for r in conn.execute(sa.text("SELECT id FROM sessions"))]
        assert ids == [hashlib.sha256(token.encode()).hexdigest()]

        assert c.post("/auth/logout").status_code == 403  # needs the CSRF header
        assert c.post("/auth/logout", headers=H).json() == {"ok": True}
        assert c.get("/api/me").status_code == 401


def test_roles_come_from_config(group_settings: Settings, idp: FakeIdP) -> None:
    expected = {
        "gina@alchemica.test": (True, {"alchemica": "member"}),
        "carol@acme.test": (False, {"acme": "admin"}),
        "dave@acme.test": (False, {"acme": "member"}),
        "erin@partners.test": (False, {}),  # allowed to sign in, but in no company yet
    }
    for email, (group_admin, memberships) in expected.items():
        with client(group_settings, idp) as c:
            sign_in(c, idp, email)
            user = c.get("/api/me").json()["user"]
            assert (user["is_group_admin"], user["memberships"]) == (group_admin, memberships), email
    with client(group_settings, idp) as c:
        sign_in(c, idp, "erin@partners.test")
        assert c.get("/api/me").json()["workspaces"] == {} and c.get("/api/config").json()["workspaces"] == []


@pytest.mark.parametrize(
    "case, overrides, status, message",
    [
        ("wrong audience", {"aud": "someone-else"}, 400, "audience"),
        ("replayed nonce", {"nonce": "not-yours"}, 400, "nonce"),
        ("expired token", {"exp": time.time() - 3600}, 400, "expired"),
        ("wrong issuer", {"iss": "https://evil.test"}, 400, "issuer"),
        ("unverified email", {"email_verified": False}, 400, "isn't verified"),
    ],
)
def test_bad_tokens_are_refused(group_settings: Settings, idp: FakeIdP, case: str, overrides: dict, status: int, message: str) -> None:
    with client(group_settings, idp) as c:
        r = sign_in(c, idp, "alice@alchemica.test", **overrides)
        assert r.status_code == status and message in r.text, case
        assert c.cookies.get("alc_session") is None and c.get("/api/me").status_code == 401


def test_other_refusals(group_settings: Settings, idp: FakeIdP) -> None:
    with client(group_settings, idp) as c:
        r = sign_in(c, idp, "mallory@gmail.test")  # the domain is only known after the token exchange
        assert r.status_code == 403 and "can't use this alchemica" in r.text
        exchanges = idp.token_requests

        r = c.get("/auth/login", follow_redirects=False)
        code, _ = idp.consent(r.headers["location"], "alice@alchemica.test")
        r = c.get("/auth/callback", params={"code": code, "state": "forged"}, follow_redirects=False)
        assert r.status_code == 400 and "doesn't match" in r.text

        assert "cancelled or refused" in c.get("/auth/callback", params={"error": "access_denied"}).text

        r = c.get("/auth/login", follow_redirects=False)
        code, state = idp.consent(r.headers["location"], "alice@alchemica.test")
        replace_cookie(c, "alc_login", c.cookies.get("alc_login", path="/auth") + "x")  # tampered
        r = c.get("/auth/callback", params={"code": code, "state": state}, follow_redirects=False)
        assert r.status_code == 400 and "expired" in r.text
        assert c.get("/api/me").status_code == 401

    with client(group_settings, idp) as c:  # a callback from a browser that never started this login
        r = c.get("/auth/callback", params={"code": "x", "state": "y"}, follow_redirects=False)
        assert r.status_code == 400 and "another browser" in r.text
    assert idp.token_requests == exchanges  # forged state, tampered cookie, wrong browser: never sent to the IdP


def test_next_never_leaves_the_site(group_settings: Settings, idp: FakeIdP) -> None:
    for target, expected in [("https://evil.test/x", "/"), ("//evil.test", "/"), ("/\\evil.test", "/"), ("/?tab=prs", "/?tab=prs")]:
        with client(group_settings, idp) as c:
            assert sign_in(c, idp, "alice@alchemica.test", next_path=target).headers["location"] == expected
    assert safe_next(None) == "/" and safe_next("relative") == "/"


def test_identity_and_session_expiry(group_settings: Settings, idp: FakeIdP) -> None:
    with client(group_settings, idp) as c1, client(group_settings, idp) as c2:
        sign_in(c1, idp, "alice@alchemica.test")
        sign_in(c2, idp, "alice@alchemica.test")
        assert c1.get("/api/me").json()["user"]["id"] == c2.get("/api/me").json()["user"]["id"]

        r = sign_in(c2, idp, "alice@alchemica.test", sub="a-different-account")  # same email, new IdP identity
        assert r.status_code == 403 and "different sign-in identity" in r.text

        with c1.app.state.store.engine.begin() as conn:
            conn.execute(sa.text("UPDATE sessions SET expires_at = 0"))
        assert c1.get("/api/me").status_code == 401


def test_signed_in_people_only_see_their_jobs(group_settings: Settings, idp: FakeIdP) -> None:
    # Test-only: give everyone the shared fake tokens so jobs can run before Phase 2's per-person accounts.
    mgr = make_manager(group_settings, {"alchemica": FakeJira([ISSUE]), "acme": FakeJira([])}, FakeGitHub())
    app = create_app(group_settings, manager=mgr, oidc_transport=httpx.MockTransport(idp.handler))
    with TestClient(app) as c:  # one app, three browsers: swap their session cookies
        sessions = {}
        for email in ("alice@alchemica.test", "bob@alchemica.test", "gina@alchemica.test"):
            sign_in(c, idp, email)
            sessions[email.split("@")[0]] = c.cookies.get("alc_session")
        as_ = lambda who: replace_cookie(c, "alc_session", sessions[who])  # noqa: E731
        as_("alice")
        job = c.post("/api/command", json={"text": "build WEB-1"}, headers=H).json()["job"]
        assert job["owner_id"] == c.get("/api/me").json()["user"]["id"] and job["owner_id"].startswith("u_")
        as_("bob")
        assert c.get(f"/api/jobs/{job['id']}").status_code == 404
        as_("gina")
        assert c.get(f"/api/jobs/{job['id']}").status_code == 200
        mgr_task = mgr._tasks.get(job["id"])
        while mgr_task and not mgr_task.done():
            time.sleep(0.05)


def test_without_connected_accounts_nothing_borrows_company_tokens(group_settings: Settings, idp: FakeIdP) -> None:
    with client(group_settings, idp) as c:  # group mode default: no shared credentials
        sign_in(c, idp, "alice@alchemica.test")
        assert c.get("/api/work/jira").json()["enabled"] is False
        r = c.post("/api/command", json={"text": "build alchemica:WEB-1"}, headers=H)
        assert r.status_code == 400 and "isn't connected" in r.json()["error"]


def test_behind_a_reverse_proxy_the_public_host_is_accepted(group_settings: Settings, idp: FakeIdP) -> None:
    group_settings.group.public_url = "https://alchemica.example.test"
    with client(group_settings, idp) as c:
        assert c.get("/api/health", headers={"Host": "alchemica.example.test"}).status_code == 200
        assert c.get("/api/health", headers={"Host": "evil.test"}).status_code == 403


def test_signed_cookie_helpers() -> None:
    v = sign({"a": 1, "created": time.time()}, "key")
    assert unsign(v, "key", 60)["a"] == 1
    assert unsign(v, "other-key", 60) is None and unsign(v + "x", "key", 60) is None
    assert unsign(sign({"created": time.time() - 999}, "key"), "key", 60) is None


def test_serve_refuses_incomplete_group_config(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    for k in ("ALCHEMICA_SECRET_KEY", "ALCHEMICA_OIDC_CLIENT_SECRET", "ALCHEMICA_PUBLIC_URL"):
        monkeypatch.delenv(k, raising=False)
    cfg = tmp_path / "alchemica.toml"
    cfg.write_text('[group]\nenabled = true\n[group.oidc]\nissuer = "https://accounts.google.com"\n')
    result = CliRunner().invoke(cli_app, ["serve", "-c", str(cfg)])
    assert result.exit_code == 2
    for missing in ("public_url", "client_id", "ALCHEMICA_OIDC_CLIENT_SECRET", "ALCHEMICA_SECRET_KEY", "admins",
                    "[group.atlassian]", "ALCHEMICA_ENCRYPTION_KEY"):
        assert missing in result.output
