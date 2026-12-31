"""Webhooks that start jobs: signatures, reading deliveries, the rules, and every reason not to start."""

from __future__ import annotations

import hashlib
import hmac
import itertools
import json
import time
from urllib.parse import urlencode

from fastapi.testclient import TestClient

from alchemica.config import Workspace
from alchemica.hooks import github_trigger, jira_trigger, matches_rule, signature_ok

from .test_connect import connect, world  # noqa: F401 - a fixture
from .test_sso import group_settings, idp, sign_in  # noqa: F401 - fixtures

H = {"X-Alchemica": "1"}
_tick = itertools.count(1)  # real deliveries differ (timestamps): so do ours, or they'd be seen as replays
GH_SECRET, JIRA_SECRET = "gh-hook-secret", "acme-jira-secret"


def sign(secret: str, body: bytes) -> str:
    return "sha256=" + hmac.new(secret.encode(), body, hashlib.sha256).hexdigest()


def gh_post(c: TestClient, payload: dict, delivery: str, event: str = "issues", sig: str | None = None):
    body = json.dumps(payload).encode()
    return c.post("/hooks/github", content=body, headers={"X-GitHub-Event": event, "X-GitHub-Delivery": delivery,
                                                         "X-Hub-Signature-256": sign(GH_SECRET, body) if sig is None else sig, "Content-Type": "application/json"})


def gh_issue(number: int = 7, *, action: str = "labeled", label: str = "alchemica", assignee: int | None = 4242,
             repo: str = "code-alchemica/web-app", state: str = "open", pr: bool = False,
             sender: dict | None = None, author_id: int = 555, association: str = "NONE") -> dict:
    """By default a maintainer (bob-gh) labels an issue someone else opened."""
    issue = {"number": number, "title": "Add dark mode", "html_url": f"https://github.com/{repo}/issues/{number}", "state": state,
             "labels": [{"name": label}], "assignees": [{"id": assignee, "login": "alice-gh"}] if assignee else [],
             "user": {"id": author_id, "login": "reporter-gh", "type": "User"}, "author_association": association,
             "updated_at": f"2026-11-23T10:{next(_tick) % 60:02d}:00Z", "_n": next(_tick)}
    if pr:
        issue["pull_request"] = {"url": "x"}
    return {"action": action, "label": {"name": label}, "issue": issue, "repository": {"full_name": repo, "owner": {"login": repo.split("/")[0]}},
            "installation": {"id": 1}, "sender": sender or {"login": "bob-gh", "id": 777, "type": "User"}}


def jira_post(c: TestClient, payload: dict, delivery: str, wid: str = "acme", secret: str = JIRA_SECRET):
    body = json.dumps(payload).encode()
    return c.post(f"/hooks/jira/{wid}", content=body, headers={"X-Hub-Signature": sign(secret, body), "X-Atlassian-Webhook-Identifier": delivery,
                                                              "Content-Type": "application/json"})


def jira_assigned(key: str = "OPS-7", to: str = "atl-carol@acme.test", site: str = "acme.atlassian.test",
                  by: str = "atlassian") -> dict:
    """A person on the site (accountType `by`) assigns the ticket to `to`."""
    return {"webhookEvent": "jira:issue_updated", "timestamp": 1_763_900_000_000 + next(_tick),
            "user": {"accountId": "atl-pat", "displayName": "Pat PM", "accountType": by},
            "issue": {"key": key, "self": f"https://{site}/rest/api/3/issue/10001",
                      "fields": {"assignee": {"accountId": to}, "labels": [], "status": {"name": "To Do"}}},
            "changelog": {"items": [{"field": "assignee", "fieldId": "assignee", "from": None, "to": to}]}}


def settle(c: TestClient) -> list[dict]:
    c.portal.call(c.app.state.auto_starter.wait)
    return c.app.state.store.list_deliveries()


# ---- pure functions -------------------------------------------------------------------------------

def test_signatures() -> None:
    # the test vectors in Atlassian's and GitHub's webhook docs
    assert signature_ok("It's a Secret to Everybody", b"Hello World!",
                        "sha256=a4771c39fbe90f317c7824e83ddef3caae9cb3d976c214ace1f2937e133263c9")
    assert signature_ok("It's a Secret to Everybody", b"Hello, World!",
                        "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17")
    body = b'{"a":1}'
    assert signature_ok("s3cret", body, sign("s3cret", body))
    for bad in (None, "", sign("other", body), sign("s3cret", body + b" "), "sha1=" + sign("s3cret", body)[7:], sign("s3cret", body)[7:]):
        assert not signature_ok("s3cret", body, bad), bad
    assert not signature_ok("", body, sign("", body))  # no secret configured: nothing is ever accepted
    # while a secret is being changed, both the new one and the old one are accepted
    assert signature_ok("n3w, s3cret", body, sign("s3cret", body)) and signature_ok("n3w, s3cret", body, sign("n3w", body))
    assert not signature_ok("n3w,s3cret", body, sign("n3w,s3cret", body)) and not signature_ok(" , ", body, sign("", body))


def test_reading_jira_changes() -> None:
    ws = Workspace(id="acme", name="Acme", jira_base_url="https://acme.atlassian.test", auto_on="label", auto_label="alchemica")
    t = jira_trigger(ws, "d", {"webhookEvent": "jira:issue_updated", "issue": {"key": "OPS-1", "fields": {"assignee": {"accountId": "a1"}}},
                               "changelog": {"items": [{"field": "labels", "fromString": "backend", "toString": "backend Alchemica"}]}})
    assert t.happened == {"labeled"} and t.labels_added == {"alchemica"} and t.assignees == ["a1"] and matches_rule(ws, t) == ""
    t = jira_trigger(ws, "d", {"webhookEvent": "jira:issue_updated", "issue": {"key": "OPS-1", "fields": {}},
                               "changelog": {"items": [{"field": "labels", "fromString": "alchemica x", "toString": "alchemica"}]}})
    assert t.ignore_reason  # a label removed: nothing to do
    ws.auto_on, ws.auto_statuses = "status", ["Selected for Development"]
    t = jira_trigger(ws, "d", {"webhookEvent": "jira:issue_updated", "issue": {"key": "OPS-1", "fields": {"assignee": {"accountId": "a1"}}},
                               "changelog": {"items": [{"field": "status", "toString": "selected for development"}]}})
    assert matches_rule(ws, t) == "" and t.status == "selected for development"
    assert jira_trigger(ws, "d", {"webhookEvent": "comment_created", "issue": {"key": "OPS-1"}}).ignore_reason


def test_only_people_in_the_company_start_jobs(group_settings) -> None:  # noqa: F811
    """A stranger's issue or a service-desk request becomes the agent's prompt: it must not start a job."""
    ws = Workspace(id="acme", name="Acme", jira_base_url="https://acme.atlassian.test", auto_on="assigned")
    for kind in ("customer", "app"):  # a service-desk customer, Automation for Jira
        t = jira_trigger(ws, "d", jira_assigned(by=kind))
        assert "service-desk customers" in t.ignore_reason, kind
    no_user = jira_assigned()
    no_user.pop("user")
    assert "who made the change" in jira_trigger(ws, "d", no_user).ignore_reason
    assert jira_trigger(ws, "d", jira_assigned()).ignore_reason == ""  # a licensed user on the site

    s = group_settings
    bot = github_trigger(s, "issues", "d", gh_issue(sender={"login": "github-actions[bot]", "id": 41898282, "type": "Bot"}))
    assert "bots" in bot.ignore_reason
    t = github_trigger(s, "issues", "d", gh_issue())  # someone with triage access labelled another person's issue
    assert t.ignore_reason == "" and not t.actor_must_be_member and t.actor == "bob-gh"
    # the author opened it with a template assignee: trusted only if they belong to the repository
    opened = gh_issue(action="opened", sender={"login": "reporter-gh", "id": 555, "type": "User"})
    assert github_trigger(s, "issues", "d", opened).actor_must_be_member
    opened["issue"]["author_association"] = "MEMBER"
    assert not github_trigger(s, "issues", "d", opened).actor_must_be_member


def test_reading_github_events(group_settings) -> None:  # noqa: F811
    s = group_settings
    t = github_trigger(s, "issues", "d", gh_issue(action="assigned") | {"assignee": {"id": 99}})
    assert t.happened == {"assigned"} and t.assignees == ["99"] and t.workspace.id == "alchemica" and t.ref == "code-alchemica/web-app#7"
    assert "pull requests" in github_trigger(s, "issues", "d", gh_issue(pr=True)).ignore_reason
    assert "closed" in github_trigger(s, "issues", "d", gh_issue(state="closed")).ignore_reason
    assert "one company" in github_trigger(s, "issues", "d", gh_issue(repo="strangers/app")).ignore_reason
    assert "doesn't start" in github_trigger(s, "issues", "d", gh_issue(action="edited")).ignore_reason
    assert "push events" in github_trigger(s, "push", "d", {}).ignore_reason


# ---- the endpoints, end to end ----------------------------------------------------------------------

def test_github_deliveries_must_be_signed(world, group_settings) -> None:  # noqa: F811
    app, idp, providers, _, _ = world
    with TestClient(app) as c:
        assert gh_post(c, gh_issue(), "d-0").status_code == 503  # no secret configured yet: refuse everything
        group_settings.group.github_webhook_secret = GH_SECRET
        assert gh_post(c, gh_issue(), "d-1", sig=sign("wrong", b"x")).status_code == 401
        assert gh_post(c, gh_issue(), "d-1", sig="").status_code == 401
        assert app.state.store.list_deliveries() == [] and app.state.auto_starter.rejected == 2  # refused ones are never stored
        assert gh_post(c, {"zen": "hi"}, "d-ping", event="ping").json() == {"ok": True}
        body = json.dumps(gh_issue()).encode()
        no_id = c.post("/hooks/github", content=body, headers={"X-GitHub-Event": "issues", "X-Hub-Signature-256": sign(GH_SECRET, body)})
        assert no_id.status_code == 400
        assert c.post("/hooks/github", content=b"x" * (6 * 1024 * 1024), headers={"X-Hub-Signature-256": "sha256=0"}).status_code == 413
        # a webhook whose content type is "form" sends payload=<json>, signed as sent
        form = urlencode({"payload": json.dumps(gh_issue())}).encode()
        r = c.post("/hooks/github", content=form, headers={"X-GitHub-Event": "issues", "X-GitHub-Delivery": "d-form",
                                                          "X-Hub-Signature-256": sign(GH_SECRET, form),
                                                          "Content-Type": "application/x-www-form-urlencoded"})
        assert r.status_code == 202 and settle(c)[0]["ref"] == "code-alchemica/web-app#7"
        bad = b"payload=%7Bnot-json"
        assert c.post("/hooks/github", content=bad, headers={"X-GitHub-Event": "issues", "X-GitHub-Delivery": "d-bad",
                                                            "X-Hub-Signature-256": sign(GH_SECRET, bad),
                                                            "Content-Type": "application/x-www-form-urlencoded"}).status_code == 400


def test_a_label_starts_a_job_only_for_someone_who_opted_in(world, group_settings) -> None:  # noqa: F811
    app, idp, providers, _, _ = world
    s = group_settings
    s.group.github_webhook_secret = GH_SECRET
    alch = s.find_workspace("alchemica")
    store = app.state.store
    with TestClient(app) as c:
        assert gh_post(c, gh_issue(), "d-1").status_code == 202
        assert settle(c)[0]["outcome"] == "ignored" and "off for" in settle(c)[0]["detail"]["reason"]

        alch.auto_on = "label"
        gh_post(c, gh_issue(), "d-2")
        assert "hasn't connected their GitHub account" in settle(c)[0]["detail"]["reason"]

        sign_in(c, idp, "alice@alchemica.test")
        connect(c, providers, "github", "alice@alchemica.test")  # GitHub user id 4242
        gh_post(c, gh_issue(), "d-3")
        assert "hasn't turned on automatic starts" in settle(c)[0]["detail"]["reason"]

        assert c.put("/api/me/preferences", json={"auto_start": True}, headers=H).json()["preferences"]["auto_start"] is True
        assert store.audit_log(action="prefs.auto_start")[0]["detail"] == {"now": True}
        assert gh_post(c, gh_issue(label="bug"), "d-4").status_code == 202
        assert "wasn't added" in settle(c)[0]["detail"]["reason"]

        assert gh_post(c, gh_issue(), "d-5").status_code == 202
        started = settle(c)[0]
        assert started["outcome"] == "started", started
        job = store.get_job(started["job_id"])
        assert job["ref"] == "code-alchemica/web-app#7" and job["spec"]["auto_publish"] is False
        assert store.get_user(job["owner_id"])["email"] == "alice@alchemica.test"
        assert store.audit_log(action="auto.start")[0]["target"] == job["id"]

        # the sender retries the same delivery: acknowledged, ignored
        assert gh_post(c, gh_issue(), "d-5").json() == {"ok": True, "duplicate": True}
        # a new delivery about the same ticket while its job is open: no second job
        gh_post(c, gh_issue(), "d-6")
        assert "already open" in settle(c)[0]["detail"]["reason"]
        # the hourly limit
        s.group.auto_start_per_hour = 1
        gh_post(c, gh_issue(number=8), "d-7")
        assert "limit of 1 automatic jobs an hour" in settle(c)[0]["detail"]["reason"]
        assert len([j for j in store.list_jobs() if j["ref"].startswith("code-alchemica/web-app#")]) == 1

        # a stranger opens an issue that a template assigns to Alice: their text must not become a prompt
        s.group.auto_start_per_hour = 5
        stranger = gh_issue(number=9, action="opened", sender={"login": "stranger", "id": 999, "type": "User"}, author_id=999)
        gh_post(c, stranger, "d-8")
        ignored = settle(c)[0]
        assert ignored["outcome"] == "ignored" and "stranger opened it" in ignored["detail"]["reason"], ignored
        # Alice opens her own issue: GitHub may not show her as a member, but her connected account does
        mine = gh_issue(number=10, action="opened", sender={"login": "alice-gh", "id": 4242, "type": "User"}, author_id=4242)
        gh_post(c, mine, "d-9")
        assert settle(c)[0]["outcome"] == "started" and settle(c)[0]["detail"]["actor"] == "alice-gh"

        # admins see every decision
        sign_in(c, idp, "gina@alchemica.test")
        integ = c.get("/api/admin/integrations").json()
        assert [d["outcome"] for d in integ["deliveries"]][:4] == ["started", "ignored", "skipped", "skipped"]
        assert integ["github_webhook"]["secret_set"] and integ["deliveries"][1]["actor"] == "stranger"


def test_jira_webhooks_per_company(world, group_settings) -> None:  # noqa: F811
    app, idp, providers, _, _ = world
    s = group_settings
    acme = s.find_workspace("acme")
    acme.auto_on = "assigned"
    store = app.state.store
    with TestClient(app) as c:
        # no secret yet, a wrong one, a company that doesn't exist: the same answer, so the public
        # URL doesn't tell strangers which companies the group has
        assert jira_post(c, jira_assigned(), "j-0").status_code == 401
        acme.jira_webhook_secret = JIRA_SECRET
        assert jira_post(c, jira_assigned(), "j-1", secret="wrong").status_code == 401
        nope = jira_post(c, jira_assigned(), "j-1", wid="nope")
        assert nope.status_code == 401 and "Acme" not in nope.text
        # signed, but about another site (the site's address changed?): 200, since Jira never
        # retries a refusal, and a visible record for the admins
        assert jira_post(c, jira_assigned(site="other.atlassian.test"), "j-1").json() == {"ok": True, "ignored": True}
        assert store.list_deliveries()[0]["outcome"] == "rejected" and "another Jira site" in store.list_deliveries()[0]["detail"]["reason"]

        providers.sites_for["carol@acme.test"] = ["acme"]
        sign_in(c, idp, "carol@acme.test")
        connect(c, providers, "atlassian", "carol@acme.test")  # accountId atl-carol@acme.test
        c.put("/api/me/preferences", json={"auto_start": True}, headers=H)
        assert jira_post(c, jira_assigned(), "j-2").status_code == 200  # Jira wants a 200
        d = settle(c)[0]
        assert d["outcome"] == "started", d
        job = store.get_job(d["job_id"])
        assert job["ref"] == "OPS-7" and job["workspace"] == "acme"
        assert jira_post(c, jira_assigned(), "j-2").json()["duplicate"] is True
        # someone who kept a signed delivery sends it again under a new identifier: still once
        kept = jira_assigned(key="OPS-17")
        assert jira_post(c, kept, "j-kept").json() == {"ok": True}
        assert jira_post(c, kept, "j-replayed").json()["duplicate"] is True
        settle(c)
        # another company's site may send the same identifier: it's a different delivery
        s.find_workspace("alchemica").jira_webhook_secret = "alch-secret"
        alch_issue = jira_assigned(key="WEB-1", to="atl-nobody", site="alchemica.atlassian.test")
        assert jira_post(c, alch_issue, "j-2", wid="alchemica", secret="alch-secret").json() == {"ok": True}

        # someone else assigned: not a user here
        jira_post(c, jira_assigned(key="OPS-8", to="atl-stranger"), "j-3")
        assert "hasn't connected their Atlassian account" in settle(c)[0]["detail"]["reason"]
        # a used-up budget stops it, with the same message Build would give
        store.set_budget(f"person:{job['owner_id']}", 0.01, "gina")
        from .test_budgets import spend
        spend(store, job["owner_id"], "acme", 1.0)
        jira_post(c, jira_assigned(key="OPS-9"), "j-4")
        assert "monthly budget" in settle(c)[0]["detail"]["reason"]


def test_preferences_api(world) -> None:  # noqa: F811
    app, idp, _, _, _ = world
    with TestClient(app) as c:
        sign_in(c, idp, "alice@alchemica.test")
        p = c.get("/api/me/preferences").json()
        assert p["preferences"] == {"notify": {e: True for e in p["events"]}, "auto_start": False}
        assert p["auto_available"] is False and p["slack_dm"] is False
        assert c.put("/api/me/preferences", json={"notify": {"done": False}}, headers=H).json()["preferences"]["notify"]["done"] is False
        assert c.put("/api/me/preferences", json={"notify": {"nonsense": True}}, headers=H).status_code == 400
        assert c.get("/api/me/preferences").json()["preferences"]["notify"]["done"] is False
        app.state.settings.find_workspace("alchemica").auto_on = "label"
        p = c.get("/api/me/preferences").json()
        assert p["auto_available"] is True and p["auto_rules"][0]["rule"].startswith("when the label")


def test_outsiders_and_oversized_bodies_leave_nothing_behind(world, group_settings) -> None:  # noqa: F811
    app, *_ = world
    group_settings.group.github_webhook_secret = GH_SECRET
    with TestClient(app) as c:
        # anyone can install the GitHub App: a signed delivery about their own repository isn't kept
        r = gh_post(c, gh_issue(repo="mallory/app"), "d-mallory")
        assert r.status_code == 202 and r.json()["ignored"] is True
        assert app.state.store.list_deliveries() == [] and app.state.auto_starter.foreign == 1

        # a body without Content-Length (chunked) is cut off as soon as it's too large
        def chunks():
            for _ in range(7):
                yield b"x" * (1024 * 1024)
        assert c.post("/hooks/github", content=chunks(), headers={"X-Hub-Signature-256": "sha256=0"}).status_code == 413


def test_test_messages_are_per_company_and_one_at_a_time(world, group_settings) -> None:  # noqa: F811
    app, idp, *_ = world
    acme = group_settings.find_workspace("acme")
    acme.slack_webhook_url = "https://hooks.slack.com/services/T/B/acme"
    group_settings.find_workspace("alchemica").slack_webhook_url = "https://hooks.slack.com/services/T/B/alch"
    store = app.state.store
    with TestClient(app) as c:
        sign_in(c, idp, "carol@acme.test")  # Acme's company admin
        send = lambda ws, ch="slack": c.post("/api/admin/integrations/test", json={"workspace": ws, "channel": ch}, headers=H)  # noqa: E731
        assert send("alchemica").status_code == 404  # not her company
        assert send("acme", "teams").status_code == 400  # no Teams channel set up
        assert send("acme").status_code == 200
        assert send("acme").status_code == 409  # the first one hasn't gone out yet
        entry = store.audit_log(action="notify.test")[0]
        assert (entry["workspace"], entry["target"]) == ("acme", "slack")
        integ = c.get("/api/admin/integrations").json()  # she sees only Acme's side
        assert [co["id"] for co in integ["companies"]] == ["acme"] and integ["github_webhook"] is None
        assert integ["rejected_since_start"] is None and all(n["workspace"] == "acme" for n in integ["notifications"])
