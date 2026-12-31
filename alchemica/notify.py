"""Slack and Microsoft Teams notifications.

Producing is cheap and local: the job pipeline, budget checks and automatic starts call the
`Notifier` methods, which only add rows to the `notifications` outbox. Workers (and personal mode's
single process) deliver from the outbox with `deliver_due`, retrying on network trouble with
backoff, so a restart or a Slack hiccup never loses a message and never blocks a job.

Where messages go:
- a company's Slack and/or Teams channel (`SLACK_WEBHOOK_URL_<ID>` / `TEAMS_WEBHOOK_URL_<ID>`),
  for the events in `[workspaces.notify] events`;
- the person whose job it is, as a Slack direct message, if a Slack bot token is set
  (`SLACK_BOT_TOKEN`) and their own preferences allow that event.

Webhook URLs and the bot token are never stored in the database: rows name a company or a person,
and the secret is looked up when sending. Only hosts on `[notifications] allowed_hosts` are called.
Untrusted text (ticket titles, error messages) is escaped for each format.
"""

from __future__ import annotations

import asyncio
import json
import logging
import time
from typing import Any
from urllib.parse import quote, urlsplit

import httpx

from .config import Settings
from .prefs import effective
from .store import Store

log = logging.getLogger("alchemica.notify")

JOB_EVENTS = ("awaiting_approval", "done", "failed")
PERMANENT = {400, 401, 403, 404, 410}  # the webhook is wrong or gone: retrying won't help
# Slack keeps at most about one message a second per channel (webhooks and the API count together) and
# may drop or hide a burst, so messages to the same place are spaced out. Per process: workers don't coordinate.
PACE_SECONDS = 1.1
SLACK_API = "https://slack.com/api"

# ---- what to say --------------------------------------------------------------------------------


def _link(url: str | None) -> str | None:
    """Only plain http(s) links ever reach a message."""
    if not url:
        return None
    parts = urlsplit(url)
    return url if parts.scheme in ("http", "https") and parts.netloc else None


def job_message(settings: Settings, event: str, job: dict[str, Any], owner: dict[str, Any] | None, note: str = "") -> dict[str, Any]:
    """A channel-neutral message about a job: rendered for Slack or Teams when it is sent."""
    ws = settings.find_workspace(job.get("workspace"))
    who = (owner or {}).get("name") or (owner or {}).get("email") or "Someone"
    ref = job.get("ref") or f"task {job['id']}"
    title = (job.get("title") or "").strip()
    if title == ref:
        title = ""
    headline = {
        "awaiting_approval": "Ready for review",
        "done": "Done",
        "failed": "Failed",
        "auto_started": "Started automatically",
    }.get(event, event.replace("_", " ").capitalize())
    text = {
        "awaiting_approval": f"{who}'s job is waiting for approval. Review the changes, then approve to push and open the pull request.",
        "done": f"{who}'s job finished." + (" The pull request is open." if job.get("pr_url") else ""),
        "failed": f"{who}'s job stopped: {(job.get('error') or 'no details').splitlines()[0][:300]}",
        "auto_started": f"alchemica started a job for {who} {note}." if note else f"alchemica started a job for {who}.",
    }.get(event, note)
    base = settings.group.public_url or f"http://{settings.server_host}:{settings.server_port}"
    links = [("Open in alchemica", f"{base.rstrip('/')}/jobs/{quote(job['id'])}")]
    if _link(job.get("pr_url")):
        links.append(("Pull request", job["pr_url"]))
    if _link(job.get("url")):
        links.append((ref, job["url"]))
    return {
        "headline": headline,
        "ref": ref,
        "title": title,
        "text": text,
        "company": ws.name if ws else (job.get("workspace") or ""),
        "links": links,
    }


def budget_message(settings: Settings, label: str, spent: float, limit: float, what: str) -> dict[str, Any]:
    base = settings.group.public_url or f"http://{settings.server_host}:{settings.server_port}"
    return {
        "headline": "Budget used up",
        "ref": what,
        "title": "",
        "text": f"{label} is used up (${spent:,.2f} of ${limit:,.2f}), so {what} couldn't start. A group admin can raise it, "
                "or it resets on the 1st (UTC).",
        "company": "",
        "links": [("Your usage", f"{base.rstrip('/')}/settings#usage")],
    }


# ---- how to say it ------------------------------------------------------------------------------


_ZWJ = "\u2060"  # word joiner: invisible, and it keeps Slack from reading "@here" as a mention


def _slack_escape(text: str) -> str:
    """Untrusted text, literally. Escapes Slack's control characters, and breaks up the plain
    @here/@channel/@everyone and #channel forms that Slack would otherwise turn into mentions
    (the top-level `text` is parsed even where blocks are `verbatim`)."""
    text = text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
    return text.replace("@", "@" + _ZWJ).replace("#", "#" + _ZWJ)


def _slack_link(url: str, label: str) -> str:
    safe_url = url.replace("|", "%7C").replace(">", "%3E").replace("<", "%3C").replace(" ", "%20")
    return f"<{safe_url}|{_slack_escape(label).replace('|', '¦')}>"


def render_slack(msg: dict[str, Any]) -> dict[str, Any]:
    heading = f"*{_slack_escape(msg['headline'])}:* {_slack_escape(msg['ref'])}" + (f" {_slack_escape(msg['title'])}" if msg["title"] else "")
    body = _slack_escape(msg["text"])
    links = " · ".join(_slack_link(url, label) for label, url in msg["links"] if _link(url))
    context = " · ".join(filter(None, [_slack_escape(msg["company"]) if msg["company"] else "", links]))
    # the top-level text is shown in notifications and is read as mrkdwn too: escaped, so a title can't say <!channel>
    fallback = _slack_escape(f"{msg['headline']}: {msg['ref']} {msg['title']}".strip())
    # verbatim: no automatic mentions, channel links or links from bare URLs; our own *bold* and
    # <url|label> links still work
    blocks: list[dict[str, Any]] = [{"type": "section", "text": {"type": "mrkdwn", "text": f"{heading}\n{body}"[:2900], "verbatim": True}}]
    if context:
        blocks.append({"type": "context", "elements": [{"type": "mrkdwn", "text": context[:2900], "verbatim": True}]})
    return {"text": fallback[:300], "blocks": blocks}


def _literal(text: str, **style: Any) -> dict[str, Any]:
    """Untrusted text, shown exactly as written. Teams renders markdown inside TextBlock (so a ticket
    title like "[pay here](https://…)" would become a link), but never inside a RichTextBlock's TextRun."""
    return {"type": "RichTextBlock", "inlines": [{"type": "TextRun", "text": text, **style}]}


def render_push(msg: dict[str, Any]) -> dict[str, Any]:
    """A phone or desktop notification: shown by the system as plain text, never as markup."""
    title = " · ".join(x for x in (msg.get("headline"), msg.get("ref")) if x)
    body = " ".join(x for x in (msg.get("title"), msg.get("text")) if x)
    url = next((u for _, u in msg.get("links") or [] if _link(u)), "/")
    return {"title": title[:120] or "alchemica", "body": body[:400], "url": url, "tag": str(msg.get("ref") or "")[:80]}


def render_teams(msg: dict[str, Any]) -> dict[str, Any]:
    """A Workflows-webhook message: one Adaptive Card (v1.4; Teams renders up to 1.6)."""
    body: list[dict[str, Any]] = [_literal(f"{msg['headline']}: {msg['ref']}", weight="Bolder", size="Medium")]
    if msg["title"]:
        body.append(_literal(msg["title"]))
    body.append(_literal(msg["text"], isSubtle=True))
    if msg["company"]:
        body.append(_literal(msg["company"], isSubtle=True, size="Small"))
    card = {
        "$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
        "type": "AdaptiveCard",
        "version": "1.4",
        "body": body,
        "actions": [{"type": "Action.OpenUrl", "title": label[:40], "url": url} for label, url in msg["links"] if _link(url)][:3],
    }
    return {"type": "message", "attachments": [{"contentType": "application/vnd.microsoft.card.adaptive", "contentUrl": None, "content": card}]}


# ---- the notifier -------------------------------------------------------------------------------


class Paced(Exception):
    """This destination had a message a moment ago: send this one later (not a failed attempt)."""

    def __init__(self, until: float):
        super().__init__("paced")
        self.until = until


def _retry_after(r: httpx.Response, default: float = 30) -> float:
    """Retry-After in seconds (Slack and Microsoft send seconds; anything else gets the default)."""
    try:
        return max(1.0, float(r.headers.get("retry-after") or default))
    except ValueError:
        return default


class DeliveryError(Exception):
    def __init__(self, message: str, retry_after: float | None = None, permanent: bool = False):
        super().__init__(message)
        self.retry_after = retry_after
        self.permanent = permanent


class Notifier:
    def __init__(self, settings: Settings, store: Store, transport: httpx.AsyncBaseTransport | None = None):
        self.s, self.store = settings, store
        self._transport = transport
        self._client: httpx.AsyncClient | None = None
        self._slack_ids: dict[str, tuple[float, str]] = {}  # email -> (when, Slack user id)
        self.pace = PACE_SECONDS
        self.paced = False
        self._last_post: dict[str, float] = {}  # destination -> when we last posted there (monotonic)

    # ---- producing (cheap: one insert per destination) ----------------------------------------
    def _dm_wanted(self, user_id: str, event: str, workspace: str | None) -> dict[str, Any] | None:
        """The person, if they should get a Slack DM about this event (in that company's Slack)."""
        if not self.s.slack_bot_token_for(workspace) or not user_id:
            return None
        user = self.store.get_user(user_id)
        if not user or not user.get("email"):
            return None
        return user if effective(user.get("preferences")).get("notify", {}).get(event, False) else None

    def _push_wanted(self, user_id: str, event: str) -> bool:
        """Push to the person's own devices (browsers and installed apps), if they want this event."""
        if not self.s.notifications.push_enabled or not user_id or not self.store.push_subscriptions_for(user_id):
            return False
        user = self.store.get_user(user_id)
        return bool(user) and effective(user.get("preferences")).get("notify", {}).get(event, False)

    def job_event(self, event: str, job: dict[str, Any], note: str = "") -> int:
        """A job reached `event` (awaiting_approval, done, failed, auto_started). Returns how many messages were queued."""
        owner = self.store.get_user(job.get("owner_id") or "") or {}
        msg = job_message(self.s, event, job, owner, note)
        queued = 0
        ws = self.s.find_workspace(job.get("workspace"))
        if ws and event in ws.notify_events:
            for channel, url in (("slack", ws.slack_webhook_url), ("teams", ws.teams_webhook_url)):
                if url:
                    self.store.enqueue_notification(f"job.{event}", channel, ws.id, msg, workspace=ws.id, job_id=job["id"], user_id=owner.get("id", ""))
                    queued += 1
        if self._dm_wanted(owner.get("id", ""), event, job.get("workspace")):
            self.store.enqueue_notification(f"job.{event}", "slack_dm", owner["id"], msg, workspace=job.get("workspace") or "",
                                            job_id=job["id"], user_id=owner["id"])
            queued += 1
        if self._push_wanted(owner.get("id", ""), event):
            self.store.enqueue_notification(f"job.{event}", "webpush", owner["id"], msg, workspace=job.get("workspace") or "",
                                            job_id=job["id"], user_id=owner["id"])
            queued += 1
        return queued

    def budget_refused(self, user_id: str, workspace: str, label: str, spent: float, limit: float, what: str) -> int:
        """Tell the person (by Slack DM and on their devices, once a day per ticket) that their work
        was refused for budget."""
        channels = [c for c, wanted in (("slack_dm", self._dm_wanted(user_id, "budget", workspace)), ("webpush", self._push_wanted(user_id, "budget"))) if wanted]
        if not channels:
            return 0
        if any(row["payload"].get("ref") == what for row in self.store.notifications_for("budget.refused", user_id, time.time() - 86400)):
            return 0
        msg = budget_message(self.s, label, spent, limit, what)
        for channel in channels:
            self.store.enqueue_notification("budget.refused", channel, user_id, msg, workspace=workspace, user_id=user_id)
        return len(channels)

    # ---- delivering ----------------------------------------------------------------------------
    def _http(self) -> httpx.AsyncClient:
        if self._client is None:
            self._client = httpx.AsyncClient(timeout=httpx.Timeout(15, connect=10), transport=self._transport, follow_redirects=False)
        return self._client

    async def aclose(self) -> None:
        if self._client is not None:
            await self._client.aclose()
            self._client = None

    def _webhook_url(self, channel: str, target: str) -> str:
        ws = self.s.find_workspace(target)
        url = (ws.slack_webhook_url if channel == "slack" else ws.teams_webhook_url) if ws else ""
        if not url:
            raise DeliveryError(f"No {channel} webhook is configured for {target} any more", permanent=True)
        parts = urlsplit(url)
        if parts.scheme != "https" or not self.s.notifications.host_allowed(parts.hostname or ""):
            raise DeliveryError(f"{channel} webhook host {parts.hostname!r} isn't on [notifications] allowed_hosts", permanent=True)
        return url

    async def _post_webhook(self, url: str, body: dict[str, Any]) -> None:
        try:
            r = await self._http().post(url, content=json.dumps(body), headers={"Content-Type": "application/json"})
        except httpx.HTTPError as e:
            raise DeliveryError(f"network: {type(e).__name__}") from None
        if r.status_code == 429:
            raise DeliveryError("rate limited", retry_after=_retry_after(r))
        if r.status_code in PERMANENT:
            raise DeliveryError(f"HTTP {r.status_code}: {r.text[:200]}", permanent=True)
        if r.status_code >= 300:
            raise DeliveryError(f"HTTP {r.status_code}: {r.text[:200]}")

    async def _slack_api(self, token: str, method: str, **fields: Any) -> dict[str, Any]:
        headers = {"Authorization": f"Bearer {token}", "Content-Type": "application/json; charset=utf-8"}
        try:
            if method == "users.lookupByEmail":
                r = await self._http().get(f"{SLACK_API}/{method}", params=fields, headers=headers)
            else:
                r = await self._http().post(f"{SLACK_API}/{method}", content=json.dumps(fields), headers=headers)
        except httpx.HTTPError as e:
            raise DeliveryError(f"network: {type(e).__name__}") from None
        if r.status_code == 429:
            raise DeliveryError("rate limited", retry_after=_retry_after(r))
        data = r.json() if r.headers.get("content-type", "").startswith("application/json") else {}
        if not data.get("ok"):
            err = data.get("error") or f"HTTP {r.status_code}"
            permanent = err in ("users_not_found", "invalid_auth", "not_authed", "account_inactive", "token_revoked", "missing_scope",
                                "channel_not_found", "not_in_channel", "is_archived", "messages_tab_disabled", "restricted_action",
                                "invalid_blocks", "invalid_blocks_format", "msg_blocks_too_long", "no_text", "user_not_found")
            raise DeliveryError(f"Slack {method}: {err}", permanent=permanent)
        return data

    async def _slack_user(self, token: str, email: str) -> str:
        key = f"{token[-8:]}:{email}"  # the same email can be a different person in another Slack
        hit = self._slack_ids.get(key)
        if hit and hit[0] > time.time() - 3600:
            return hit[1]
        data = await self._slack_api(token, "users.lookupByEmail", email=email)
        uid = data["user"]["id"]
        self._slack_ids[key] = (time.time(), uid)
        return uid

    def _take_turn(self, destination: str) -> None:
        """Space out messages to one channel or person (see PACE_SECONDS). Too soon: `Paced`, so the
        message waits in the queue instead of holding up every other company's messages."""
        now = time.monotonic()
        wait = self._last_post.get(destination, -1e9) + self.pace - now
        if wait > 0:
            raise Paced(time.time() + wait)
        self._last_post[destination] = now
        if len(self._last_post) > 1000:  # forget destinations we haven't posted to lately
            self._last_post = {k: v for k, v in self._last_post.items() if v > now - 60}

    async def send(self, row: dict[str, Any]) -> None:
        msg = row["payload"]
        channel = row["channel"]
        if channel in ("slack", "teams"):
            url = self._webhook_url(channel, row["target"])
            self._take_turn(url)
            body = render_slack(msg) if channel == "slack" else render_teams(msg)
            await self._post_webhook(url, body)
        elif channel == "slack_dm":
            token = self.s.slack_bot_token_for(row.get("workspace"))
            if not token:
                raise DeliveryError("no Slack bot token is set for this company any more", permanent=True)
            user = self.store.get_user(row["target"])
            if not user or not user.get("email"):
                raise DeliveryError("that person has no email address", permanent=True)
            slack_id = await self._slack_user(token, user["email"])
            self._take_turn(f"slack-dm:{slack_id}")
            await self._slack_api(token, "chat.postMessage", channel=slack_id, **render_slack(msg), unfurl_links=False)
        elif channel == "webpush":
            await self._push(row["target"], render_push(msg))
        else:
            raise DeliveryError(f"unknown channel {channel!r}", permanent=True)

    async def _push(self, user_id: str, message: dict[str, Any]) -> None:
        """To every device the person turned notifications on for. Delivered if any device took it."""
        from . import webpush

        vapid = self.s.notifications.vapid()
        if vapid is None:
            raise DeliveryError("ALCHEMICA_VAPID_PRIVATE_KEY isn't set any more", permanent=True)
        subs = self.store.push_subscriptions_for(user_id)
        if not subs:
            raise DeliveryError("no devices with notifications turned on", permanent=True)
        delivered, errors = 0, []
        for sub in subs:
            try:
                await webpush.send(self._http(), vapid, sub, message)
            except webpush.PushGone as e:  # unsubscribed, expired, or not a push service: forget it
                self.store.delete_push_subscription(sub_id=sub["id"])
                log.info("push subscription %s removed: %s", sub["id"], e)
            except webpush.PushFailed as e:
                errors.append(e)
            else:
                self.store.touch_push_subscription(sub["id"])
                delivered += 1
        if delivered or not errors:
            if not delivered:
                raise DeliveryError("every device had unsubscribed", permanent=True)
            return
        retry = [e for e in errors if not e.permanent]
        raise DeliveryError(f"push: {errors[0]}", retry_after=max((e.retry_after or 0) for e in retry) if retry else None, permanent=not retry)

    def _failed(self, row: dict[str, Any], worker_id: str, error: str, *, permanent: bool = False,
                retry_after: float | None = None) -> None:
        """Schedule the next attempt, or give up after the last one (or at once if it can't work)."""
        retry = self.s.notifications.retry_minutes
        attempt = row["attempts"]  # attempts before this one
        if permanent or attempt >= len(retry):
            self.store.finish_notification(row["id"], sent=False, error=error, worker_id=worker_id)
            log.warning("notification %s (%s → %s) failed for good: %s", row["id"], row["channel"], row["target"], error)
        else:
            wait = max(retry_after or 0, retry[attempt] * 60)
            self.store.finish_notification(row["id"], sent=False, error=error, retry_at=time.time() + wait, worker_id=worker_id)

    async def deliver_due(self, worker_id: str, limit: int = 20) -> int:
        """Send what's due; schedule retries; give up after the last retry. Returns how many were sent.
        `self.paced` says whether some waited for their destination's turn (worth another round soon)."""
        sent, self.paced = 0, False
        rows = self.store.claim_notifications(worker_id, limit)
        try:
            for row in rows:
                if not self.store.renew_claim(row["id"], worker_id):  # we were too slow: another worker took it over
                    continue
                try:
                    await self.send(row)
                except Paced as e:
                    self.store.defer_notification(row["id"], worker_id, e.until)
                    self.paced = True
                except DeliveryError as e:
                    self._failed(row, worker_id, str(e), permanent=e.permanent, retry_after=e.retry_after)
                except Exception as e:  # noqa: BLE001 - one bad message must not stop the others
                    log.exception("notification %s", row["id"])
                    self._failed(row, worker_id, f"{type(e).__name__}: {e}"[:500])
                else:
                    self.store.finish_notification(row["id"], sent=True, worker_id=worker_id)
                    sent += 1
                await asyncio.sleep(0)  # let other work run between sends
        except asyncio.CancelledError:  # stopping: what we didn't finish goes back to the queue
            self.store.release_notifications(worker_id, [r["id"] for r in rows])
            raise
        return sent
