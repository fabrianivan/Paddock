"""Jobs that start themselves, from Jira and GitHub webhooks (group mode).

    POST /hooks/github            the group's GitHub App webhook (every company's org)
    POST /hooks/jira/<company>    a company's Jira webhook, signed with that company's secret

Every delivery is checked before anything is read: its signature over the raw body must match the
configured secret, or it is refused (401) and never stored. A signed delivery is recorded once —
the sender's retries of it are acknowledged and ignored — answered right away (202), and then
decided in the background:

- which company it belongs to, and whether it matches that company's rule
  ([workspaces.auto] on = "label" | "assigned" | "status");
- whose ticket it is: the assignee, found through the Atlassian or GitHub account they connected;
- whether that person is a member of the company, turned on automatic starts on their Settings
  page, hasn't reached the hourly limit, and has no job for the ticket that is still open.

Only then is a job submitted, as that person, exactly as if they had pressed Build: their access,
their budget, and their approval before anything is pushed (automatic jobs never publish by
themselves). Each decision, with its reason, goes to `webhook_deliveries` (shown on the admin
page) and started jobs to the audit log.
"""

from __future__ import annotations

import asyncio
import hashlib
import hmac
import json
import logging
import time
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any
from urllib.parse import parse_qs, urlsplit

from .auth.principal import principal_for_user
from .config import Settings, Workspace
from .models import JobSpec
from .prefs import effective

if TYPE_CHECKING:
    from .pipeline import JobManager
    from .store import Store

log = logging.getLogger("alchemica.hooks")

MAX_BODY = 5 * 1024 * 1024


class Rejected(Exception):
    """The delivery isn't trustworthy (bad signature, wrong site): refuse it, store nothing."""

    def __init__(self, status: int, message: str):
        super().__init__(message)
        self.status = status


def signature_ok(secret: str, body: bytes, header: str | None) -> bool:
    """`sha256=<hex HMAC-SHA256 of the raw body>`, compared in constant time.

    `secret` may hold two secrets, `<new>,<old>`, while one is being changed: neither GitHub nor Jira
    signs with both, and Jira drops a delivery we refuse instead of retrying it."""
    keys = [k.strip() for k in (secret or "").split(",") if k.strip()]
    if not keys or not header or not header.startswith("sha256="):
        return False
    got = header.strip().encode()
    ok = False
    for key in keys:  # check every key, so the time taken doesn't say which one matched
        expected = b"sha256=" + hmac.new(key.encode(), body, hashlib.sha256).hexdigest().encode()
        ok |= hmac.compare_digest(expected, got)
    return ok


@dataclass
class Trigger:
    """What a delivery says happened to a ticket, in terms the rules understand."""

    source: str  # github | jira
    delivery_id: str
    event: str
    workspace: Workspace | None
    ref: str = ""  # WEB-142, or owner/repo#12
    url: str = ""
    happened: set[str] = field(default_factory=set)  # labeled | assigned | status
    labels_added: set[str] = field(default_factory=set)
    status: str = ""
    assignees: list[str] = field(default_factory=list)  # Atlassian accountIds or GitHub user ids
    ignore_reason: str = ""
    actor: str = ""  # who made the change: a GitHub login or a Jira display name
    actor_id: str = ""  # their GitHub user id or Atlassian accountId
    actor_must_be_member: bool = False  # trusted only if they map to a member of the company


# ---- reading deliveries ---------------------------------------------------------------------


def github_trigger(settings: Settings, event: str, delivery_id: str, payload: dict[str, Any]) -> Trigger:
    action = payload.get("action") or ""
    t = Trigger("github", delivery_id, f"{event}.{action}" if action else event, None)
    if event != "issues":
        t.ignore_reason = f"{event} events don't start jobs"
        return t
    issue = payload.get("issue") or {}
    repo = (payload.get("repository") or {}).get("full_name") or ""
    if not repo or not issue.get("number"):
        t.ignore_reason = "no repository or issue in the delivery"
        return t
    t.ref, t.url = f"{repo}#{issue['number']}", issue.get("html_url") or ""
    owners = settings.workspaces_for_repo(repo)
    if len(owners) != 1:
        t.ignore_reason = f"{repo} isn't one company's repository" if not owners else f"{repo} belongs to several companies"
        return t
    t.workspace = owners[0]
    if issue.get("pull_request"):
        t.ignore_reason = "pull requests don't start jobs"
        return t
    if issue.get("state") == "closed":
        t.ignore_reason = "the issue is closed"
        return t
    if action == "labeled":
        t.happened.add("labeled")
        t.labels_added = {((payload.get("label") or {}).get("name") or "").lower()}
    elif action == "assigned":
        t.happened.add("assigned")
    elif action == "opened":
        t.labels_added = {(lbl.get("name") or "").lower() for lbl in issue.get("labels") or []}
        if t.labels_added:
            t.happened.add("labeled")
        if issue.get("assignees"):
            t.happened.add("assigned")
    else:
        t.ignore_reason = f"issues.{action} doesn't start jobs"
        return t
    if action == "assigned" and (payload.get("assignee") or {}).get("id"):
        t.assignees = [str(payload["assignee"]["id"])]  # the person just assigned
    else:
        t.assignees = [str(a["id"]) for a in issue.get("assignees") or [] if a.get("id")]
    _github_actor(t, payload, issue)
    return t


TRUSTED_ASSOCIATIONS = {"OWNER", "MEMBER", "COLLABORATOR"}


def _github_actor(t: Trigger, payload: dict[str, Any], issue: dict[str, Any]) -> None:
    """Only a person in the company may start a job: a stranger's issue is the agent's prompt.

    - Apps and bots (Actions, auto-assigners) never start jobs.
    - Labelling or assigning someone else's issue needs triage access on GitHub, so that person
      is trusted, like pressing Build.
    - The issue's own author (opening it, or template labels and assignees) is trusted only if
      GitHub says they belong to the repository, or they connected a member's account here."""
    sender = payload.get("sender") or {}
    t.actor, t.actor_id = str(sender.get("login") or ""), str(sender.get("id") or "")
    if not t.actor_id:
        t.ignore_reason = "the delivery doesn't say who made the change"
    elif sender.get("type") != "User":
        t.ignore_reason = f"changes made by apps or bots ({t.actor or 'unknown'}) don't start jobs"
    elif str((issue.get("user") or {}).get("id") or "") == t.actor_id:
        t.actor_must_be_member = issue.get("author_association") not in TRUSTED_ASSOCIATIONS


def jira_trigger(ws: Workspace, delivery_id: str, payload: dict[str, Any]) -> Trigger:
    event = str(payload.get("webhookEvent") or "")
    t = Trigger("jira", delivery_id, event, ws)
    issue = payload.get("issue") or {}
    fields = issue.get("fields") or {}
    if event not in ("jira:issue_updated", "jira:issue_created"):
        t.ignore_reason = f"{event or 'this event'} doesn't start jobs"
        return t
    if not issue.get("key"):
        t.ignore_reason = "no issue in the delivery"
        return t
    t.ref = str(issue["key"])
    if ws.jira_base_url:
        t.url = f"{ws.jira_base_url}/browse/{t.ref}"
    assignee = (fields.get("assignee") or {}).get("accountId")
    if event == "jira:issue_created":
        t.labels_added = {str(lbl).lower() for lbl in fields.get("labels") or []}
        if t.labels_added:
            t.happened.add("labeled")
        if assignee:
            t.happened.add("assigned")
        status = (fields.get("status") or {}).get("name")
        if status:
            t.happened.add("status")
            t.status = str(status)
    for item in (payload.get("changelog") or {}).get("items") or []:
        name = str(item.get("fieldId") or item.get("field") or "").lower()
        if name == "assignee" and item.get("to"):
            t.happened.add("assigned")
            assignee = str(item["to"])  # the account just assigned
        elif name == "labels":
            before = set((item.get("fromString") or "").lower().split())
            after = set((item.get("toString") or "").lower().split())
            if after - before:
                t.happened.add("labeled")
                t.labels_added |= after - before
        elif name == "status" and item.get("toString"):
            t.happened.add("status")
            t.status = str(item["toString"])
    t.assignees = [str(assignee)] if assignee else []
    if not t.happened:
        t.ignore_reason = "nothing changed that a rule looks at"
        return t
    # Only a person on the company's site may start a job. Service-desk customers ("customer"),
    # Automation and other apps ("app") don't: their text would become the agent's prompt.
    user = payload.get("user") or {}
    t.actor, t.actor_id = str(user.get("displayName") or user.get("accountId") or ""), str(user.get("accountId") or "")
    if not t.actor_id:
        t.ignore_reason = "the delivery doesn't say who made the change"
    elif user.get("accountType", "atlassian") != "atlassian":
        t.ignore_reason = f"changes made by automation, apps or service-desk customers ({t.actor}) don't start jobs"
    return t


def matches_rule(ws: Workspace, t: Trigger) -> str:
    """Empty if the company's rule matches; otherwise why not."""
    if not ws.auto_on:
        return f"automatic starts are off for {ws.name}"
    if ws.auto_on == "label":
        return "" if "labeled" in t.happened and ws.auto_label.lower() in t.labels_added else f"the label {ws.auto_label!r} wasn't added"
    if ws.auto_on == "assigned":
        return "" if "assigned" in t.happened else "nobody was assigned"
    if ws.auto_on == "status":
        wanted = {st.lower() for st in ws.auto_statuses}
        return "" if "status" in t.happened and t.status.lower() in wanted else "the ticket didn't move to a starting status"
    return f"unknown rule {ws.auto_on!r}"


# ---- deciding -------------------------------------------------------------------------------


class AutoStarter:
    def __init__(self, settings: Settings, store: "Store", manager: "JobManager"):
        self.s, self.store, self.mgr = settings, store, manager
        self._locks: dict[str, asyncio.Lock] = {}
        self._tasks: set[asyncio.Task[None]] = set()
        self.rejected = 0  # deliveries refused for a bad signature since start (shown to admins)
        self.foreign = 0  # signed GitHub deliveries about repositories outside the group (not stored)

    def later(self, t: Trigger) -> None:
        """Decide in the background, so the sender gets its answer at once."""
        task = asyncio.create_task(self.handle(t), name=f"alchemica-hook-{t.source}-{t.delivery_id[:12]}")
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)

    async def wait(self) -> None:
        if self._tasks:
            await asyncio.gather(*list(self._tasks), return_exceptions=True)

    def _done(self, t: Trigger, outcome: str, reason: str, **extra: Any) -> str:
        detail = {"reason": reason, **({"actor": t.actor} if t.actor else {}), **extra.pop("detail", {})}
        self.store.update_delivery(t.source, t.delivery_id, outcome=outcome, workspace=t.workspace.id if t.workspace else "",
                                   ref=t.ref, detail=detail, **extra)
        log.info("%s delivery %s (%s %s): %s, %s", t.source, t.delivery_id, t.event, t.ref, outcome, reason)
        return outcome

    def _person(self, provider: str, external_id: str) -> tuple[dict[str, Any] | None, str]:
        account = self.store.account_by_external(provider, external_id)
        if account is None:
            return None, f"the assignee hasn't connected their {'Atlassian' if provider == 'atlassian' else 'GitHub'} account to alchemica"
        user = self.store.get_user(account["user_id"])
        return (user, "") if user else (None, "the assignee's account isn't linked to anyone")

    async def handle(self, t: Trigger) -> str:
        try:
            return await self._handle(t)
        except Exception as e:  # noqa: BLE001 - a bad delivery must never take the server down
            log.exception("handling %s delivery %s", t.source, t.delivery_id)
            return self._done(t, "skipped", f"error: {type(e).__name__}: {e}"[:300])

    async def _handle(self, t: Trigger) -> str:
        if t.ignore_reason or t.workspace is None:
            return self._done(t, "ignored", t.ignore_reason or "not one of the group's companies")
        ws = t.workspace
        why_not = matches_rule(ws, t)
        if why_not:
            return self._done(t, "ignored", why_not)
        if not t.assignees:
            return self._done(t, "skipped", "the ticket has no assignee")
        provider = "atlassian" if t.source == "jira" else "github"
        if t.actor_must_be_member:
            actor, _ = self._person(provider, t.actor_id)
            actor_pr = principal_for_user(self.s, actor, self.store.list_accounts(actor["id"])) if actor else None
            if actor_pr is None or not actor_pr.member_of(ws.id):
                return self._done(t, "ignored", f"{t.actor or 'the author'} opened it and isn't a member of {ws.name}",
                                  detail={"actor": t.actor})
        reasons = []
        for external_id in t.assignees:  # the first assignee who qualifies owns the job
            user, reason = self._person(provider, external_id)
            if user is None:
                reasons.append(reason)
                continue
            principal = principal_for_user(self.s, user, self.store.list_accounts(user["id"]))
            name = user.get("name") or user.get("email") or user["id"]
            if ws.id.lower() not in principal.memberships:  # what Settings shows them: group admins aren't members everywhere
                reasons.append(f"{name} isn't a member of {ws.name}")
                continue
            if not effective(user.get("preferences")).get("auto_start"):
                reasons.append(f"{name} hasn't turned on automatic starts")
                continue
            async with self._locks.setdefault(f"{ws.id.lower()}:{t.ref.lower()}", asyncio.Lock()):  # two deliveries, one ticket
                open_job = self.store.open_job_for_ref(ws.id, t.ref)
                if open_job:
                    return self._done(t, "skipped", f"job {open_job['id']} is already open for {t.ref}", detail={"job": open_job["id"]})
                if self.store.auto_starts_since(user["id"], time.time() - 3600) >= self.s.group.auto_start_per_hour:
                    return self._done(t, "skipped", f"{name} reached the limit of {self.s.group.auto_start_per_hour} automatic jobs an hour",
                                      owner_id=user["id"])
                from .pipeline import PipelineError  # local: the pipeline imports this module's users

                spec = JobSpec(source="jira" if t.source == "jira" else "github", ref=t.ref, workspace=ws.id, auto_publish=False)
                try:
                    job = await self.mgr.submit(spec, by=principal)
                except PipelineError as e:  # a used-up budget, no repo mapping, …: the same answers Build gives
                    return self._done(t, "skipped", str(e)[:300], owner_id=user["id"])
                rule = ws.auto_rule_text()
                self._done(t, "started", f"started job {job['id']} for {name} ({rule})", owner_id=user["id"], job_id=job["id"])
            self.store.audit(None, "auto.start", ws.id, job["id"], {"ref": t.ref, "owner": user["id"], "source": t.source,
                                                                 "delivery": t.delivery_id, "rule": ws.auto_on})
            try:
                self.mgr.notifier.job_event("auto_started", job, note=rule.replace(" to you", f" to {name}"))
            except Exception:  # noqa: BLE001
                log.exception("queueing the auto-start notification")
            return "started"
        return self._done(t, "skipped", "; ".join(dict.fromkeys(reasons)) or "nobody qualifies")


# ---- receiving --------------------------------------------------------------------------------


def parse_json(body: bytes, content_type: str = "") -> dict[str, Any]:
    """The delivery's JSON. GitHub can also send it form-encoded, as `payload=<json>` (the webhook's
    content type setting), and signs those bytes, so the signature is checked before this."""
    if content_type.split(";")[0].strip().lower() == "application/x-www-form-urlencoded":
        try:
            body = parse_qs(body.decode("utf-8"), strict_parsing=True).get("payload", [""])[0].encode()
        except (UnicodeDecodeError, ValueError):
            raise Rejected(400, "the form body can't be read") from None
    try:
        data = json.loads(body)
    except ValueError:
        raise Rejected(400, "the body isn't JSON") from None
    if not isinstance(data, dict):
        raise Rejected(400, "the body isn't a JSON object")
    return data


def jira_site_ok(ws: Workspace, payload: dict[str, Any]) -> bool:
    """A signed delivery must also be about this company's site (a leaked secret can't cross sites)."""
    want = urlsplit(ws.jira_base_url).hostname if ws.jira_base_url else None
    got = urlsplit(str((payload.get("issue") or {}).get("self") or "")).hostname
    return not want or not got or got == want or got == "api.atlassian.com"
