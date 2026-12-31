"""Group-mode demo: stand-in Google sign-in, stand-in Atlassian + GitHub consent, mocked APIs, dry-run agent.

For trying the dashboard locally: nothing here talks to real Jira, GitHub, an identity provider
or Claude, and the fake sign-in is for demos only. Its data lives in a temporary folder and is
reset on every start.

    .venv/bin/python dev/demo_group.py .        # then open http://localhost:21399
"""

import base64
import hashlib
import html
import json
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from urllib.parse import parse_qs, urlencode

import httpx
import uvicorn
from fastapi import Request
from fastapi.responses import HTMLResponse, RedirectResponse

PROJECT = Path(sys.argv[1]) if len(sys.argv) > 1 else Path(__file__).resolve().parents[1]
sys.path.insert(0, str(PROJECT))

import alchemica.auth.connect as connect_mod  # noqa: E402
from alchemica.auth.crypto import Cipher  # noqa: E402
from alchemica.config import (  # noqa: E402
    AgentConfig, AtlassianAppConfig, GitHubAppConfig, GroupConfig, OIDCConfig, RepoRule, Settings, Workspace,
)
from alchemica.server import create_app  # noqa: E402
from alchemica.tasks import CmdTask, LLMTask, TaskRegistry  # noqa: E402

BASE = "http://localhost:21399"
ROOT = Path(tempfile.gettempdir()) / "alchemica-demo-group"
shutil.rmtree(ROOT, ignore_errors=True)
REMOTES = ROOT / "remotes"
b64 = lambda b: base64.urlsafe_b64encode(b).rstrip(b"=").decode()  # noqa: E731


def git(cwd, *a):
    subprocess.run(["git", *a], cwd=cwd, check=True, capture_output=True)


for repo in ("code-alchemica/web-app", "code-alchemica/api", "acme-logistics/warehouse"):
    bare = REMOTES / f"{repo}.git"
    bare.mkdir(parents=True)
    git(bare, "init", "--bare", "-b", "main")
    seed = ROOT / "seeds" / repo
    seed.mkdir(parents=True)
    git(seed, "init", "-b", "main")
    (seed / "README.md").write_text(f"# {repo}\n")
    git(seed, "add", ".")
    git(seed, "-c", "user.name=demo", "-c", "user.email=demo@example.com", "commit", "-m", "init")
    git(seed, "push", str(bare), "main")


def issue(key, summary, status, prio, project):
    return {"key": key, "fields": {"summary": summary, "status": {"name": status}, "issuetype": {"name": "Story"},
            "priority": {"name": prio}, "project": {"key": project}, "labels": [], "components": [],
            "updated": "2026-11-14T08:00:00.000+0000",
            "description": {"type": "doc", "version": 1, "content": [{"type": "paragraph", "content": [{"type": "text", "text": "As a user I want this."}]}]},
            "comment": {"comments": []}}}


ISSUES = {
    "alchemica": [issue("WEB-142", "Add a dark mode toggle to the header", "To Do", "High", "WEB"),
                  issue("API-87", "Expose /health and /ready endpoints", "To Do", "Medium", "API")],
    "acme": [issue("OPS-7", "Pallet scanner times out on slow Wi-Fi", "In Progress", "Highest", "OPS"),
             issue("WMS-31", "Show bin location on pick list", "To Do", "Medium", "WMS")],
}
SITES = {
    "alchemica": {"id": "cloud-alchemica", "url": "https://code-alchemica.atlassian.net", "name": "Code Alchemica"},
    "acme": {"id": "cloud-acme", "url": "https://acme-logistics.atlassian.net", "name": "Acme Logistics"},
    "other": {"id": "cloud-other", "url": "https://erins-side-project.atlassian.net", "name": "Erin's side project"},
}
PEOPLE = {  # who can sign in, and which Jira sites their Atlassian account can open
    "alice@alchemica.demo": ["alchemica"],
    "carol@acme.demo": ["acme"],
    "erin@partners.demo": ["alchemica", "acme", "other"],
    "mallory@gmail.demo": [],
}

# ---- stand-in providers: what the server calls (server-to-server) ----------------------------
IDP = "https://idp.demo"
CODES: dict = {}
ACCESS: dict = {}  # access token -> email


def issue_tokens(kind, who):
    n = len(ACCESS) + 1
    ACCESS[f"{kind}-access-{n}"] = who
    return {"access_token": f"{kind}-access-{n}", "refresh_token": f"{kind}-refresh-{n}", "expires_in": 3600}


def providers(req: httpx.Request) -> httpx.Response:
    host, path = req.url.host, req.url.path
    bearer = req.headers.get("authorization", "").removeprefix("Bearer ")
    if host == "idp.demo" and path == "/.well-known/openid-configuration":
        return httpx.Response(200, json={"issuer": IDP, "authorization_endpoint": f"{BASE}/fake-idp/authorize", "token_endpoint": f"{IDP}/token"})
    if host == "idp.demo" and path == "/token":
        form = {k: v[0] for k, v in parse_qs(req.content.decode()).items()}
        e = CODES.pop(form.get("code"), None)
        if not e or b64(hashlib.sha256(form["code_verifier"].encode()).digest()) != e["challenge"]:
            return httpx.Response(400, json={"error": "invalid_grant"})
        now = time.time()
        claims = {"iss": IDP, "aud": "demo-client", "iat": now, "exp": now + 600, "sub": "sub-" + e["who"],
                  "email": e["who"], "email_verified": True, "name": e["who"].split("@")[0].title(), "nonce": e["nonce"]}
        return httpx.Response(200, json={"access_token": "at", "id_token": f"{b64(b'{}')}.{b64(json.dumps(claims).encode())}.sig"})
    if host == "auth.atlassian.com" and path == "/oauth/token":
        body = json.loads(req.content)
        e = CODES.pop(body.get("code", ""), None) if body["grant_type"] == "authorization_code" else {"who": ACCESS.get(body.get("refresh_token", "").replace("refresh", "access"))}
        return httpx.Response(200, json=issue_tokens("atl", e["who"])) if e and e.get("who") else httpx.Response(403, json={"error": "invalid_grant"})
    if host == "api.atlassian.com" and path == "/me":
        who = ACCESS.get(bearer)
        return httpx.Response(200, json={"account_id": "atl-" + who, "email": who, "name": who.split("@")[0].title()})
    if host == "api.atlassian.com" and path == "/oauth/token/accessible-resources":
        return httpx.Response(200, json=[SITES[s] for s in PEOPLE.get(ACCESS.get(bearer, ""), [])])
    if host == "localhost" and path == "/fake-github/login/oauth/access_token":
        form = {k: v[0] for k, v in parse_qs(req.content.decode()).items()}
        e = CODES.pop(form.get("code", ""), None)
        return httpx.Response(200, json=issue_tokens("gh", e["who"]) if e else {"error": "bad_verification_code"})
    if host == "api.github.com" and path == "/user":
        who = ACCESS.get(bearer, "someone@x")
        return httpx.Response(200, json={"id": abs(hash(who)) % 10**6, "login": who.split("@")[0] + "-gh", "name": who.split("@")[0].title()})
    return httpx.Response(404, json={"unhandled": f"{host}{path}"})


def jira_for(ws):
    def handler(req):
        if req.headers.get("authorization", "").removeprefix("Bearer ") not in ACCESS:
            return httpx.Response(401, json={})
        p = req.url.path
        if p.endswith("/myself"):
            return httpx.Response(200, json={"displayName": ACCESS[req.headers["authorization"][7:]].split("@")[0].title(), "accountId": "1"})
        if p.endswith("/search/jql"):
            return httpx.Response(200, json={"issues": ISSUES[ws.id]})
        for i in ISSUES[ws.id]:
            if p.endswith(f"/issue/{i['key']}"):
                return httpx.Response(200, json=i)
        if p.endswith("/comment"):
            return httpx.Response(201, json={})
        if p.endswith("/transitions"):
            return httpx.Response(200, json={"transitions": []})
        return httpx.Response(404, json={})
    return httpx.MockTransport(handler)


def gh_for(ws):
    def handler(req):
        if req.headers.get("authorization", "").removeprefix("Bearer ") not in ACCESS:
            return httpx.Response(401, json={"message": "Bad credentials"})
        p = req.url.path
        if p == "/user":
            return httpx.Response(200, json={"login": "you-gh"})
        if p == "/search/issues":
            return httpx.Response(200, json={"items": []})
        if p.endswith("/pulls") and req.method == "GET":
            return httpx.Response(200, json=[])
        if p.endswith("/pulls"):
            return httpx.Response(201, json={"html_url": f"https://github.com/{ws.org}/x/pull/60", "number": 60, "draft": True})
        if p.startswith("/repos/"):
            return httpx.Response(200, json={"default_branch": "main"})
        return httpx.Response(404, json={})
    return httpx.MockTransport(handler)


# ---- settings -------------------------------------------------------------------------------
connect_mod.ATLASSIAN_AUTHORIZE = f"{BASE}/fake-atlassian/authorize"  # the browser goes to our stand-in page
GH_WEB = f"{BASE}/fake-github"
common = dict(git_base_url=f"file://{REMOTES}", github_web_url=GH_WEB)
s = Settings(
    title="Alchemica Group",
    workspaces=[
        Workspace(id="alchemica", name="Code Alchemica", org="code-alchemica", jira_base_url=SITES["alchemica"]["url"],
                  email_domains=["alchemica.demo"],
                  repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"], test_command="test -f ALCHEMICA_NOTES.md"),
                         RepoRule(repo="code-alchemica/api", projects=["API"])], **common),
        Workspace(id="acme", name="Acme Logistics", org="acme-logistics", jira_base_url=SITES["acme"]["url"],
                  email_domains=["acme.demo"], admins=["carol@acme.demo"],
                  repos=[RepoRule(repo="acme-logistics/warehouse", projects=["OPS", "WMS"])], **common),
    ],
    home=ROOT / "home", git_author_name="alchemica demo", git_author_email="demo@example.com",
    agent=AgentConfig(backend="dry-run"),
    group=GroupConfig(
        enabled=True, public_url=BASE, admins=["gina@alchemica.demo"],
        allowed_domains=["alchemica.demo", "acme.demo", "partners.demo"], secret_key="d" * 48,
        oidc=OIDCConfig(issuer=IDP, client_id="demo-client", client_secret="demo-secret", label="Google"),
        atlassian=AtlassianAppConfig(client_id="atl-demo", client_secret="atl-secret"),
        github=GitHubAppConfig(client_id="gh-demo", client_secret="gh-secret", slug="alchemica-demo", web_url=GH_WEB),
        encryption_keys=[Cipher.generate_key()],
    ),
)
# Phase 6 in the demo: rules, channels and secrets are placeholders. This demo has no worker, so
# nothing is ever sent anywhere; the admin page just shows what is set up.
_alch, _acme = s.find_workspace("alchemica"), s.find_workspace("acme")
_alch.auto_on, _alch.auto_label = "label", "alchemica"
_acme.auto_on, _acme.auto_statuses = "status", ["Selected for Development"]
_alch.slack_webhook_url = "https://hooks.slack.com/services/DEMO/DEMO/not-a-real-webhook"
_acme.teams_webhook_url = "https://demo.environment.api.powerplatform.com/powerautomate/automations/direct/workflows/demo?sig=not-real"
_acme.jira_webhook_secret = "demo-secret"
s.group.github_webhook_secret = "demo-secret"
s.notifications.slack_bot_token = "xoxb-demo-not-real"
from alchemica.webpush import Vapid  # noqa: E402

s.notifications.vapid_private_key = Vapid.generate().private_value()  # device notifications work in the demo (a fresh key each run)
s.tasks = TaskRegistry()
lint, changelog = CmdTask("lint", cmd="test -f ALCHEMICA_NOTES.md"), LLMTask("changelog", message="Add a CHANGELOG entry for {key}")
lint >> changelog
s.tasks.add(lint, changelog, CmdTask("e2e", cmd="echo e2e for $ALCHEMICA_KEY", hook="manual"))

mock = httpx.MockTransport(providers)
app = create_app(s, oidc_transport=mock, oauth_transport=mock, jira_transport=jira_for, gh_transport=gh_for,
                 embedded_worker=True)  # jobs you start in the demo really run (with the dry-run agent)


def page(title, intro, links):
    rows = "".join(f'<a class="login-button" href="{html.escape(href)}">{html.escape(label)}</a>' for label, href in links)
    return HTMLResponse(f'<link rel="stylesheet" href="/static/app.css"><body class="login-body"><main class="login-card">'
                        f'<h1>{html.escape(title)}</h1><p class="muted">{html.escape(intro)}</p>{rows}</main></body>')


@app.get("/fake-idp/authorize")
async def fake_idp(request: Request, pick: str = ""):
    q = dict(request.query_params)
    if pick:
        code = secrets.token_hex(8)
        CODES[code] = {"who": pick, "nonce": q["nonce"], "challenge": q["code_challenge"]}
        return RedirectResponse(q["redirect_uri"] + "?" + urlencode({"code": code, "state": q["state"]}), 302)
    base = {k: v for k, v in q.items() if k != "pick"}
    return page("Demo sign-in (stands in for Google)", "Choose an account:",
                [(p, "/fake-idp/authorize?" + urlencode(base | {"pick": p})) for p in [*PEOPLE, "gina@alchemica.demo"]])


def consent(provider, request: Request, pick: str):
    q = dict(request.query_params)
    if pick:
        code = secrets.token_hex(8)
        CODES[code] = {"who": pick}
        return RedirectResponse(q["redirect_uri"] + "?" + urlencode({"code": code, "state": q["state"]}), 302)
    base = {k: v for k, v in q.items() if k != "pick"}
    path = "/fake-atlassian/authorize" if provider == "Atlassian" else "/fake-github/login/oauth/authorize"
    return page(f"{provider} (demo)", f"alchemica wants to use your {provider} account. Continue as:",
                [(p, f"{path}?" + urlencode(base | {"pick": p})) for p in PEOPLE if not p.startswith("mallory")])


@app.get("/fake-atlassian/authorize")
async def fake_atlassian(request: Request, pick: str = ""):
    return consent("Atlassian", request, pick)


@app.get("/fake-github/login/oauth/authorize")
async def fake_github(request: Request, pick: str = ""):
    return consent("GitHub", request, pick)


@app.get("/demo-login")
async def demo_login(who: str = "erin@partners.demo", connect: int = 1, next: str = "/"):
    """Demo only: sign in as someone (and connect their accounts) without clicking through."""
    from alchemica.auth.connect import Connected, TokenSet
    store, tokens = app.state.store, app.state.tokens
    user = store.upsert_oidc_user(IDP, "sub-" + who, who, who.split("@")[0].title(), who in s.group.admins)
    if connect:
        for kind, provider, host in (("atl", "atlassian", "atlassian.com"), ("gh", "github", tokens.connectors["github"].host)):
            t = issue_tokens(kind, who)
            sites = [SITES[x] | {"url": SITES[x]["url"]} for x in PEOPLE.get(who, [])] if provider == "atlassian" else None
            tokens.save(user["id"], Connected(provider, host, "x-" + who, who if provider == "atlassian" else who.split("@")[0] + "-gh",
                                              who.split("@")[0].title(), TokenSet(t["access_token"], t["refresh_token"], time.time() + 3600), sites))
    token = store.create_session(user["id"], 1, "demo")
    from alchemica.auth.principal import Principal
    store.audit(Principal(user["id"], who, user["name"]), "auth.sign_in", detail={"issuer": IDP}, ip="127.0.0.1")
    resp = RedirectResponse(next if next.startswith("/") else "/", 302)
    resp.set_cookie("alc_session", token, httponly=True, samesite="lax", path="/")
    return resp


def seed_month() -> None:
    """Demo only: a believable month of spend, budgets, jobs and audit entries."""
    import random
    from alchemica.auth.principal import Principal
    from alchemica.budgets import month_bounds
    from alchemica.db import audit, jobs, usage
    store = app.state.store
    rnd = random.Random(7)
    people = {}
    for email, name in (("gina@alchemica.demo", "Gina Hartono"), ("alice@alchemica.demo", "Alice Wibowo"), ("dan@alchemica.demo", "Dan Prasetyo"),
                        ("carol@acme.demo", "Carol Santoso"), ("erin@partners.demo", "Erin")):
        u = store.upsert_oidc_user(IDP, "sub-" + email, email, name, email in s.group.admins)
        people[email] = Principal(u["id"], email, name)
    start, _, _ = month_bounds()
    today = int((time.time() - start) // 86400) + 1
    who_ws = [("alice@alchemica.demo", "alchemica", 1.0), ("dan@alchemica.demo", "alchemica", 1.4), ("erin@partners.demo", "alchemica", .6),
              ("erin@partners.demo", "acme", .9), ("carol@acme.demo", "acme", 1.1), ("gina@alchemica.demo", "alchemica", .3)]
    with store.engine.begin() as conn:
        for day in range(today):
            weekend = (time.gmtime(start + day * 86400).tm_wday >= 5)
            for email, ws, weight in who_ws:
                if weekend and rnd.random() < .7:
                    continue
                for _ in range(rnd.randint(2, 9)):
                    model = rnd.choices(["claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"], [6, 3, 1])[0]
                    cost = round(rnd.uniform(.05, .55) * weight * {"claude-opus-5-5": 1, "claude-sonnet-5-5": .45, "claude-haiku-5-5": .12}[model], 4)
                    conn.execute(usage.insert().values(job_id="seed", key_id="seed", user_id=people[email].user_id, workspace=ws, model=model,
                                                       input_tokens=int(cost * 180000), output_tokens=int(cost * 9000), cost_usd=cost,
                                                       at=start + day * 86400 + rnd.randint(8, 19) * 3600 + rnd.randint(0, 3599)))
    gina = people["gina@alchemica.demo"]
    for scope, usd in (("group", 400), ("company:acme", 30), ("person:" + people["dan@alchemica.demo"].user_id, 18),
                       ("person:" + people["erin@partners.demo"].user_id, 25)):
        store.set_budget(scope, usd, gina.user_id)
        store.audit(gina, "budget.set", scope.split(":")[1] if scope.startswith("company") else "", scope, {"was": None, "now": usd})
    samples = [("alice@alchemica.demo", "alchemica", "WEB-142", "Add a dark mode toggle to settings", "done", "https://github.com/code-alchemica/web-app/pull/311"),
               ("dan@alchemica.demo", "alchemica", "API-87", "Expose /health and /ready endpoints", "awaiting_approval", None),
               ("carol@acme.demo", "acme", "OPS-7", "Pallet scanner times out on slow Wi-Fi", "failed", None),
               ("erin@partners.demo", "acme", "WMS-31", "Show bin location on pick list", "running", None),
               ("erin@partners.demo", "alchemica", "WEB-150", "Fix flaky checkout test", "done", "https://github.com/code-alchemica/web-app/pull/318")]
    for i, (email, ws, ref, title, status, pr) in enumerate(samples):
        j = store.create_job("jira", ref, {"source": "jira", "ref": ref}, title=title, workspace=ws, owner_id=people[email].user_id)
        store.update_job(j["id"], status=status, pr_url=pr, cost_usd=round(rnd.uniform(.4, 3.2), 2),
                         error="The agent stopped before finishing: it used all its turns." if status == "failed" else None)
        store.audit(people[email], "job.submit", ws, j["id"], {"ref": ref, "source": "jira"})
        if status == "done":
            store.audit(people[email], "job.approve", ws, j["id"], {"ref": ref})
            store.audit(None, "job.published", ws, j["id"], {"owner": people[email].user_id, "repo": f"{ws}/repo", "pr_url": pr})
    store.audit(people["dan@alchemica.demo"], "access.denied", "acme", "c0ffee12", {"wanted": "act", "owner": people["carol@acme.demo"].user_id})
    store.audit(None, "auth.refused", detail={"reason": "email domain not allowed"}, ip="203.0.113.9", actor_email="mallory@gmail.demo")
    store.audit(people["erin@partners.demo"], "account.connect", target="atlassian", detail={"login": "erin@partners.demo"}, ip="127.0.0.1")

    # webhook deliveries and notifications, as a worker would leave them
    from alchemica.db import notifications, webhook_deliveries
    now = time.time()
    rows = [("github", "gh-1", "issues.labeled", "alchemica", "code-alchemica/web-app#31", "started", "started job for Alice (when the label “alchemica” is added)"),
            ("jira", "acme:j-1", "jira:issue_updated", "acme", "OPS-12", "skipped", "Carol Santoso hasn't turned on automatic starts"),
            ("github", "gh-2", "issues.edited", "alchemica", "code-alchemica/api#7", "ignored", "issues.edited doesn't start jobs"),
            ("jira", "acme:j-2", "jira:issue_updated", "acme", "WMS-31", "skipped", "job is already open for WMS-31")]
    with store.engine.begin() as conn:  # oldest first, as they would have arrived (the lists show the newest on top)
        for i, (src, did, ev, ws, ref, outcome, reason) in reversed(list(enumerate(rows))):
            conn.execute(webhook_deliveries.insert().values(source=src, delivery_id=did, received_at=now - 600 * (i + 1), event=ev,
                                                            workspace=ws, ref=ref, outcome=outcome, detail={"reason": reason}))
        for i, (ev, ch, target, ws, status, err) in reversed(list(enumerate([
                ("job.done", "slack", "alchemica", "alchemica", "sent", None),
                ("job.awaiting_approval", "slack_dm", people["dan@alchemica.demo"].user_id, "alchemica", "sent", None),
                ("job.failed", "teams", "acme", "acme", "pending", "rate limited"),
                ("job.done", "slack_dm", people["erin@partners.demo"].user_id, "alchemica", "failed", "Slack users.lookupByEmail: users_not_found")]))):
            conn.execute(notifications.insert().values(created_at=now - 900 * (i + 1), event=ev, channel=ch, target=target, workspace=ws,
                                                       payload={"headline": ev.split(".")[1].replace("_", " ").capitalize(), "ref": ["WEB-150", "API-87", "OPS-7", "WEB-150"][i]},
                                                       status=status, attempts=0 if status == "sent" else 2, next_attempt_at=now + 300,
                                                       sent_at=now - 900 * (i + 1) if status == "sent" else None, last_error=err))


seed_month()
uvicorn.run(app, host="127.0.0.1", port=21399, log_level="warning")
