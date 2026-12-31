"""The admin API: spend and budgets, people, every job, and the audit log.

- Group admins see everything and are the only ones who change budgets.
- Company admins see their own companies: spend inside them, their members, their jobs, and
  audit entries about them. Spend a person has in other companies stays private.
- Everyone else gets 403.
"""

from __future__ import annotations

import time
from datetime import datetime, timezone
from typing import Any

from fastapi import APIRouter, HTTPException
from pydantic import BaseModel

from .auth.principal import Principal, local_principal, principal_for_user
from .budgets import Budgets, month_bounds, parse_scope
from .config import Settings
from .db import LOCAL_USER_ID
from .store import Store

MAX_BUDGET_USD = 1_000_000


class TestMessageIn(BaseModel):
    workspace: str
    channel: str  # slack | teams


class BudgetIn(BaseModel):
    scope: str
    monthly_usd: float | None = None  # None: back to the default from the config file


def admin_scope(p: Principal) -> list[str] | None:
    """None: everything (group admin). Otherwise the companies this person administers."""
    if p.is_group_admin:
        return None
    mine = p.admin_workspaces()
    if not mine:
        raise HTTPException(403, "Only admins can open the admin page.")
    return mine


def build_admin_router(s: Settings, store: Store, budgets: Budgets, Me: Any,  # noqa: N803 - a FastAPI dependency
                       webhook_rejected: Any = lambda: 0, webhook_foreign: Any = lambda: 0) -> APIRouter:
    router = APIRouter(prefix="/admin")

    def month_or_400(month: str | None) -> tuple[float, float, str]:
        try:
            return month_bounds(month)
        except ValueError as e:
            raise HTTPException(400, str(e)) from None

    def companies_in(scope: list[str] | None) -> list[Any]:
        return [w for w in s.workspaces if scope is None or w.id.lower() in scope]

    def people_index() -> dict[str, dict[str, Any]]:
        return {u["id"]: u for u in store.list_users()}

    def person(users: dict[str, dict[str, Any]], uid: str | None) -> dict[str, Any]:
        u = users.get(uid or "") or {}
        return {"id": uid, "name": u.get("name") or u.get("email") or uid or "alchemica", "email": u.get("email")}

    # ---- spend + budgets -------------------------------------------------------------
    @router.get("/summary")
    async def summary(month: str | None = None, p: Principal = Me) -> dict[str, Any]:
        scope = admin_scope(p)
        start, end, label = month_or_400(month)
        overrides = store.budget_overrides()
        users = people_index()
        by_ws = {k.lower(): v for k, v in store.spend_by("workspace", start, end, scope).items()}
        by_user = store.spend_by("user_id", start, end, scope)
        counts = store.job_counts(start, end, scope)

        companies = []
        for ws in companies_in(scope):
            spend = by_ws.get(ws.id.lower(), {})
            b = budgets.budget(f"company:{ws.id.lower()}", month=label, overrides=overrides)
            companies.append({"id": ws.id, "name": ws.name, "color": ws.color, "spent_usd": round(spend.get("cost", 0.0), 4),
                              "calls": spend.get("calls", 0), "budget": b.to_dict(),
                              "jobs": {k: v for c, d in counts.items() if c.lower() == ws.id.lower() for k, v in d.items()}})

        people_ids = set(by_user)
        if scope is None:  # group admins also see everyone who has a personal limit
            people_ids |= {key.split(":", 1)[1] for key in overrides if key.startswith("person:")}
        people = []
        for uid in people_ids:
            spend = by_user.get(uid, {})
            entry = person(users, uid) | {"spent_usd": round(spend.get("cost", 0.0), 4), "calls": spend.get("calls", 0)}
            if scope is None:  # a person's limit covers every company: only group admins see it
                entry["budget"] = budgets.budget(f"person:{uid}", email=entry["email"], month=label, overrides=overrides).to_dict()
            people.append(entry)
        people.sort(key=lambda e: (-e["spent_usd"], e["name"] or ""))

        models = [{"model": m, "spent_usd": round(v["cost"], 4), "calls": v["calls"], "input_tokens": v["input"], "output_tokens": v["output"]}
                  for m, v in sorted(store.spend_by("model", start, end, scope).items(), key=lambda kv: -kv[1]["cost"])]
        per_day = store.daily_spend(start, end, scope)
        last_day = min(end, time.time() + 86400)
        days = []
        d = int(start // 86400)
        while d * 86400 < last_day and d * 86400 < end:
            days.append({"date": datetime.fromtimestamp(d * 86400, tz=timezone.utc).strftime("%Y-%m-%d"), "spent_usd": round(per_day.get(d, 0.0), 4)})
            d += 1
        total = sum(v["cost"] for v in by_ws.values())
        return {
            "month": label, "is_group_admin": p.is_group_admin, "can_edit_budgets": p.is_group_admin,
            "companies_in_view": [w.id for w in companies_in(scope)],
            "total_usd": round(total, 4), "calls": sum(v["calls"] for v in by_ws.values()),
            "group": budgets.budget("group", month=label, overrides=overrides).to_dict() if scope is None else None,
            "defaults": {"group": s.budgets.group_monthly_usd, "company": s.budgets.company_monthly_usd,
                         "person": s.budgets.person_monthly_usd, "warn_at": s.budgets.warn_at},
            "companies": companies, "people": people, "models": models, "daily": days,
        }

    @router.put("/budgets")
    async def set_budget(body: BudgetIn, p: Principal = Me) -> dict[str, Any]:
        if not p.is_group_admin:
            raise HTTPException(403, "Only group admins can change budgets.")
        try:
            kind, key = parse_scope(body.scope)
        except ValueError as e:
            raise HTTPException(400, str(e)) from None
        if kind == "company":
            ws = s.find_workspace(key)
            if ws is None:
                raise HTTPException(404, f"No company {key!r}")
            scope, key = f"company:{ws.id.lower()}", ws.id
        elif kind == "person":
            if store.get_user(key) is None:
                raise HTTPException(404, f"No person {key!r}")
            scope = f"person:{key}"
        else:
            scope = "group"
        if body.monthly_usd is not None and not 0 <= body.monthly_usd <= MAX_BUDGET_USD:
            raise HTTPException(400, f"A monthly budget is between $0 (no limit) and ${MAX_BUDGET_USD:,}.")
        before = store.budget_overrides().get(scope)
        workspace = key if kind == "company" else ""
        if body.monthly_usd is None:
            store.clear_budget(scope)
            store.audit(p, "budget.clear", workspace, scope, {"was": before["monthly_usd"] if before else None})
        else:
            store.set_budget(scope, round(body.monthly_usd, 2), p.user_id)
            store.audit(p, "budget.set", workspace, scope, {"was": before["monthly_usd"] if before else None, "now": round(body.monthly_usd, 2)})
        email = (store.get_user(key) or {}).get("email") if kind == "person" else None
        return budgets.budget(scope, email=email, viewer_id=p.user_id).to_dict()

    # ---- people ----------------------------------------------------------------------
    @router.get("/people")
    async def people_list(p: Principal = Me) -> list[dict[str, Any]]:
        scope = admin_scope(p)
        start, end, label = month_bounds()
        spend = store.spend_by("user_id", start, end, scope)
        overrides = store.budget_overrides()
        out = []
        for u in store.list_users():
            if s.group.enabled and u["id"] == LOCAL_USER_ID:
                continue  # the personal-mode user isn't a person here
            accts = store.list_accounts(u["id"]) if s.group.enabled else []
            pr = principal_for_user(s, u, accts) if s.group.enabled else local_principal(s)
            roles = {ws: role for ws, role in pr.memberships.items() if scope is None or ws in scope}
            if scope is not None and not roles:
                continue
            entry = {
                "id": u["id"], "name": u.get("name") or u.get("email"), "email": u.get("email"),
                "is_group_admin": pr.is_group_admin, "roles": roles,
                "last_login_at": u.get("last_login_at"), "created_at": u.get("created_at"),
                "accounts": [{"provider": a["provider"], "login": a["login"], "status": a["status"]} for a in accts],
                "spent_usd": round(spend.get(u["id"], {}).get("cost", 0.0), 4),
            }
            if scope is None:
                entry["budget"] = budgets.budget(f"person:{u['id']}", email=u.get("email"), month=label, overrides=overrides).to_dict()
            out.append(entry)
        out.sort(key=lambda e: (e["name"] or "").lower())
        return out

    # ---- every job in view -----------------------------------------------------------
    @router.get("/jobs")
    async def jobs_list(workspace: str | None = None, owner: str | None = None, status: str | None = None,
                        limit: int = 200, p: Principal = Me) -> list[dict[str, Any]]:
        scope = admin_scope(p)
        wanted = scope
        if workspace and workspace != "all":
            if scope is not None and workspace.lower() not in scope:
                raise HTTPException(404, f"No company {workspace!r}")
            wanted = [workspace.lower()]
        users = people_index()
        rows = store.query_jobs(workspaces=wanted, owner_id=owner or None, status=status or None, limit=max(1, min(limit, 500)))
        return [{k: j[k] for k in ("id", "created_at", "updated_at", "status", "stage", "workspace", "source", "ref", "title",
                                   "repo", "branch", "pr_url", "cost_usd", "error")} | {"owner": person(users, j["owner_id"])}
                for j in rows]

    # ---- audit log -------------------------------------------------------------------
    @router.get("/audit")
    async def audit_list(workspace: str | None = None, actor: str | None = None, action: str | None = None,
                         before: int | None = None, limit: int = 100, p: Principal = Me) -> dict[str, Any]:
        scope = admin_scope(p)
        wanted = scope
        if workspace and workspace != "all":
            if scope is not None and workspace.lower() not in scope:
                raise HTTPException(404, f"No company {workspace!r}")
            wanted = [workspace.lower()]
        limit = max(1, min(limit, 500))
        rows = store.audit_log(workspaces=wanted, actor_id=actor or None, action=action or None, before_id=before, limit=limit)
        users = people_index()
        for r in rows:
            r["actor"] = person(users, r["actor_id"]) if r["actor_id"] else {"id": None, "name": r["actor_email"] or "alchemica", "email": r["actor_email"] or None}
        return {"entries": rows, "next_before": rows[-1]["id"] if len(rows) == limit else None,
                "retention_days": s.audit_retention_days}

    # ---- integrations: webhooks in, notifications out ------------------------------------------
    @router.get("/integrations")
    async def integrations(p: Principal = Me) -> dict[str, Any]:
        scope = admin_scope(p)
        base = (s.group.public_url or "").rstrip("/")
        companies = []
        for ws in companies_in(scope):
            companies.append({
                "id": ws.id, "name": ws.name, "color": ws.color,
                "slack": bool(ws.slack_webhook_url), "teams": bool(ws.teams_webhook_url), "events": list(ws.notify_events),
                "slack_dm": bool(s.slack_bot_token_for(ws.id)), "own_slack_bot": bool(ws.slack_bot_token),
                "auto": {"on": ws.auto_on, "rule": ws.auto_rule_text()},
                "jira_webhook": {"url": f"{base}/hooks/jira/{ws.id}" if base else "", "secret_set": bool(ws.jira_webhook_secret),
                                 "site": ws.jira_base_url},
            })
        def delivery(d: dict[str, Any]) -> dict[str, Any]:
            return {k: d[k] for k in ("id", "source", "received_at", "event", "workspace", "ref", "outcome", "owner_id", "job_id")} | {
                "reason": (d.get("detail") or {}).get("reason", ""), "actor": (d.get("detail") or {}).get("actor", "")}
        def note(n: dict[str, Any]) -> dict[str, Any]:
            pl = n.get("payload") or {}
            target = n["target"] if n["channel"] != "slack_dm" else "direct message"
            return {"id": n["id"], "created_at": n["created_at"], "event": n["event"], "channel": n["channel"], "target": target,
                    "workspace": n["workspace"], "job_id": n["job_id"], "status": n["status"], "attempts": n["attempts"],
                    "sent_at": n["sent_at"], "last_error": n["last_error"], "headline": pl.get("headline", ""), "ref": pl.get("ref", "")}
        return {
            "group_mode": s.group.enabled,
            "github_webhook": {"url": f"{base}/hooks/github" if base else "", "secret_set": bool(s.group.github_webhook_secret)}
                              if scope is None else None,
            "slack_dm": bool(s.notifications.slack_bot_token),
            "companies": companies,
            "deliveries": [delivery(d) for d in store.list_deliveries(scope, limit=50)],
            "rejected_since_start": webhook_rejected() if scope is None else None,
            "foreign_since_start": webhook_foreign() if scope is None else None,
            "notifications": [note(n) for n in store.list_notifications(scope, limit=50)],
            "can_test": True,
        }

    @router.post("/integrations/test")
    async def send_test(body: TestMessageIn, p: Principal = Me) -> dict[str, Any]:
        scope = admin_scope(p)
        ws = s.find_workspace(body.workspace)
        if ws is None or (scope is not None and ws.id.lower() not in scope):
            raise HTTPException(404, f"No company {body.workspace!r}")
        url = ws.slack_webhook_url if body.channel == "slack" else ws.teams_webhook_url if body.channel == "teams" else None
        if not url:
            raise HTTPException(400, f"{ws.name} has no {body.channel} channel set up (see ROLLOUT.md)")
        waiting = [n for n in store.list_notifications([ws.id], limit=200)
                   if n["event"] == "test" and n["channel"] == body.channel and n["status"] in ("pending", "sending")]
        if waiting:  # one at a time: test messages share the queue with real ones
            raise HTTPException(409, f"A test message to {ws.name}'s {body.channel} channel is still waiting to be sent.")
        msg = {"headline": "Test message", "ref": ws.name, "title": "", "company": ws.name, "links": [],
               "text": f"{p.name or p.email or 'An admin'} sent this from alchemica's admin page. Notifications for {ws.name} arrive here."}
        nid = store.enqueue_notification("test", body.channel, ws.id, msg, workspace=ws.id, user_id=p.user_id)
        store.audit(p, "notify.test", ws.id, body.channel)
        return {"queued": nid}

    return router
