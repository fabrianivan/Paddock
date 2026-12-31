"""The alchemica web dashboard and HTTP API: one view over every company's Jira and GitHub.

Every API request runs as a Principal. In personal mode that is always the built-in local
user. In group mode it comes from the SSO session cookie (see /auth/*).
"""

from __future__ import annotations

import asyncio
import hashlib
import hmac
import html
import ipaddress
import json
import logging
import secrets
import time
from collections.abc import Awaitable, Callable
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any
from urllib.parse import quote, urlencode, urlparse, urlsplit

from fastapi import APIRouter, Depends, FastAPI, HTTPException, Request
from fastapi.responses import FileResponse, HTMLResponse, JSONResponse, RedirectResponse, StreamingResponse
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel

from . import __version__
import httpx

from .auth.connect import ConnectError, Connector, GitHubConnector
from .auth.oidc import OIDCClient, OIDCError, login_cookie, read_login_cookie, safe_next, sign, unsign
from .auth.tokens import TokenService, site_for
from .auth.principal import Principal, local_principal, principal_for_user
from .commands import CommandError, parse
from .config import Settings, Workspace, load_settings
from .connections import ConnectionFactory, Connections
from .runtime import build_runtime
from .github import GitHubError
from .jira import JiraError
from .models import JobSpec
from .admin import build_admin_router
from .hooks import MAX_BODY, AutoStarter, Rejected, github_trigger, jira_site_ok, jira_trigger, parse_json, signature_ok
from . import prefs
from .budgets import month_bounds
from .pipeline import JobManager, JobNotFound, OverBudget, PermissionDenied, PipelineError
from .store import Store

log = logging.getLogger("alchemica.server")

STATIC = Path(__file__).parent / "static"
APP_DIR = STATIC / "app"  # the web app, built from web/ by `npm --prefix web run build`
NOT_BUILT = ("<!doctype html><meta charset=utf-8><title>alchemica</title><p style='font-family:sans-serif'>"
             "alchemica's web app isn't built yet. Run <code>npm --prefix web ci &amp;&amp; npm --prefix web run build</code>, "
             "then reload.</p>")
LOOPBACK_NAMES = {"localhost", "127.0.0.1", "::1", "[::1]"}
WORK_TTL = 60.0  # seconds to cache each person's lists per company; ?refresh=1 bypasses
ME_TTL = 300.0
SESSION_COOKIE = "alc_session"
CONNECT_COOKIE = "alc_connect"
NO_STORE = {"Cache-Control": "no-store", "Vary": "Cookie"}
LOGIN_COOKIE = "alc_login"
DESKTOP_COOKIE = "alc_desktop"  # the desktop app window's secret while its sign-in happens in the browser


def is_loopback(host: str) -> bool:
    if host in LOOPBACK_NAMES:
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


# The dashboard loads nothing from elsewhere and runs no inline code, so the browser is told to refuse both.
CSP = ("default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; "
       "object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
SECURITY_HEADERS = [(b"x-content-type-options", b"nosniff"), (b"referrer-policy", b"same-origin"), (b"x-frame-options", b"DENY")]


class SecurityHeaders:
    """Adds security headers to every response. Pure ASGI, so streamed responses (SSE) stay streamed."""

    def __init__(self, app: Any):
        self.app = app

    async def __call__(self, scope: Any, receive: Any, send: Any) -> None:
        if scope["type"] != "http":
            return await self.app(scope, receive, send)
        docs = scope["path"] in ("/api/docs", "/openapi.json")  # Swagger UI loads its assets from a CDN

        async def with_headers(message: Any) -> None:
            if message["type"] == "http.response.start":
                headers = list(message.get("headers", []))
                present = {k.lower() for k, _ in headers}
                headers += [(k, v) for k, v in SECURITY_HEADERS if k not in present]
                if not docs and b"content-security-policy" not in present:
                    headers.append((b"content-security-policy", CSP.encode()))
                message = {**message, "headers": headers}
            await send(message)

        await self.app(scope, receive, with_headers)


def current_principal(request: Request) -> Principal:
    """Who is making this request: you in personal mode, the signed-in person in group mode."""
    return request.app.state.resolve_principal(request)


class JobIn(BaseModel):
    source: str
    ref: str = ""
    workspace: str | None = None
    repo: str | None = None
    base_branch: str | None = None
    instructions: str = ""
    auto_publish: bool | None = None


class TextIn(BaseModel):
    text: str


class PrefsIn(BaseModel):
    notify: dict[str, bool] | None = None
    auto_start: bool | None = None


class PushKeys(BaseModel):
    p256dh: str
    auth: str


class PushIn(BaseModel):
    endpoint: str
    keys: PushKeys
    label: str = ""


class PushRemoveIn(BaseModel):
    endpoint: str | None = None
    id: int | None = None


def create_app(
    settings: Settings | None = None,
    store: Store | None = None,
    connections: ConnectionFactory | Connections | None = None,
    manager: JobManager | None = None,
    oidc_transport: httpx.AsyncBaseTransport | None = None,
    oauth_transport: httpx.AsyncBaseTransport | None = None,
    jira_transport: Any = None,
    gh_transport: Any = None,
    embedded_worker: bool = False,
) -> FastAPI:
    """In group mode the web server only takes requests; `alchemica worker` processes run the
    jobs. `embedded_worker=True` (`serve --with-worker`) runs one in-process for small setups."""
    s = settings or load_settings()
    group = s.group.enabled
    store = store or (manager.store if manager else Store(s.db_url))
    rt = build_runtime(s, store, oauth_transport, jira_transport, gh_transport) if manager is None else None
    if rt is not None and connections is not None:
        rt.factory = connections if isinstance(connections, ConnectionFactory) else ConnectionFactory.fixed(connections)
    connectors: dict[str, Connector] = rt.connectors if rt else {}
    tokens: TokenService | None = rt.tokens if rt else None
    mgr = manager or JobManager(s, store, rt.factory if rt else None, role="web" if group else "inline")
    factory = mgr.connections
    worker = JobManager(s, store, factory, role="worker") if embedded_worker and mgr.role == "web" else None
    oidc = OIDCClient(s.group.oidc, s.group.redirect_uri, transport=oidc_transport) if group else None

    @asynccontextmanager
    async def lifespan(_: FastAPI):
        await mgr.start()
        stop = asyncio.Event()
        worker_task = None
        if worker:
            await worker.start()
            worker_task = asyncio.create_task(worker.run_worker(poll=0.2, stop=stop))
        yield
        stop.set()
        if worker_task:
            await asyncio.gather(worker_task, return_exceptions=True)
            await worker.shutdown()
        try:  # let webhook decisions that are under way finish
            await asyncio.wait_for(starter.wait(), 10)
        except asyncio.TimeoutError:
            pass
        await mgr.shutdown()
        if rt:
            await rt.aclose()
        else:
            await factory.aclose()
        if oidc:
            await oidc.aclose()

    app = FastAPI(title="alchemica", version=__version__, lifespan=lifespan, docs_url="/api/docs", redoc_url=None)
    app.add_middleware(SecurityHeaders)
    app.state.settings, app.state.manager, app.state.store = s, mgr, store
    starter = AutoStarter(s, store, mgr)
    app.state.auto_starter = starter
    app.state.tokens, app.state.connectors = tokens, connectors
    personal = local_principal(s)
    cache: dict[tuple[str, str, str], tuple[float, Any]] = {}  # (user, kind, workspace) -> (when, value)

    def from_session(request: Request) -> Principal:
        user = store.session_user(request.cookies.get(SESSION_COOKIE))
        if user is None:
            raise HTTPException(401, "Sign in required")
        return principal_for_user(s, user, store.list_accounts(user["id"]))

    async def accounts_changed(user_id: str) -> None:
        await factory.forget(user_id)
        for key in [k for k in cache if k[0] == user_id]:
            cache.pop(key, None)

    app.state.resolve_principal = from_session if group else (lambda request: personal)

    def ip_of(request: Request) -> str:
        return request.client.host if request.client else ""

    def as_actor(user: dict[str, Any]) -> Principal:
        return Principal(user_id=user["id"], email=user.get("email"), name=user.get("name") or "")

    # ---- security --------------------------------------------------------------------
    public_host = urlparse(s.group.public_url).hostname if group else None  # behind a reverse proxy

    def guard(request: Request) -> None:
        # DNS-rebinding protection: on loopback, only answer to loopback host names.
        host = (request.headers.get("host") or "").rsplit(":", 1)[0]
        if is_loopback(s.server_host) and host and not is_loopback(host) and host != public_host:
            raise HTTPException(403, "Host not allowed")
        if s.server_token and not group:  # group mode authenticates with SSO sessions instead
            auth = request.headers.get("authorization", "")
            token = auth.removeprefix("Bearer ").strip() if auth.startswith("Bearer ") else request.cookies.get("alchemica_token", "")
            if not hmac.compare_digest(token, s.server_token):
                raise HTTPException(401, "Unauthorized")
        # CSRF protection: state-changing calls must carry a custom header (forces a CORS preflight).
        if request.method not in ("GET", "HEAD", "OPTIONS") and request.headers.get("x-alchemica") != "1":
            raise HTTPException(403, "Missing X-Alchemica header")

    @app.exception_handler(JobNotFound)
    async def _not_found(_: Request, e: JobNotFound):
        return JSONResponse({"error": str(e)}, status_code=404)

    @app.exception_handler(PermissionDenied)
    async def _denied(_: Request, e: PermissionDenied):
        return JSONResponse({"error": str(e)}, status_code=403)

    @app.exception_handler(OverBudget)
    async def _over_budget(_: Request, e: OverBudget):
        return JSONResponse({"error": str(e), "over_budget": True}, status_code=402)

    @app.exception_handler(PipelineError)
    async def _pipeline_err(_: Request, e: PipelineError):
        return JSONResponse({"error": str(e)}, status_code=400)

    @app.exception_handler(CommandError)
    async def _cmd_err(_: Request, e: CommandError):
        return JSONResponse({"error": str(e)}, status_code=400)

    @app.exception_handler(JiraError)
    @app.exception_handler(GitHubError)
    async def _upstream_err(_: Request, e: Exception):
        return JSONResponse({"error": str(e)}, status_code=502)

    # ---- sign-in (group mode) ---------------------------------------------------------
    def app_page(**headers: str) -> Any:
        """The web app's single page: it routes /, /jobs/<id>, /settings and /admin/<tab> itself."""
        index = APP_DIR / "index.html"
        if not index.is_file():
            return HTMLResponse(NOT_BUILT, 503, headers=NO_STORE)
        return FileResponse(index, headers={**NO_STORE, **headers})

    def login_page(error: str = "", status: int = 200) -> HTMLResponse:
        template = APP_DIR / "login.html"
        if not template.is_file():
            return HTMLResponse(NOT_BUILT, 503, headers=NO_STORE)
        page = template.read_text()
        for key, value in {"title": s.title, "label": s.group.oidc.label, "error": error}.items():
            page = page.replace("{{" + key + "}}", html.escape(value, quote=False))  # text nodes only
        return HTMLResponse(page.replace("{{error_hidden}}", "" if error else "hidden"), status, headers=NO_STORE)

    def cookie(resp: Any, name: str, value: str, max_age: int, path: str) -> None:
        resp.set_cookie(name, value, max_age=max_age, httponly=True, samesite="lax", secure=s.group.secure_cookies, path=path)

    @app.get("/auth/login", include_in_schema=False)
    async def auth_login(next: str = "/"):
        if not group or not oidc:
            return RedirectResponse("/", 302)
        problems = s.group.problems()
        if problems:
            return login_page("Sign-in isn't set up yet. An admin needs to configure: " + "; ".join(problems), 503)
        try:
            url, login = await oidc.start(next)
        except OIDCError as e:
            return login_page(str(e), 502)
        resp = RedirectResponse(url, 302)
        cookie(resp, LOGIN_COOKIE, login_cookie(login, s.group.secret_key), 600, "/auth")
        return resp

    @app.get("/auth/callback", include_in_schema=False)
    async def auth_callback(request: Request, code: str = "", state: str = "", error: str = "", error_description: str = ""):
        if not group or not oidc:
            return RedirectResponse("/", 302)

        def fail(message: str, status: int = 400) -> HTMLResponse:
            resp = login_page(message, status)
            resp.delete_cookie(LOGIN_COOKIE, path="/auth")
            return resp

        login = read_login_cookie(request.cookies.get(LOGIN_COOKIE), s.group.secret_key)
        if error:
            return fail(f"Sign-in was cancelled or refused: {error_description or error}")
        if login is None or not code:
            return fail("This sign-in attempt expired or came from another browser. Please sign in again.")
        try:
            who = await oidc.finish(code, state, login)
        except OIDCError as e:
            return fail(str(e))
        if not s.group.allows(who.email):
            store.audit(None, "auth.refused", detail={"reason": "email domain not allowed"}, ip=ip_of(request), actor_email=who.email)
            return fail(f"{who.email} can't use this alchemica. Sign in with your company account.", 403)
        try:
            user = store.upsert_oidc_user(who.issuer, who.subject, who.email, who.name, who.email in s.group.admins)
        except ValueError as e:
            store.audit(None, "auth.refused", detail={"reason": str(e)[:200]}, ip=ip_of(request), actor_email=who.email)
            return fail(str(e), 403)
        store.audit(as_actor(user), "auth.sign_in", detail={"issuer": who.issuer}, ip=ip_of(request))
        token = store.create_session(user["id"], s.group.session_days, request.headers.get("user-agent", ""))
        resp = RedirectResponse(login.next, 302)
        cookie(resp, SESSION_COOKIE, token, int(s.group.session_days * 86400), "/")
        resp.delete_cookie(LOGIN_COOKIE, path="/auth")
        return resp

    @app.post("/auth/logout", include_in_schema=False)
    async def auth_logout(request: Request):
        if request.headers.get("x-alchemica") != "1":
            raise HTTPException(403, "Missing X-Alchemica header")
        user = store.session_user(request.cookies.get(SESSION_COOKIE))
        if user:
            store.audit(as_actor(user), "auth.sign_out", ip=ip_of(request))
        store.delete_session(request.cookies.get(SESSION_COOKIE))
        resp = JSONResponse({"ok": True})
        resp.delete_cookie(SESSION_COOKIE, path="/")
        return resp

    @app.post("/auth/logout-all", include_in_schema=False)
    async def auth_logout_all(request: Request):
        """Ends every session of the signed-in person, on every device."""
        if request.headers.get("x-alchemica") != "1":
            raise HTTPException(403, "Missing X-Alchemica header")
        user = store.session_user(request.cookies.get(SESSION_COOKIE)) if group else None
        if user is None:
            raise HTTPException(401, "Sign in required")
        store.delete_user_sessions(user["id"])
        store.audit(as_actor(user), "auth.sign_out_all", ip=ip_of(request))
        resp = JSONResponse({"ok": True})
        resp.delete_cookie(SESSION_COOKIE, path="/")
        return resp

    # ---- the desktop app: sign in through the system browser ---------------------------
    # Google (and others) refuse to sign people in inside an app's embedded window. So the app
    # opens the sign-in in the browser, and the browser hands a one-time code back through the
    # alchemica:// link. The code only works in the app window that started, which holds a secret
    # (a cookie) whose hash the code is bound to: a code that leaks can't sign anyone else in.
    @app.get("/auth/desktop/start", include_in_schema=False)
    async def desktop_start():
        if not group:
            raise HTTPException(404, "The desktop app's sign-in is for group mode")
        verifier = secrets.token_urlsafe(32)
        challenge = hashlib.sha256(verifier.encode()).hexdigest()
        resp = RedirectResponse(f"/auth/desktop/browser?c={challenge}", 302)
        cookie(resp, DESKTOP_COOKIE, verifier, 900, "/auth/desktop")
        return resp

    @app.get("/auth/desktop/browser", include_in_schema=False)
    async def desktop_browser(request: Request, c: str = ""):
        """In the system browser: sign in (if needed), then send a one-time code back to the app."""
        if not group:
            raise HTTPException(404, "The desktop app's sign-in is for group mode")
        if len(c) != 64 or any(ch not in "0123456789abcdef" for ch in c):
            raise HTTPException(400, "Not a sign-in request from the alchemica app")
        user = signed_in(request)
        if user is None:
            return RedirectResponse(f"/auth/login?next={quote(f'/auth/desktop/browser?c={c}', safe='')}", 302)
        code = store.create_handoff(user["id"], c)
        link = f"alchemica://signed-in?code={code}"
        template = APP_DIR / "handoff.html"
        if not template.is_file():
            return HTMLResponse(NOT_BUILT, 503, headers=NO_STORE)
        page = template.read_text()
        for key, value in {"title": s.title, "name": user.get("name") or user.get("email") or "", "link": link}.items():
            page = page.replace("{{" + key + "}}", html.escape(value, quote=True))
        return HTMLResponse(page, headers=NO_STORE)

    @app.get("/auth/desktop/claim", include_in_schema=False)
    async def desktop_claim(request: Request, code: str = ""):
        """In the app's window: trade the code (and the window's secret) for a session."""
        if not group:
            raise HTTPException(404, "The desktop app's sign-in is for group mode")
        verifier = request.cookies.get(DESKTOP_COOKIE, "")
        uid = store.claim_handoff(code, hashlib.sha256(verifier.encode()).hexdigest()) if code and verifier else None
        user = store.get_user(uid) if uid else None
        if user is None:
            store.audit(None, "auth.refused", detail={"reason": "desktop sign-in code expired, used or from another window"}, ip=ip_of(request))
            resp = login_page("That sign-in didn't finish in time, or came from another window. Sign in again.", 400)
            resp.delete_cookie(DESKTOP_COOKIE, path="/auth/desktop")
            return resp
        token = store.create_session(user["id"], s.group.session_days, request.headers.get("user-agent", ""))
        store.audit(as_actor(user), "auth.sign_in", detail={"via": "desktop app"}, ip=ip_of(request))
        resp = RedirectResponse("/", 302)
        cookie(resp, SESSION_COOKIE, token, int(s.group.session_days * 86400), "/")
        resp.delete_cookie(DESKTOP_COOKIE, path="/auth/desktop")
        return resp

    # ---- webhooks: jobs that start themselves (group mode) ----------------------------
    async def read_capped(request: Request) -> bytes:
        """The body, refused as soon as it passes MAX_BODY (a chunked upload has no Content-Length)."""
        if int(request.headers.get("content-length") or 0) > MAX_BODY:
            raise HTTPException(413, "Too large")
        body = bytearray()
        async for chunk in request.stream():
            body += chunk
            if len(body) > MAX_BODY:
                raise HTTPException(413, "Too large")
        return bytes(body)

    async def signed_body(request: Request, secret: str, header: str, what: str, *, quiet: bool = False) -> bytes:
        """The raw body, if its signature is good. `quiet`: answer every refusal the same way, so
        the public URL doesn't tell strangers which companies exist or have webhooks set up."""
        if not group:
            raise HTTPException(404, "Webhooks need group mode")
        if not secret:
            if quiet:
                log.warning("%s webhook delivery refused: no secret is set on this server", what)
                starter.rejected += 1
                raise HTTPException(401, "Bad signature")
            raise HTTPException(503, f"{what} webhooks aren't set up on this server")
        body = await read_capped(request)
        if not signature_ok(secret, body, request.headers.get(header)):
            starter.rejected += 1  # counted, never stored: junk can't fill the database
            raise HTTPException(401, "Bad signature")
        return body

    @app.post("/hooks/github", include_in_schema=False)
    async def hook_github(request: Request):
        body = await signed_body(request, s.group.github_webhook_secret, "x-hub-signature-256", "GitHub")
        event = request.headers.get("x-github-event", "")
        delivery = request.headers.get("x-github-delivery", "")
        if event == "ping":
            return {"ok": True}
        if not delivery:
            raise HTTPException(400, "Missing X-GitHub-Delivery")
        try:
            trigger = github_trigger(s, event, delivery, parse_json(body, request.headers.get("content-type", "")))
        except Rejected as e:
            raise HTTPException(e.status, str(e)) from None
        if trigger.workspace is None:  # anyone can install the app: not ours, so not worth a row
            starter.foreign += 1
            return JSONResponse({"ok": True, "ignored": True}, status_code=202)
        sha = hashlib.sha256(body).hexdigest()
        if not store.record_delivery("github", delivery, trigger.event, workspace=trigger.workspace.id, ref=trigger.ref, body_sha=sha):
            return {"ok": True, "duplicate": True}  # a retry of a delivery we already have, or a replay of one
        starter.later(trigger)
        return JSONResponse({"ok": True}, status_code=202)

    @app.post("/hooks/jira/{wid}", include_in_schema=False)
    async def hook_jira(wid: str, request: Request):
        ws = s.find_workspace(wid)
        if ws is None:  # the same answer as a bad signature: don't confirm which companies exist
            await read_capped(request)
            starter.rejected += 1
            raise HTTPException(401, "Bad signature")
        body = await signed_body(request, ws.jira_webhook_secret, "x-hub-signature", f"{ws.name}'s Jira", quiet=True)
        try:
            payload = parse_json(body)
        except Rejected as e:
            raise HTTPException(e.status, str(e)) from None
        # Jira's identifier is the same across its retries but unique only within one site: key it by company
        sha = hashlib.sha256(body).hexdigest()
        ident = request.headers.get("x-atlassian-webhook-identifier") or "sha256:" + sha
        delivery = f"{ws.id.lower()}:{ident}"
        if not jira_site_ok(ws, payload):
            # signed with this company's secret, but about another site (the site's address changed?):
            # keep a visible record, and answer 200, since Jira never retries a refusal
            host = urlsplit(str((payload.get("issue") or {}).get("self") or "")).hostname or "?"
            store.record_delivery("jira", delivery, str(payload.get("webhookEvent") or ""), outcome="rejected", workspace=ws.id,
                                  ref=str((payload.get("issue") or {}).get("key") or ""), body_sha=sha,
                                  detail={"reason": f"about another Jira site ({host}), not {ws.jira_base_url}"})
            return {"ok": True, "ignored": True}
        trigger = jira_trigger(ws, delivery, payload)
        if not store.record_delivery("jira", delivery, trigger.event, workspace=ws.id, ref=trigger.ref, body_sha=sha):
            return {"ok": True, "duplicate": True}
        starter.later(trigger)
        return {"ok": True}  # 200: Jira treats any other answer as a failed delivery

    # ---- connect your own Atlassian / GitHub accounts (group mode) ---------------------
    def back_home(next_path: str = "/", **query: str) -> RedirectResponse:
        path, _, fragment = safe_next(next_path).partition("#")  # the query goes before any #fragment
        resp = RedirectResponse(path + ("?" + urlencode(query) if query else "") + (f"#{fragment}" if fragment else ""), 302)
        resp.delete_cookie(CONNECT_COOKIE, path="/connect")
        return resp

    @app.get("/connect/{provider}", include_in_schema=False)
    async def connect_start(provider: str, request: Request, next: str = "/"):
        user = store.session_user(request.cookies.get(SESSION_COOKIE)) if group else None
        if user is None:
            return RedirectResponse("/", 302)
        connector = connectors.get(provider)
        if connector is None or tokens is None:
            return back_home(connect_error=f"Connecting {provider} isn't set up on this server.")
        state = secrets.token_urlsafe(24)
        resp = RedirectResponse(connector.authorize_url(state), 302)
        payload = {"state": state, "provider": provider, "user": user["id"], "created": time.time(), "next": safe_next(next)}
        cookie(resp, CONNECT_COOKIE, sign(payload, s.group.secret_key), 600, "/connect")
        return resp

    @app.get("/connect/{provider}/callback", include_in_schema=False)
    async def connect_done(provider: str, request: Request, code: str = "", state: str = "", error: str = "", error_description: str = ""):
        user = store.session_user(request.cookies.get(SESSION_COOKIE)) if group else None
        if user is None:
            return back_home(connect_error="Please sign in first.")
        connector = connectors.get(provider)
        if connector is None or tokens is None:
            return back_home(connect_error=f"Connecting {provider} isn't set up on this server.")
        if error:
            return back_home(connect_error=f"{connector.label} connection was cancelled: {error_description or error}")
        started = unsign(request.cookies.get(CONNECT_COOKIE), s.group.secret_key, 600)
        back = safe_next((started or {}).get("next"))
        if (not started or not code or started.get("provider") != provider or started.get("user") != user["id"]
                or not hmac.compare_digest(str(started.get("state", "")), state)):
            return back_home(back, connect_error="That connection attempt expired or came from another browser. Please try again.")
        try:
            connected = await connector.exchange(code)
        except ConnectError as e:
            return back_home(back, connect_error=str(e))
        tokens.save(user["id"], connected)
        await accounts_changed(user["id"])
        store.audit(as_actor(user), "account.connect", target=provider,
                    detail={"login": connected.login, "sites": [x.get("url") for x in (connected.sites or [])]}, ip=ip_of(request))
        return back_home(back, connected=provider)

    @app.post("/connect/{provider}/disconnect", include_in_schema=False)
    async def connect_remove(provider: str, request: Request):
        if request.headers.get("x-alchemica") != "1":
            raise HTTPException(403, "Missing X-Alchemica header")
        user = store.session_user(request.cookies.get(SESSION_COOKIE)) if group else None
        connector = connectors.get(provider)
        if user is None or connector is None:
            raise HTTPException(404, "Nothing to disconnect")
        store.delete_account(user["id"], provider, connector.host)
        await accounts_changed(user["id"])
        store.audit(as_actor(user), "account.disconnect", target=provider, ip=ip_of(request))
        return {"ok": True}

    # ---- pages -----------------------------------------------------------------------
    def signed_in(request: Request) -> dict[str, Any] | None:
        return store.session_user(request.cookies.get(SESSION_COOKIE))

    def personal_ok(request: Request) -> bool:
        return not s.server_token or hmac.compare_digest(request.cookies.get("alchemica_token", ""), s.server_token)

    @app.get("/", include_in_schema=False)
    async def index(request: Request, token: str | None = None):
        if group:  # what "/" shows depends on who is signed in: never let a browser cache it
            return app_page() if signed_in(request) else login_page()
        if s.server_token:
            if token and hmac.compare_digest(token, s.server_token):
                resp = app_page()
                resp.set_cookie("alchemica_token", token, httponly=True, samesite="strict")
                return resp
            if not personal_ok(request):
                return HTMLResponse("<p style='font-family:sans-serif'>alchemica: open the link printed by <code>alchemica serve</code> (it carries the access token).</p>", 401)
        return app_page()

    async def inner_page(request: Request, path: str, admins_only: bool = False):
        if group:
            user = signed_in(request)
            if user is None:
                return RedirectResponse(f"/auth/login?next={quote(path)}", 302)
            if admins_only:
                pr = principal_for_user(s, user, store.list_accounts(user["id"]))
                if not (pr.is_group_admin or pr.admin_workspaces()):
                    return RedirectResponse("/", 302)
            return app_page()
        return app_page() if personal_ok(request) else RedirectResponse("/", 302)

    # the installable app: these live at the site's root (a service worker covers only the path
    # it's served from, and iPhones look for /apple-touch-icon.png)
    ROOT_FILES = {
        "sw.js": ("sw.js", "text/javascript"),
        "manifest.webmanifest": ("manifest.webmanifest", "application/manifest+json"),
        "apple-touch-icon.png": ("icons/apple-touch-icon.png", "image/png"),
    }

    def root_file(name: str) -> Callable[[], Awaitable[Any]]:
        async def serve():
            rel, media = ROOT_FILES[name]
            path = APP_DIR / rel
            if not path.is_file():
                raise HTTPException(404, "The web app isn't built")
            return FileResponse(path, media_type=media, headers={"Cache-Control": "no-cache"})
        return serve

    for _name in ROOT_FILES:
        app.add_api_route(f"/{_name}", root_file(_name), methods=["GET"], include_in_schema=False)

    @app.get("/jobs/{jid}", include_in_schema=False)
    async def job_page(jid: str, request: Request):
        return await inner_page(request, f"/jobs/{jid}")

    @app.get("/settings", include_in_schema=False)
    async def settings_page(request: Request):
        return await inner_page(request, "/settings")

    @app.get("/admin", include_in_schema=False)
    async def admin_page(request: Request):
        return await inner_page(request, "/admin", admins_only=True)

    @app.get("/admin/{tab}", include_in_schema=False)
    async def admin_tab_page(tab: str, request: Request):
        return await inner_page(request, f"/admin/{tab}", admins_only=True)

    class _Static(StaticFiles):
        async def get_response(self, path: str, scope: Any):
            resp = await super().get_response(path, scope)
            # the app's built files carry a content hash in their names: they never change
            immutable = path.startswith("app/assets/") and resp.status_code == 200
            resp.headers["Cache-Control"] = "public, max-age=31536000, immutable" if immutable else "no-cache"
            return resp

    app.mount("/static", _Static(directory=STATIC), name="static")

    api = APIRouter(prefix="/api", dependencies=[Depends(guard)])
    Me = Depends(current_principal)

    # ---- per-person, per-company caching + fan-out -----------------------------------

    async def cached(p: Principal, kind: str, ws: Workspace, fetch: Callable[[], Awaitable[Any]], refresh: bool, ttl: float = WORK_TTL) -> Any:
        key = (p.user_id, kind, ws.id)
        hit = cache.get(key)
        if hit and not refresh and time.time() - hit[0] < ttl:
            return hit[1]
        value = await fetch()
        cache[key] = (time.time(), value)
        return value

    def scope(p: Principal, workspace: str | None) -> list[Workspace]:
        mine = p.visible_workspaces(s)
        if not workspace or workspace == "all":
            return mine
        ws = s.find_workspace(workspace)
        if not ws or ws not in mine:
            raise HTTPException(404, f"No workspace {workspace}")
        return [ws]

    async def fan_out(p: Principal, kind: str, workspace: str | None, which: str,
                      fetch: Callable[[Any, Workspace], Awaitable[list[dict[str, Any]]]], refresh: bool) -> dict[str, Any]:
        """Run `fetch` with this person's clients for every company in scope, in parallel.
        One site failing doesn't hide the others."""
        conn = factory.for_user(p.user_id)
        clients = conn.jira if which == "jira" else conn.gh
        results: dict[str, list[dict[str, Any]]] = {}
        errors: dict[str, str] = {}

        async def one(ws: Workspace) -> None:
            client = clients.get(ws.id)
            if not client:
                return
            try:
                results[ws.id] = await cached(p, kind, ws, lambda: fetch(client, ws), refresh)
            except Exception as e:  # noqa: BLE001
                errors[ws.id] = str(e)

        targets = scope(p, workspace)
        await asyncio.gather(*(one(w) for w in targets))
        seen: set[str] = set()
        items: list[dict[str, Any]] = []
        for ws in targets:  # keep config order; drop duplicates when companies share a GitHub org
            for item in results.get(ws.id, []):
                key = item.get("url") or f"{ws.id}:{item.get('key')}"
                if key not in seen:
                    seen.add(key)
                    items.append(item)
        enabled = [w.id for w in targets if w.id in clients]
        return {"enabled": bool(enabled), "workspaces": enabled, "items": items, "errors": errors}

    def latest_jobs(p: Principal) -> dict[str, dict[str, Any]]:
        latest: dict[str, dict[str, Any]] = {}
        for j in store.list_jobs(500, visible_to=p):  # newest first
            key = f"{j['workspace']}:{j['ref']}"
            if j["ref"] and key not in latest:
                latest[key] = {"id": j["id"], "status": j["status"], "pr_url": j["pr_url"]}
        return latest

    # ---- identity + config -----------------------------------------------------------
    @api.get("/me")
    async def me(refresh: bool = False, p: Principal = Me) -> dict[str, Any]:
        conn = factory.for_user(p.user_id)
        out: dict[str, Any] = {"title": s.title, "mode": "group" if group else "personal", "user": p.describe(), "workspaces": {},
                               "is_admin": p.is_group_admin or bool(p.admin_workspaces()),
                               "sign_in_with": s.group.oidc.label if group else None,
                               "budgets": [b.to_dict() for b in mgr.budgets.for_person(p.user_id, p.email, list(p.memberships))]}

        async def one(ws: Workspace) -> None:
            entry: dict[str, Any] = {"jira": None, "github": None, "errors": {}}
            if ws.id in conn.jira:
                try:
                    entry["jira"] = await cached(p, "me.jira", ws, conn.jira[ws.id].myself, refresh, ME_TTL)
                except Exception as e:  # noqa: BLE001
                    entry["errors"]["jira"] = str(e)
            if ws.id in conn.gh:
                try:
                    entry["github"] = await cached(p, "me.gh", ws, conn.gh[ws.id].viewer, refresh, ME_TTL)
                except Exception as e:  # noqa: BLE001
                    entry["errors"]["github"] = str(e)
            out["workspaces"][ws.id] = entry

        await asyncio.gather(*(one(w) for w in p.visible_workspaces(s)))
        return out

    @api.get("/me/usage")
    async def my_usage(p: Principal = Me) -> dict[str, Any]:
        """What you spent this month, in total and per company, and how many jobs you started."""
        start, end, label = month_bounds()
        by_ws = store.spend_by("workspace", start, end, user_id=p.user_id)
        jobs = store.job_counts(start, end, owner_id=p.user_id)
        names = {w.id.lower(): w.name for w in s.workspaces}
        return {
            "month": label,
            "spent_usd": round(sum(v["cost"] for v in by_ws.values()), 4),
            "calls": sum(v["calls"] for v in by_ws.values()),
            "by_company": [{"id": ws, "name": names.get(ws.lower(), ws), "spent_usd": round(v["cost"], 4)}
                           for ws, v in sorted(by_ws.items(), key=lambda kv: -kv[1]["cost"])],
            "jobs": sum(sum(st.values()) for st in jobs.values()),
        }

    @api.get("/me/preferences")
    async def my_preferences(p: Principal = Me) -> dict[str, Any]:
        """Your notification and automation choices, and what each one means here."""
        stored = store.get_preferences(p.user_id) if store.get_user(p.user_id) else {}
        rules = [{"id": w.id, "name": w.name, "rule": w.auto_rule_text()} for w in p.visible_workspaces(s)
                 if w.auto_on and w.id.lower() in p.memberships]
        return {
            "preferences": prefs.effective(stored),
            "events": prefs.NOTIFY_EVENTS,
            "slack_dm": bool(p.email) and (bool(s.notifications.slack_bot_token)
                                           or any(w.slack_bot_token for w in p.visible_workspaces(s))),
            "auto_rules": rules,
            "auto_available": group and bool(rules),
        }

    @api.put("/me/preferences")
    async def set_my_preferences(body: PrefsIn, p: Principal = Me) -> dict[str, Any]:
        if not store.get_user(p.user_id):
            store.ensure_user(p.user_id, p.email, p.name, p.is_group_admin)
        before = prefs.effective(store.get_preferences(p.user_id))
        update = {k: v for k, v in body.model_dump().items() if v is not None}
        try:
            after = prefs.merge(store.get_preferences(p.user_id), update)
        except ValueError as e:
            raise HTTPException(400, str(e)) from None
        store.set_preferences(p.user_id, after)
        if after["auto_start"] != before["auto_start"]:  # it spends money in your name: worth a record
            store.audit(p, "prefs.auto_start", detail={"now": after["auto_start"]})
        return {"preferences": after}

    # ---- notifications on your devices (Web Push) -----------------------------------
    def _ensure_user(p: Principal) -> None:
        if not store.get_user(p.user_id):
            store.ensure_user(p.user_id, p.email, p.name, p.is_group_admin)

    @api.get("/me/push")
    async def my_push(p: Principal = Me) -> dict[str, Any]:
        """Whether push notifications are set up here, and your devices (endpoints stay private:
        only their hashes, so a browser can tell whether it's one of them)."""
        vapid = s.notifications.vapid()
        devices = [{"id": d["id"], "label": d["label"], "created_at": d["created_at"], "last_used_at": d["last_used_at"],
                    "endpoint_sha": hashlib.sha256(d["endpoint"].encode()).hexdigest()} for d in store.push_subscriptions_for(p.user_id)]
        return {"available": vapid is not None, "public_key": vapid.public_key if vapid else None, "devices": devices}

    @api.post("/me/push")
    async def add_push(body: PushIn, p: Principal = Me) -> dict[str, Any]:
        from .webpush import host_allowed, unb64u

        if s.notifications.vapid() is None:
            raise HTTPException(409, "Push notifications aren't set up on this server (ALCHEMICA_VAPID_PRIVATE_KEY)")
        if not host_allowed(body.endpoint) or len(body.endpoint) > 1000:
            raise HTTPException(400, "That isn't a push service alchemica can send to")
        try:
            if len(unb64u(body.keys.p256dh)) != 65 or len(unb64u(body.keys.auth)) < 16:
                raise ValueError
        except ValueError:
            raise HTTPException(400, "That subscription's keys aren't valid") from None
        _ensure_user(p)
        sid = store.save_push_subscription(p.user_id, body.endpoint, body.keys.p256dh, body.keys.auth, body.label.strip()[:120])
        return {"ok": True, "id": sid}

    @api.post("/me/push/remove")
    async def remove_push(body: PushRemoveIn, p: Principal = Me) -> dict[str, Any]:
        if body.endpoint is None and body.id is None:
            raise HTTPException(400, "Say which device")
        n = store.delete_push_subscription(user_id=p.user_id, endpoint=body.endpoint, sub_id=body.id)
        return {"ok": True, "removed": n}

    @api.post("/me/push/test")
    async def test_push(p: Principal = Me) -> dict[str, Any]:
        if s.notifications.vapid() is None:
            raise HTTPException(409, "Push notifications aren't set up on this server")
        if not store.push_subscriptions_for(p.user_id):
            raise HTTPException(400, "Turn on notifications on this device first")
        base = s.group.public_url or f"http://{s.server_host}:{s.server_port}"
        msg = {"headline": "Test notification", "ref": "", "title": "", "company": "",
               "text": "Notifications from alchemica arrive like this.", "links": [("Open alchemica", f"{base.rstrip('/')}/settings#automation")]}
        nid = store.enqueue_notification("test", "webpush", p.user_id, msg, user_id=p.user_id)
        return {"queued": nid}

    @api.get("/accounts")
    async def accounts_api(p: Principal = Me) -> dict[str, Any]:
        """Which of your own accounts are connected, for the connect / reconnect UI."""
        if not group:
            return {"mode": "personal", "providers": {}}
        mine = {a["provider"]: a for a in store.list_accounts(p.user_id)}
        out: dict[str, Any] = {}
        for name, connector in connectors.items():
            acct = mine.get(name)
            entry: dict[str, Any] = {
                "label": connector.label,
                "connected": acct is not None,
                "status": acct["status"] if acct else None,
                "login": acct["login"] if acct else None,
                "name": acct["name"] if acct else None,
                "connect_url": f"/connect/{name}",
            }
            if name == "atlassian" and acct:
                entry["sites"] = [
                    {"name": site["name"], "url": site["url"],
                     "workspace": next((w.id for w in s.workspaces if site_for(w, [site])), None)}
                    for site in acct["sites"] or []
                ]
            if isinstance(connector, GitHubConnector):
                entry["install_url"] = connector.install_url
            out[name] = entry
        return {"mode": "group", "providers": out}

    @api.get("/config")
    async def config(p: Principal = Me) -> dict[str, Any]:
        return {
            "title": s.title,
            "mode": "group" if group else "personal",
            "version": __version__,
            "workspaces": [w.public() for w in p.visible_workspaces(s)],
            "auto_publish": s.auto_publish,
            "draft_pr": s.draft_pr,
            "agent": {"backend": s.agent.backend, "model": s.agent.model, "effort": s.agent.effort, "max_budget_usd": s.agent.max_budget_usd},
            "steps": s.tasks.describe(),
            "max_concurrent_jobs": s.max_concurrent_jobs,
            "session_days": s.group.session_days if group else None,
            "config_path": str(s.config_path) if s.config_path and p.is_group_admin else None,
        }

    @api.get("/workspaces")
    async def workspaces(p: Principal = Me) -> list[dict[str, Any]]:
        return [w.public() for w in p.visible_workspaces(s)]

    # ---- your work, across companies -------------------------------------------------
    @api.get("/work/jira")
    async def work_jira(workspace: str = "all", refresh: bool = False, p: Principal = Me) -> dict[str, Any]:
        async def fetch(client: Any, ws: Workspace) -> list[dict[str, Any]]:
            return [i.to_dict() | {"repo": ws.resolve_repo(i)} for i in await client.search()]

        data = await fan_out(p, "jira", workspace, "jira", fetch, refresh)
        jobs = latest_jobs(p)
        data["items"] = [i | {"job": jobs.get(f"{i['workspace']}:{i['key']}")} for i in data["items"]]
        return data

    @api.get("/work/github/issues")
    async def work_gh_issues(workspace: str = "all", refresh: bool = False, p: Principal = Me) -> dict[str, Any]:
        async def fetch(client: Any, ws: Workspace) -> list[dict[str, Any]]:
            return [i.to_dict() | {"repo": i.repo_hint} for i in await client.assigned_issues()]

        data = await fan_out(p, "issues", workspace, "gh", fetch, refresh)
        jobs = latest_jobs(p)
        data["items"] = [i | {"job": jobs.get(f"{i['workspace']}:{i['key']}")} for i in data["items"]]
        return data

    @api.get("/work/github/prs")
    async def work_gh_prs(workspace: str = "all", refresh: bool = False, p: Principal = Me) -> dict[str, Any]:
        return await fan_out(p, "prs", workspace, "gh", lambda c, ws: c.my_prs(), refresh)

    @api.get("/work/github/reviews")
    async def work_gh_reviews(workspace: str = "all", refresh: bool = False, p: Principal = Me) -> dict[str, Any]:
        return await fan_out(p, "reviews", workspace, "gh", lambda c, ws: c.review_requests(), refresh)

    # ---- jobs ------------------------------------------------------------------------
    @api.get("/jobs")
    async def list_jobs(limit: int = 100, workspace: str | None = None, p: Principal = Me) -> list[dict[str, Any]]:
        jobs = store.list_jobs(limit, visible_to=p)
        return [j for j in jobs if not workspace or workspace == "all" or j["workspace"] == workspace]

    @api.post("/jobs")
    async def create_job(body: JobIn, p: Principal = Me) -> dict[str, Any]:
        if body.source not in ("jira", "github", "adhoc"):
            raise HTTPException(400, "source must be jira, github or adhoc")
        spec = JobSpec(
            source=body.source,  # type: ignore[arg-type]
            ref=body.ref.strip(),
            workspace=body.workspace or None,
            repo=body.repo or None,
            base_branch=body.base_branch or None,
            instructions=body.instructions,
            auto_publish=body.auto_publish,
        )
        return await mgr.submit(spec, by=p)

    @api.get("/jobs/{jid}")
    async def get_job(jid: str, events: bool = True, p: Principal = Me) -> dict[str, Any]:
        job = mgr.get_job_for(jid, p)
        return {"job": job, "events": store.events(job["id"]) if events else []}

    @api.get("/jobs/{jid}/diff")
    async def job_diff(jid: str, p: Principal = Me) -> dict[str, str]:
        return await mgr.diff(jid, by=p)

    @api.get("/jobs/{jid}/steps")
    async def job_steps(jid: str, p: Principal = Me) -> list[dict[str, Any]]:
        job = mgr.get_job_for(jid, p)
        return [t.describe() for t in s.tasks.manual(job["workspace"], job["repo"] or "")]

    @api.post("/jobs/{jid}/steps/{name}")
    async def run_step(jid: str, name: str, p: Principal = Me) -> dict[str, Any]:
        return await mgr.run_step(jid, name, by=p)

    @api.post("/jobs/{jid}/cancel")
    async def cancel(jid: str, p: Principal = Me) -> dict[str, Any]:
        return await mgr.cancel(jid, by=p)

    @api.post("/jobs/{jid}/approve")
    async def approve(jid: str, p: Principal = Me) -> dict[str, Any]:
        return await mgr.approve(jid, by=p)

    @api.post("/jobs/{jid}/retry")
    async def retry(jid: str, p: Principal = Me) -> dict[str, Any]:
        return await mgr.retry(jid, by=p)

    @api.post("/jobs/{jid}/message")
    async def message(jid: str, body: TextIn, p: Principal = Me) -> dict[str, Any]:
        if not body.text.strip():
            raise HTTPException(400, "Empty message")
        return await mgr.follow_up(jid, body.text.strip(), by=p)

    @api.get("/steps")
    async def steps() -> list[dict[str, Any]]:
        return s.tasks.describe()

    @api.post("/command")
    async def command(body: TextIn, p: Principal = Me) -> dict[str, Any]:
        cmd = parse(body.text, s)
        if cmd.action == "help":
            return {"message": cmd.text}
        if cmd.action == "jobs":
            jobs = store.list_jobs(20, visible_to=p)
            return {"message": "\n".join(f"{j['id']}  {j['status']:<18} {j['workspace']:<12} {j['ref'] or j['title']}" for j in jobs) or "No jobs yet."}
        if cmd.action == "steps":
            lines = [f"{t['name']:<14} {t['hook']:<15} {t['kind']:<4} {t.get('cmd') or t.get('message', '')[:50]}" for t in s.tasks.describe()]
            return {"message": "\n".join(lines) or "No custom steps defined. Add [[tasks]] to alchemica.toml or an alchemica_init.py."}
        if cmd.action == "companies":
            conn = factory.for_user(p.user_id)
            lines = [f"{w.id:<14} {w.name:<24} jira:{'✓' if w.id in conn.jira else '–'} github:{'✓' if w.id in conn.gh else '–'} org:{w.org}"
                     for w in p.visible_workspaces(s)]
            return {"message": "\n".join(lines) or "You aren't a member of any company yet."}
        if cmd.action == "build":
            assert cmd.spec
            job = await mgr.submit(cmd.spec, by=p)
            ws = s.workspace(job["workspace"])
            return {"message": f"Started job {job['id']} for {job['ref'] or job['title']} ({ws.name}).", "job": job}
        jid = cmd.job or ""
        if cmd.action == "cancel":
            job = await mgr.cancel(jid, by=p)
        elif cmd.action == "approve":
            job = await mgr.approve(jid, by=p)
        elif cmd.action == "retry":
            job = await mgr.retry(jid, by=p)
        elif cmd.action == "message":
            job = await mgr.follow_up(jid, cmd.text, by=p)
        elif cmd.action == "step":
            job = await mgr.run_step(jid, cmd.text, by=p)
        else:
            raise HTTPException(400, f"Unsupported command {cmd.action}")
        return {"message": f"{cmd.action}: job {job['id']} is now {job['status']}.", "job": job}

    # ---- live streams (Server-Sent Events) -------------------------------------------
    def _sse(event: str, data: Any, id_: int | None = None) -> str:
        head = f"id: {id_}\n" if id_ is not None else ""
        return f"{head}event: {event}\ndata: {json.dumps(data, default=str)}\n\n"

    async def _pump(request: Request, key: str, replay: list[dict[str, Any]], snapshot: Any,
                    allow: Callable[[dict[str, Any]], bool] = lambda job: True):
        q = mgr.subscribe(key)
        try:
            last = 0
            for ev in replay:
                last = ev["id"]
                yield _sse("event", ev, ev["id"])
            if snapshot is not None:
                yield _sse("job", snapshot)
            while not await request.is_disconnected():
                try:
                    msg = await asyncio.wait_for(q.get(), timeout=15)
                except asyncio.TimeoutError:
                    yield ": keep-alive\n\n"
                    continue
                if msg["kind"] == "event":
                    if msg["event"]["id"] <= last:
                        continue
                    last = msg["event"]["id"]
                    yield _sse("event", msg["event"], last)
                elif allow(msg["job"]):
                    yield _sse("job", msg["job"])
        finally:
            mgr.unsubscribe(q, key)

    headers = {"Cache-Control": "no-cache", "X-Accel-Buffering": "no"}

    @api.get("/jobs/{jid}/stream")
    async def job_stream(jid: str, request: Request, after: int = 0, p: Principal = Me):
        job = mgr.get_job_for(jid, p)
        after = int(request.headers.get("last-event-id") or after)
        gen = _pump(request, job["id"], store.events(job["id"], after=after), job)
        return StreamingResponse(gen, media_type="text/event-stream", headers=headers)

    @api.get("/stream")
    async def all_stream(request: Request, p: Principal = Me):
        return StreamingResponse(_pump(request, "*", [], None, allow=p.can_see), media_type="text/event-stream", headers=headers)

    @api.get("/health")
    async def health() -> dict[str, Any]:
        """`app` is the web app's build: an open page compares it with its own to offer a reload."""
        build = APP_DIR / "build.json"
        try:
            app_id = json.loads(build.read_text()).get("id", "") if build.is_file() else ""
        except (OSError, ValueError):
            app_id = ""
        return {"ok": True, "version": __version__, "app": app_id}

    api.include_router(build_admin_router(s, store, mgr.budgets, Me, webhook_rejected=lambda: starter.rejected,
                                        webhook_foreign=lambda: starter.foreign))
    app.include_router(api)
    return app
