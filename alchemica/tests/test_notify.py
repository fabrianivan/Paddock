"""Slack and Teams notifications: what gets queued, how it is rendered (safely), and delivery with
retries, permanent failures and the host allowlist. No real network: every call is mocked."""

from __future__ import annotations

import asyncio
import json
import time

import httpx
import pytest

from alchemica.models import JobSpec
from alchemica.notify import Notifier, render_slack, render_teams
from alchemica.store import Store

from .conftest import make_manager
from .test_access import two_companies  # noqa: F401 - a fixture

SLACK_URL = "https://hooks.slack.com/services/T000/B000/secret"
TEAMS_URL = "https://prod-01.westus.logic.azure.com/workflows/abc/triggers/manual/paths/invoke?sig=secret"


class Chat:
    """Plays Slack (webhooks + Web API) and a Teams Workflows webhook."""

    def __init__(self) -> None:
        self.calls: list[httpx.Request] = []
        self.webhook_status = 200
        self.retry_after: str | None = None
        self.slack_users = {"alice@alchemica.test": "U_ALICE"}
        self.tokens: list[str] = []  # the bot token of each Slack API call

    def handler(self, req: httpx.Request) -> httpx.Response:
        self.calls.append(req)
        if req.url.host == "hooks.slack.com":
            headers = {"retry-after": self.retry_after} if self.retry_after else {}
            return httpx.Response(self.webhook_status, text="ok" if self.webhook_status == 200 else "channel_not_found", headers=headers)
        if req.url.host.endswith("logic.azure.com"):
            return httpx.Response(202)
        if req.url.host == "slack.com":
            self.tokens.append(req.headers["authorization"].removeprefix("Bearer "))
        if req.url.host == "slack.com" and req.url.path == "/api/users.lookupByEmail":
            uid = self.slack_users.get(req.url.params["email"])
            return httpx.Response(200, json={"ok": True, "user": {"id": uid}} if uid else {"ok": False, "error": "users_not_found"})
        if req.url.host == "slack.com" and req.url.path == "/api/chat.postMessage":
            return httpx.Response(200, json={"ok": True, "channel": json.loads(req.content)["channel"], "ts": "1.0"})
        return httpx.Response(404)


@pytest.fixture
def chat() -> Chat:
    return Chat()


def _setup(s, store: Store, chat: Chat, *, bot: bool = True) -> Notifier:
    alch = s.find_workspace("alchemica")
    alch.slack_webhook_url, alch.teams_webhook_url = SLACK_URL, TEAMS_URL
    s.notifications.slack_bot_token = "xoxb-test" if bot else ""
    s.notifications.retry_minutes = [1, 5]
    store.ensure_user("alice", "alice@alchemica.test", "Alice")
    n = Notifier(s, store, transport=httpx.MockTransport(chat.handler))
    n.pace = 0  # no spacing between messages, except in the test about it
    return n


def _job(store: Store, owner: str = "alice", **fields) -> dict:
    job = store.create_job("jira", "WEB-1", {"source": "jira", "ref": "WEB-1"}, title="Add <b>dark</b> mode & more", workspace="alchemica",
                           owner_id=owner)
    return store.update_job(job["id"], **fields) if fields else job


# ---- rendering ----------------------------------------------------------------------------------

def test_untrusted_text_can_not_format_or_link() -> None:
    msg = {"headline": "Ready for review", "ref": "WEB-1", "title": "<!channel> [click](https://evil.example) *bold* & <x|y>",
           "text": "Ann's job > done", "company": "Code Alchemica",
           "links": [("Open in alchemica", "https://alchemica.example/#job=abc"), ("Bad", "javascript:alert(1)")]}
    slack = render_slack(msg)
    blob = json.dumps(slack)
    assert "<!channel>" not in blob and "&lt;!channel&gt;" in blob and "&amp;" in blob and "&lt;x|y&gt;" in blob
    assert "<https://alchemica.example/#job=abc|Open in alchemica>" in blob and "javascript:" not in blob
    assert len(slack["blocks"][0]["text"]["text"]) <= 3000 and slack["text"].startswith("Ready for review: WEB-1")
    # plain mentions and channel names, which Slack parses on its own, are broken up everywhere
    loud = render_slack(msg | {"title": "Fix login @here @channel @everyone see #general https://evil.example/sso"})
    texts = [loud["text"], loud["blocks"][0]["text"]["text"]]
    assert all("@here" not in t and "@channel" not in t and "@everyone" not in t and "#general" not in t for t in texts)
    assert all(b.get("text", {}).get("verbatim", True) for b in loud["blocks"] if b["type"] == "section")
    assert loud["blocks"][1]["elements"][0]["verbatim"] is True
    teams = render_teams(msg)
    card = teams["attachments"][0]["content"]
    assert teams["type"] == "message" and teams["attachments"][0]["contentType"] == "application/vnd.microsoft.card.adaptive"
    # untrusted text only ever sits in TextRuns, which Teams never reads as markdown: no links, no bold
    assert {blk["type"] for blk in card["body"]} == {"RichTextBlock"}
    runs = [run["text"] for blk in card["body"] for run in blk["inlines"]]
    assert "<!channel> [click](https://evil.example) *bold* & <x|y>" in runs
    assert [a["url"] for a in card["actions"]] == ["https://alchemica.example/#job=abc"]


# ---- what gets queued -----------------------------------------------------------------------------

def test_job_events_go_to_company_channels_and_the_owner(two_companies, chat) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)
    job = _job(store)
    assert n.job_event("awaiting_approval", job) == 3  # Slack channel, Teams channel, Alice's DM
    rows = store.list_notifications()
    assert sorted((r["channel"], r["target"]) for r in rows) == [("slack", "alchemica"), ("slack_dm", "alice"), ("teams", "alchemica")]
    assert all(SLACK_URL not in json.dumps(r) and "secret" not in json.dumps(r) for r in rows)  # no secrets stored

    s.find_workspace("alchemica").notify_events = ["failed"]  # the channel only wants failures now
    store.set_preferences("alice", {"notify": {"awaiting_approval": False}})  # and Alice opted out of this one
    assert n.job_event("awaiting_approval", job) == 0
    assert n.job_event("failed", store.update_job(job["id"], error="boom")) == 3


def test_budget_refusals_message_the_person_once_a_day(two_companies, chat) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)
    assert n.budget_refused("alice", "alchemica", "Your monthly budget", 10.5, 10, "WEB-1") == 1
    assert n.budget_refused("alice", "alchemica", "Your monthly budget", 10.7, 10, "WEB-1") == 0
    assert n.budget_refused("alice", "alchemica", "Your monthly budget", 10.7, 10, "WEB-2") == 1  # a different ticket
    _setup(s, store, chat, bot=False)
    assert Notifier(s, store).budget_refused("alice", "alchemica", "x", 1, 1, "WEB-3") == 0  # no Slack bot: nothing to send


# ---- delivering -----------------------------------------------------------------------------------

async def test_delivery_retries_and_gives_up(two_companies, chat) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)
    job = _job(store, pr_url="https://github.com/code-alchemica/web-app/pull/9")
    n.job_event("done", job)
    assert await n.deliver_due("w1") == 3
    hosts = sorted(r.url.host for r in chat.calls)
    assert hosts == ["hooks.slack.com", "prod-01.westus.logic.azure.com", "slack.com", "slack.com"]  # lookup + DM
    dm = json.loads([r for r in chat.calls if r.url.path == "/api/chat.postMessage"][0].content)
    assert dm["channel"] == "U_ALICE" and "pull/9" in json.dumps(dm["blocks"])
    assert {r["status"] for r in store.list_notifications()} == {"sent"}

    # rate limited: back off at least as long as Slack asks
    chat.calls.clear()
    chat.webhook_status, chat.retry_after = 429, "120"
    nid = store.enqueue_notification("job.done", "slack", "alchemica", {"headline": "x", "ref": "r", "title": "", "text": "t", "company": "", "links": []})
    assert await n.deliver_due("w1") == 0
    row = next(r for r in store.list_notifications() if r["id"] == nid)
    assert row["status"] == "pending" and row["next_attempt_at"] >= time.time() + 110 and "rate limited" in row["last_error"]

    # a webhook that's gone fails for good at once
    chat.webhook_status, chat.retry_after = 404, None
    store.finish_notification(nid, sent=False, error="", retry_at=time.time() - 1)
    await n.deliver_due("w1")
    row = next(r for r in store.list_notifications() if r["id"] == nid)
    assert row["status"] == "failed" and "404" in row["last_error"]

    # network trouble: retried on the schedule, then given up
    def down(req):
        raise httpx.ConnectError("down")
    n2 = Notifier(s, store, transport=httpx.MockTransport(down))
    n2.pace = 0
    nid2 = store.enqueue_notification("job.done", "teams", "alchemica", {"headline": "x", "ref": "r", "title": "", "text": "t", "company": "", "links": []})
    for expected in ("pending", "pending", "failed"):  # retry_minutes = [1, 5]: two retries, then stop
        await n2.deliver_due("w1")
        row = next(r for r in store.list_notifications() if r["id"] == nid2)
        assert row["status"] == expected, row
        store.finish_notification(nid2, sent=False, error=row["last_error"], retry_at=time.time() - 1) if expected == "pending" else None
        if expected == "pending":  # finish_notification above counted an extra attempt: undo it
            with store.engine.begin() as conn:
                from alchemica.db import notifications
                conn.execute(notifications.update().where(notifications.c.id == nid2).values(attempts=notifications.c.attempts - 1))


async def test_only_allowed_hosts_and_known_people(two_companies, chat) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)
    s.find_workspace("alchemica").slack_webhook_url = "http://hooks.slack.com/services/x"  # not https
    s.find_workspace("alchemica").teams_webhook_url = "https://evil.example/hook"
    store.ensure_user("bob", "bob@alchemica.test", "Bob")  # not in this Slack workspace
    n.job_event("failed", _job(store, owner="bob", error="boom"))
    await n.deliver_due("w1")
    rows = {r["channel"]: r for r in store.list_notifications()}
    assert rows["slack"]["status"] == rows["teams"]["status"] == rows["slack_dm"]["status"] == "failed"
    assert "allowed_hosts" in rows["teams"]["last_error"] and "users_not_found" in rows["slack_dm"]["last_error"]
    assert all(r.url.host != "evil.example" and r.url.scheme == "https" for r in chat.calls)


async def test_messages_to_one_place_are_spaced_out(two_companies, chat) -> None:  # noqa: F811
    """Slack keeps about one message a second per channel and may drop a burst. A message whose
    channel isn't ready waits in the queue, so it never holds up anyone else's messages."""
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)
    n.pace = 1.1
    msg = {"headline": "x", "ref": "r", "title": "", "text": "t", "company": "", "links": []}
    ids = [store.enqueue_notification("test", channel, "alchemica", msg) for channel in ("slack", "slack", "teams", "slack")]
    assert await n.deliver_due("w1") == 2 and n.paced  # the first Slack message and the Teams one
    rows = {r["id"]: r for r in store.list_notifications()}
    waiting = [rows[i] for i in (ids[1], ids[3])]
    assert all(r["status"] == "pending" and r["attempts"] == 0 and r["claimed_by"] is None for r in waiting)
    assert all(time.time() < r["next_attempt_at"] <= time.time() + 1.2 for r in waiting)

    def later() -> None:  # a second passes
        n._last_post = {k: v - 2 for k, v in n._last_post.items()}
        with store.engine.begin() as conn:
            from alchemica.db import notifications
            conn.execute(notifications.update().where(notifications.c.status == "pending").values(next_attempt_at=time.time() - 1))
    later()
    assert await n.deliver_due("w1") == 1  # one per turn
    later()
    assert await n.deliver_due("w1") == 1 and not n.paced
    assert {r["status"] for r in store.list_notifications()} == {"sent"}
    assert all(r["attempts"] == 1 for r in store.list_notifications())  # waiting wasn't counted as a try


async def test_a_stopping_worker_hands_back_what_it_did_not_send(two_companies, chat) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)
    msg = {"headline": "x", "ref": "r", "title": "", "text": "t", "company": "", "links": []}
    ids = [store.enqueue_notification("test", "slack", "alchemica", msg) for _ in range(3)]
    started = asyncio.Event()

    async def slow_send(row) -> None:
        started.set()
        await asyncio.sleep(30)

    n.send = slow_send
    task = asyncio.create_task(n.deliver_due("w1"))
    await started.wait()
    task.cancel()
    with pytest.raises(asyncio.CancelledError):
        await task
    rows = {r["id"]: r for r in store.list_notifications()}
    assert all(rows[i]["status"] == "pending" and rows[i]["claimed_by"] is None for i in ids)
    assert len(store.claim_notifications("w2")) == 3  # another worker can send them right away


async def test_each_company_uses_its_own_slack_for_direct_messages(two_companies, chat) -> None:  # noqa: F811
    """A bot token belongs to one Slack workspace: Acme's people are found with Acme's token."""
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)
    s.find_workspace("acme").slack_bot_token = "xoxb-acme"
    assert n.budget_refused("alice", "acme", "Acme's monthly budget", 5, 5, "OPS-1") == 1
    assert n.budget_refused("alice", "alchemica", "Your monthly budget", 5, 5, "WEB-1") == 1
    assert await n.deliver_due("w1") == 2
    assert sorted(chat.tokens) == ["xoxb-acme", "xoxb-acme", "xoxb-test", "xoxb-test"]  # lookup + post in each Slack


async def test_unexpected_errors_are_retried_then_given_up(two_companies, chat) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    n = _setup(s, store, chat)

    async def broken(row) -> None:
        raise ValueError("a malformed setting")

    n.send = broken
    nid = store.enqueue_notification("test", "slack", "alchemica", {})
    await n.deliver_due("w1")
    row = next(r for r in store.list_notifications() if r["id"] == nid)
    assert row["status"] == "pending" and "ValueError" in row["last_error"]
    with store.engine.begin() as conn:  # the last retry (retry_minutes = [1, 5])
        from alchemica.db import notifications
        conn.execute(notifications.update().where(notifications.c.id == nid).values(attempts=2, next_attempt_at=time.time() - 1))
    await n.deliver_due("w1")
    assert next(r for r in store.list_notifications() if r["id"] == nid)["status"] == "failed"
    s.notifications.retry_minutes = []  # retries turned off: one try, then "failed", never stuck
    nid2 = store.enqueue_notification("test", "slack", "alchemica", {})
    await n.deliver_due("w1")
    assert next(r for r in store.list_notifications() if r["id"] == nid2)["status"] == "failed"


def test_two_workers_never_send_the_same_message(two_companies, chat) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    ids = [store.enqueue_notification("test", "slack", "alchemica", {}) for _ in range(5)]
    a, b = store.claim_notifications("w1", limit=3), store.claim_notifications("w2", limit=10)
    assert sorted(r["id"] for r in a + b) == ids and not {r["id"] for r in a} & {r["id"] for r in b}
    with store.engine.begin() as conn:  # w1 died mid-send long ago: its claims can be taken over
        from alchemica.db import notifications
        conn.execute(notifications.update().where(notifications.c.claimed_by == "w1").values(claimed_at=time.time() - 3600))
    assert sorted(r["id"] for r in store.claim_notifications("w3", limit=10)) == sorted(r["id"] for r in a)
    # w1 wakes up: its claims were taken over, so it must neither send them nor record anything
    assert not any(store.renew_claim(r["id"], "w1") for r in a)
    store.finish_notification(a[0]["id"], sent=False, error="late", worker_id="w1")
    assert next(r for r in store.list_notifications() if r["id"] == a[0]["id"])["claimed_by"] == "w3"


# ---- the pipeline produces them -------------------------------------------------------------------

async def test_a_job_reaching_review_queues_messages(two_companies, chat, alice) -> None:  # noqa: F811
    s, jiras, gh = two_companies
    mgr = make_manager(s, jiras, gh)
    mgr.notifier = _setup(s, mgr.store, chat)
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"), by=alice)
    await mgr.wait(job["id"])
    events = sorted(r["event"] for r in mgr.store.list_notifications())
    assert events == ["job.awaiting_approval"] * 3
    await mgr.notifier.deliver_due(mgr.worker_id)
    assert {r["status"] for r in mgr.store.list_notifications()} == {"sent"}
