"""Persistence for users, jobs and their append-only event logs (SQLite or Postgres)."""

from __future__ import annotations

import hashlib
import re
import secrets
import time
import uuid
from pathlib import Path
from typing import TYPE_CHECKING, Any

import sqlalchemy as sa

from .db import (LOCAL_USER_ID, accounts, audit, budgets, desktop_handoffs, events, job_keys, jobs, make_engine, migrate, notifications,
                 push_subscriptions, sessions,
                 sqlite_url, usage, users, webhook_deliveries)

if TYPE_CHECKING:
    from .auth.principal import Principal

JOB_FIELDS = {
    "action", "action_arg", "claimed_by", "heartbeat_at", "cancel_requested",
    "workspace", "steps", "title", "url", "repo", "base_branch", "branch", "worktree", "status", "stage", "session_id",
    "cost_usd", "turns", "checks", "pr_url", "summary", "error",
}

ACTIVE = ("queued", "running", "publishing")
_JOB_ID = re.compile(r"[0-9a-f]{1,16}")


class Store:
    """`Store(path)` opens a SQLite file; `Store("postgresql+psycopg://…")` opens Postgres."""

    def __init__(self, target: str | Path | sa.URL):
        url = target if isinstance(target, sa.URL) or (isinstance(target, str) and "://" in target) else sqlite_url(target)
        self.engine = make_engine(url)
        self.schema_version = migrate(self.engine)

    @property
    def dialect(self) -> str:
        return self.engine.dialect.name

    def close(self) -> None:
        self.engine.dispose()

    # ---- users ---------------------------------------------------------------------------
    def ensure_user(self, user_id: str, email: str | None = None, name: str = "", is_group_admin: bool = False) -> dict[str, Any]:
        """Create the user if missing, or refresh their profile fields."""
        with self.engine.begin() as conn:
            row = conn.execute(sa.select(users).where(users.c.id == user_id)).mappings().first()
            if row is None:
                conn.execute(users.insert().values(id=user_id, email=email, name=name, is_group_admin=is_group_admin, created_at=time.time()))
            elif (row["email"], row["name"], row["is_group_admin"]) != (email, name, is_group_admin) and user_id != LOCAL_USER_ID:
                conn.execute(users.update().where(users.c.id == user_id).values(email=email, name=name, is_group_admin=is_group_admin))
        return self.get_user(user_id)  # type: ignore[return-value]

    def get_user(self, user_id: str) -> dict[str, Any] | None:
        with self.engine.connect() as conn:
            row = conn.execute(sa.select(users).where(users.c.id == user_id)).mappings().first()
        return dict(row) if row else None

    def upsert_oidc_user(self, issuer: str, subject: str, email: str, name: str, is_group_admin: bool) -> dict[str, Any]:
        """The user for an identity-provider login, created on first sign-in.

        People are matched by (issuer, subject), never by email alone: an email address can be
        reassigned at the IdP, the subject can't. A pre-created user with the same email and no
        IdP identity yet is linked on first sign-in.
        """
        now = time.time()
        with self.engine.begin() as conn:
            row = conn.execute(
                sa.select(users).where(users.c.oidc_issuer == issuer, users.c.oidc_subject == subject)
            ).mappings().first()
            if row is None:
                same_email = conn.execute(sa.select(users).where(users.c.email == email)).mappings().first()
                if same_email is not None and same_email["oidc_subject"] is None and same_email["id"] != LOCAL_USER_ID:
                    row = same_email
                elif same_email is not None:
                    raise ValueError(f"{email} already belongs to a different sign-in identity.")
            if row is None:
                uid = "u_" + hashlib.sha256(f"{issuer}|{subject}".encode()).hexdigest()[:24]
                conn.execute(users.insert().values(
                    id=uid, email=email, name=name, is_group_admin=is_group_admin, created_at=now,
                    oidc_issuer=issuer, oidc_subject=subject, last_login_at=now,
                ))
            else:
                uid = row["id"]
                conn.execute(users.update().where(users.c.id == uid).values(
                    email=email, name=name, is_group_admin=is_group_admin, oidc_issuer=issuer, oidc_subject=subject, last_login_at=now,
                ))
        return self.get_user(uid)  # type: ignore[return-value]

    # ---- connected accounts (tokens arrive and leave encrypted; the store never sees plaintext)
    def upsert_account(self, user_id: str, provider: str, host: str, **fields: Any) -> dict[str, Any]:
        now = time.time()
        with self.engine.begin() as conn:
            row = conn.execute(sa.select(accounts.c.id).where(
                accounts.c.user_id == user_id, accounts.c.provider == provider, accounts.c.host == host)).first()
            if row is None:
                aid = uuid.uuid4().hex
                conn.execute(accounts.insert().values(id=aid, user_id=user_id, provider=provider, host=host,
                                                      created_at=now, updated_at=now, status="ok", **fields))
            else:
                aid = row[0]
                conn.execute(accounts.update().where(accounts.c.id == aid).values(updated_at=now, status="ok", **fields))
        return self.get_account_by_id(aid)  # type: ignore[return-value]

    def get_account(self, user_id: str, provider: str, host: str) -> dict[str, Any] | None:
        q = sa.select(accounts).where(accounts.c.user_id == user_id, accounts.c.provider == provider, accounts.c.host == host)
        with self.engine.connect() as conn:
            row = conn.execute(q).mappings().first()
        return dict(row) if row else None

    def account_by_external(self, provider: str, external_id: str) -> dict[str, Any] | None:
        """The connected account (and so the person) behind a Jira accountId or a GitHub user id."""
        q = sa.select(accounts).where(accounts.c.provider == provider, accounts.c.external_id == str(external_id))
        with self.engine.connect() as conn:
            row = conn.execute(q.order_by(accounts.c.updated_at.desc())).mappings().first()
        return dict(row) if row else None

    def get_account_by_id(self, account_id: str) -> dict[str, Any] | None:
        with self.engine.connect() as conn:
            row = conn.execute(sa.select(accounts).where(accounts.c.id == account_id)).mappings().first()
        return dict(row) if row else None

    def list_accounts(self, user_id: str) -> list[dict[str, Any]]:
        with self.engine.connect() as conn:
            rows = conn.execute(sa.select(accounts).where(accounts.c.user_id == user_id).order_by(accounts.c.provider)).mappings().all()
        return [dict(r) for r in rows]

    def update_account(self, account_id: str, **fields: Any) -> None:
        with self.engine.begin() as conn:
            conn.execute(accounts.update().where(accounts.c.id == account_id).values(updated_at=time.time(), **fields))

    def delete_account(self, user_id: str, provider: str, host: str) -> bool:
        with self.engine.begin() as conn:
            res = conn.execute(accounts.delete().where(
                accounts.c.user_id == user_id, accounts.c.provider == provider, accounts.c.host == host))
        return bool(res.rowcount)

    # ---- browser sessions ----------------------------------------------------------------
    @staticmethod
    def _session_id(token: str) -> str:
        return hashlib.sha256(token.encode()).hexdigest()

    def create_session(self, user_id: str, days: float, user_agent: str = "") -> str:
        """Returns the raw token for the cookie; only its hash is stored."""
        token = secrets.token_urlsafe(32)
        now = time.time()
        with self.engine.begin() as conn:
            conn.execute(sessions.delete().where(sessions.c.expires_at < now))  # tidy up as we go
            conn.execute(sessions.insert().values(
                id=self._session_id(token), user_id=user_id, created_at=now, expires_at=now + days * 86400,
                last_seen_at=now, user_agent=user_agent[:300],
            ))
        return token

    def session_user(self, token: str | None) -> dict[str, Any] | None:
        """The user behind a session cookie, or None if missing, unknown or expired."""
        if not token:
            return None
        sid = self._session_id(token)
        now = time.time()
        with self.engine.connect() as conn:
            row = conn.execute(sa.select(sessions).where(sessions.c.id == sid)).mappings().first()
        if row is None or row["expires_at"] < now:
            return None
        if now - row["last_seen_at"] > 300:
            with self.engine.begin() as conn:
                conn.execute(sessions.update().where(sessions.c.id == sid).values(last_seen_at=now))
        return self.get_user(row["user_id"])

    def delete_session(self, token: str | None) -> None:
        if token:
            with self.engine.begin() as conn:
                conn.execute(sessions.delete().where(sessions.c.id == self._session_id(token)))

    def delete_user_sessions(self, user_id: str) -> None:
        with self.engine.begin() as conn:
            conn.execute(sessions.delete().where(sessions.c.user_id == user_id))

    # ---- jobs ----------------------------------------------------------------------------
    def create_job(
        self, source: str, ref: str, spec: dict[str, Any], title: str = "", workspace: str = "", owner_id: str = LOCAL_USER_ID
    ) -> dict[str, Any]:
        now = time.time()
        for _ in range(5):
            jid = uuid.uuid4().hex[:8]
            try:
                with self.engine.begin() as conn:
                    conn.execute(jobs.insert().values(
                        id=jid, created_at=now, updated_at=now, source=source, workspace=workspace, owner_id=owner_id,
                        ref=ref, title=title, status="queued", spec=spec,
                    ))
                return self.get_job(jid)  # type: ignore[return-value]
            except sa.exc.IntegrityError:
                if not self.get_user(owner_id):
                    raise
        raise RuntimeError("Could not allocate a job id")

    def update_job(self, jid: str, **fields: Any) -> dict[str, Any]:
        bad = set(fields) - JOB_FIELDS
        if bad:
            raise ValueError(f"unknown job fields: {bad}")
        with self.engine.begin() as conn:
            conn.execute(jobs.update().where(jobs.c.id == jid).values(**fields, updated_at=time.time()))
        return self.get_job(jid)  # type: ignore[return-value]

    def get_job(self, jid: str) -> dict[str, Any] | None:
        """Exact id, or a unique id prefix (like git)."""
        if not jid or not _JOB_ID.fullmatch(jid):
            return None
        with self.engine.connect() as conn:
            row = conn.execute(sa.select(jobs).where(jobs.c.id == jid)).mappings().first()
            if row is None:
                rows = conn.execute(sa.select(jobs).where(jobs.c.id.like(jid + "%")).limit(2)).mappings().all()
                row = rows[0] if len(rows) == 1 else None
        return dict(row) if row else None

    def list_jobs(self, limit: int = 100, visible_to: "Principal | None" = None) -> list[dict[str, Any]]:
        """Newest first. With `visible_to`, only jobs that person may see."""
        q = sa.select(jobs).order_by(jobs.c.created_at.desc()).limit(limit)
        if visible_to is not None and not visible_to.is_group_admin:
            admin_of = visible_to.admin_workspaces()
            cond = jobs.c.owner_id == visible_to.user_id
            if admin_of:
                cond = sa.or_(cond, sa.func.lower(jobs.c.workspace).in_(admin_of))
            q = q.where(cond)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def active_jobs(self) -> list[dict[str, Any]]:
        q = sa.select(jobs).where(jobs.c.status.in_(ACTIVE)).order_by(jobs.c.created_at)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    # ---- the job queue (group mode) -------------------------------------------------------
    def enqueue(self, jid: str, action: str, arg: Any = None) -> dict[str, Any]:
        return self.update_job(jid, status="queued", action=action, action_arg=arg, claimed_by=None, cancel_requested=False, error=None)

    def claim_next(self, worker_id: str) -> dict[str, Any] | None:
        """Claim the oldest queued job. Safe with many workers: the conditional update wins once."""
        now = time.time()
        with self.engine.connect() as conn:
            ids = [r[0] for r in conn.execute(
                sa.select(jobs.c.id).where(jobs.c.status == "queued", jobs.c.action.is_not(None), jobs.c.claimed_by.is_(None))
                .order_by(jobs.c.updated_at).limit(10))]
        for jid in ids:
            with self.engine.begin() as conn:
                won = conn.execute(jobs.update().where(
                    jobs.c.id == jid, jobs.c.status == "queued", jobs.c.claimed_by.is_(None),
                ).values(claimed_by=worker_id, heartbeat_at=now, updated_at=now)).rowcount
            if won == 1:
                return self.get_job(jid)
        return None

    def heartbeat(self, jid: str, worker_id: str) -> bool:
        """Still ours? Returns False if the claim was lost."""
        with self.engine.begin() as conn:
            return conn.execute(jobs.update().where(jobs.c.id == jid, jobs.c.claimed_by == worker_id)
                                .values(heartbeat_at=time.time())).rowcount == 1

    def release(self, jid: str, worker_id: str) -> None:
        with self.engine.begin() as conn:
            conn.execute(jobs.update().where(jobs.c.id == jid, jobs.c.claimed_by == worker_id).values(
                claimed_by=None, action=None, action_arg=None, cancel_requested=False, updated_at=time.time()))

    def cancel_unclaimed(self, jid: str) -> bool:
        """Cancel a job no worker has picked up yet. False if a worker already has it."""
        with self.engine.begin() as conn:
            return conn.execute(jobs.update().where(jobs.c.id == jid, jobs.c.claimed_by.is_(None), jobs.c.status == "queued").values(
                status="cancelled", stage=None, action=None, action_arg=None, updated_at=time.time())).rowcount == 1

    def stale_claims(self, older_than: float) -> list[dict[str, Any]]:
        q = sa.select(jobs).where(jobs.c.claimed_by.is_not(None), jobs.c.heartbeat_at < time.time() - older_than)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def jobs_updated_since(self, ts: float, limit: int = 500) -> list[dict[str, Any]]:
        q = sa.select(jobs).where(jobs.c.updated_at > ts).order_by(jobs.c.updated_at).limit(limit)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def events_since(self, after: int, limit: int = 1000) -> list[dict[str, Any]]:
        q = sa.select(events).where(events.c.id > after).order_by(events.c.id).limit(limit)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def last_event_id(self) -> int:
        with self.engine.connect() as conn:
            return conn.execute(sa.select(sa.func.max(events.c.id))).scalar() or 0

    # ---- throwaway LLM keys + usage (LLM proxy) -----------------------------------------
    def create_job_key(self, job_id: str, user_id: str, workspace: str, budget_usd: float) -> str:
        key = "alc-job-" + secrets.token_urlsafe(32)
        with self.engine.begin() as conn:
            conn.execute(job_keys.insert().values(
                id=self._session_id(key), job_id=job_id, user_id=user_id, workspace=workspace,
                budget_usd=budget_usd, spent_usd=0.0, created_at=time.time()))
        return key

    def job_key(self, key: str | None) -> dict[str, Any] | None:
        """The live (not revoked) key row for a raw key."""
        if not key:
            return None
        with self.engine.connect() as conn:
            row = conn.execute(sa.select(job_keys).where(job_keys.c.id == self._session_id(key), job_keys.c.revoked_at.is_(None))).mappings().first()
        return dict(row) if row else None

    def revoke_job_keys(self, job_id: str) -> None:
        with self.engine.begin() as conn:
            conn.execute(job_keys.update().where(job_keys.c.job_id == job_id, job_keys.c.revoked_at.is_(None)).values(revoked_at=time.time()))

    def record_usage(self, key_row: dict[str, Any], model: str, tokens: dict[str, int], cost_usd: float) -> None:
        with self.engine.begin() as conn:
            conn.execute(usage.insert().values(
                job_id=key_row["job_id"], key_id=key_row["id"], user_id=key_row["user_id"], workspace=key_row["workspace"],
                model=model, cost_usd=cost_usd, at=time.time(),
                input_tokens=tokens.get("input", 0), output_tokens=tokens.get("output", 0),
                cache_write_tokens=tokens.get("cache_write", 0), cache_read_tokens=tokens.get("cache_read", 0)))
            conn.execute(job_keys.update().where(job_keys.c.id == key_row["id"]).values(spent_usd=job_keys.c.spent_usd + cost_usd))

    def record_local_usage(self, job_id: str, user_id: str, workspace: str, model: str, cost_usd: float) -> None:
        """Personal mode (no LLM proxy): what the agent reported for one run, so spend reports and budgets work too."""
        if cost_usd <= 0:
            return
        with self.engine.begin() as conn:
            conn.execute(usage.insert().values(job_id=job_id, key_id="local", user_id=user_id, workspace=workspace,
                                               model=model, cost_usd=cost_usd, at=time.time()))

    def job_spent(self, job_id: str) -> float:
        with self.engine.connect() as conn:
            return float(conn.execute(sa.select(sa.func.coalesce(sa.func.sum(usage.c.cost_usd), 0.0)).where(usage.c.job_id == job_id)).scalar() or 0.0)

    # ---- spend (for budgets and the admin page) ------------------------------------------
    @staticmethod
    def _usage_where(q: Any, since: float, until: float | None, user_id: str | None, workspaces: list[str] | None) -> Any:
        q = q.where(usage.c.at >= since)
        if until is not None:
            q = q.where(usage.c.at < until)
        if user_id is not None:
            q = q.where(usage.c.user_id == user_id)
        if workspaces is not None:
            q = q.where(sa.func.lower(usage.c.workspace).in_([w.lower() for w in workspaces]))
        return q

    def spent(self, since: float, until: float | None = None, user_id: str | None = None, workspaces: list[str] | None = None) -> float:
        q = self._usage_where(sa.select(sa.func.coalesce(sa.func.sum(usage.c.cost_usd), 0.0)), since, until, user_id, workspaces)
        with self.engine.connect() as conn:
            return float(conn.execute(q).scalar() or 0.0)

    def spend_by(self, column: str, since: float, until: float | None = None, workspaces: list[str] | None = None,
                 user_id: str | None = None) -> dict[str, dict[str, float]]:
        """Totals grouped by "user_id", "workspace" or "model": {key: {cost, calls, input, output}}."""
        col = usage.c[column]
        q = sa.select(col, sa.func.sum(usage.c.cost_usd), sa.func.count(),
                      sa.func.sum(usage.c.input_tokens + usage.c.cache_write_tokens + usage.c.cache_read_tokens),
                      sa.func.sum(usage.c.output_tokens)).group_by(col)
        q = self._usage_where(q, since, until, user_id, workspaces)
        with self.engine.connect() as conn:
            return {str(k): {"cost": float(c or 0), "calls": int(n or 0), "input": int(i or 0), "output": int(o or 0)}
                    for k, c, n, i, o in conn.execute(q).all()}

    def daily_spend(self, since: float, until: float | None = None, workspaces: list[str] | None = None) -> dict[int, float]:
        """{UTC day number (epoch seconds // 86400): cost}."""
        day = sa.cast(usage.c.at, sa.BigInteger) // 86400
        q = self._usage_where(sa.select(day, sa.func.sum(usage.c.cost_usd)).group_by(day), since, until, None, workspaces)
        with self.engine.connect() as conn:
            return {int(d): float(c or 0) for d, c in conn.execute(q).all()}

    # ---- budgets (admin overrides) -----------------------------------------------------
    def budget_overrides(self) -> dict[str, dict[str, Any]]:
        with self.engine.connect() as conn:
            return {r["scope"]: dict(r) for r in conn.execute(sa.select(budgets)).mappings().all()}

    def set_budget(self, scope: str, monthly_usd: float, by: str) -> None:
        now = time.time()
        with self.engine.begin() as conn:
            if conn.execute(budgets.update().where(budgets.c.scope == scope).values(
                    monthly_usd=monthly_usd, updated_by=by, updated_at=now)).rowcount == 0:
                conn.execute(budgets.insert().values(scope=scope, monthly_usd=monthly_usd, updated_by=by, updated_at=now))

    def clear_budget(self, scope: str) -> bool:
        with self.engine.begin() as conn:
            return conn.execute(budgets.delete().where(budgets.c.scope == scope)).rowcount > 0

    # ---- preferences -------------------------------------------------------------------------
    def get_preferences(self, user_id: str) -> dict[str, Any]:
        with self.engine.connect() as conn:
            value = conn.execute(sa.select(users.c.preferences).where(users.c.id == user_id)).scalar()
        return dict(value) if isinstance(value, dict) else {}

    def set_preferences(self, user_id: str, prefs: dict[str, Any]) -> None:
        with self.engine.begin() as conn:
            conn.execute(users.update().where(users.c.id == user_id).values(preferences=prefs))

    def open_job_for_ref(self, workspace: str, ref: str) -> dict[str, Any] | None:
        """A job for this ticket that is still under way or waiting for its owner, if any."""
        q = (sa.select(jobs).where(sa.func.lower(jobs.c.workspace) == workspace.lower(), sa.func.lower(jobs.c.ref) == ref.lower(),
                                   jobs.c.status.in_((*ACTIVE, "awaiting_approval")))
             .order_by(jobs.c.created_at.desc()))
        with self.engine.connect() as conn:
            row = conn.execute(q).mappings().first()
        return dict(row) if row else None

    # ---- the notification outbox ------------------------------------------------------------
    def enqueue_notification(self, event: str, channel: str, target: str, payload: dict[str, Any], *,
                             workspace: str = "", job_id: str = "", user_id: str = "") -> int:
        now = time.time()
        with self.engine.begin() as conn:
            res = conn.execute(notifications.insert().values(
                created_at=now, event=event, channel=channel, target=target, workspace=workspace, job_id=job_id,
                user_id=user_id, payload=payload, status="pending", attempts=0, next_attempt_at=now))
            return int(res.inserted_primary_key[0])  # type: ignore[index]

    def claim_notifications(self, worker_id: str, limit: int = 20, stale_after: float = 300) -> list[dict[str, Any]]:
        """Due messages, each claimed by exactly one worker. A claim older than `stale_after`
        seconds (a worker that died mid-send) is taken over."""
        now = time.time()
        due = sa.or_(sa.and_(notifications.c.status == "pending", notifications.c.next_attempt_at <= now),
                     sa.and_(notifications.c.status == "sending", notifications.c.claimed_at < now - stale_after))
        with self.engine.connect() as conn:
            rows = conn.execute(sa.select(notifications.c.id, notifications.c.status, notifications.c.claimed_at)
                                .where(due).order_by(notifications.c.next_attempt_at).limit(limit)).all()
        claimed = []
        for nid, status, claimed_at in rows:
            cond = [notifications.c.id == nid, notifications.c.status == status]
            cond.append(notifications.c.claimed_at.is_(None) if claimed_at is None else notifications.c.claimed_at == claimed_at)
            with self.engine.begin() as conn:
                if conn.execute(notifications.update().where(*cond).values(status="sending", claimed_by=worker_id, claimed_at=now)).rowcount == 1:
                    claimed.append(dict(conn.execute(sa.select(notifications).where(notifications.c.id == nid)).mappings().one()))
        return claimed

    def renew_claim(self, nid: int, worker_id: str) -> bool:
        """Right before sending: still ours? (A slow batch can outlast `stale_after`, and then another
        worker takes the row over.) Renewing restarts the clock."""
        with self.engine.begin() as conn:
            return conn.execute(notifications.update()
                                .where(notifications.c.id == nid, notifications.c.claimed_by == worker_id, notifications.c.status == "sending")
                                .values(claimed_at=time.time())).rowcount == 1

    def defer_notification(self, nid: int, worker_id: str, until: float) -> None:
        """Not yet (its destination had a message a moment ago). Not an attempt."""
        with self.engine.begin() as conn:
            conn.execute(notifications.update()
                         .where(notifications.c.id == nid, notifications.c.claimed_by == worker_id, notifications.c.status == "sending")
                         .values(status="pending", next_attempt_at=until, claimed_by=None, claimed_at=None))

    def finish_notification(self, nid: int, *, sent: bool, error: str = "", retry_at: float | None = None,
                            worker_id: str | None = None) -> None:
        """Record an attempt. With `worker_id`, only if the row is still that worker's claim."""
        values: dict[str, Any] = {"claimed_by": None, "claimed_at": None, "attempts": notifications.c.attempts + 1}
        if sent:
            values |= {"status": "sent", "sent_at": time.time(), "last_error": None}
        elif retry_at is not None:
            values |= {"status": "pending", "next_attempt_at": retry_at, "last_error": error[:2000]}
        else:
            values |= {"status": "failed", "last_error": error[:2000]}
        cond = [notifications.c.id == nid]
        if worker_id is not None:
            cond += [notifications.c.claimed_by == worker_id, notifications.c.status == "sending"]
        with self.engine.begin() as conn:
            conn.execute(notifications.update().where(*cond).values(**values))

    def release_notifications(self, worker_id: str, ids: list[int]) -> None:
        """Hand back messages this worker claimed but didn't get to (it's stopping), so they go out now
        rather than after the stale-claim wait."""
        if ids:
            with self.engine.begin() as conn:
                conn.execute(notifications.update()
                             .where(notifications.c.id.in_(ids), notifications.c.claimed_by == worker_id, notifications.c.status == "sending")
                             .values(status="pending", claimed_by=None, claimed_at=None))

    def notifications_for(self, event: str, target: str, since: float) -> list[dict[str, Any]]:
        """One recipient's messages of one kind since a moment (for "at most once a day")."""
        q = sa.select(notifications).where(notifications.c.event == event, notifications.c.target == target,
                                           notifications.c.created_at > since)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def list_notifications(self, workspaces: list[str] | None = None, limit: int = 100) -> list[dict[str, Any]]:
        q = sa.select(notifications).order_by(notifications.c.id.desc()).limit(limit)
        if workspaces is not None:
            q = q.where(sa.func.lower(notifications.c.workspace).in_([w.lower() for w in workspaces]))
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    # ---- Web Push subscriptions ------------------------------------------------------------------
    def save_push_subscription(self, user_id: str, endpoint: str, p256dh: str, auth: str, label: str = "") -> int:
        """This browser, for this person (a browser moving to someone else's account moves with it)."""
        now = time.time()
        with self.engine.begin() as conn:
            row = conn.execute(sa.select(push_subscriptions.c.id).where(push_subscriptions.c.endpoint == endpoint)).first()
            values = {"user_id": user_id, "p256dh": p256dh, "auth": auth, "label": label[:120]}
            if row:
                conn.execute(push_subscriptions.update().where(push_subscriptions.c.id == row[0]).values(**values))
                return int(row[0])
            return int(conn.execute(push_subscriptions.insert().values(endpoint=endpoint, created_at=now, **values)).inserted_primary_key[0])

    def push_subscriptions_for(self, user_id: str) -> list[dict[str, Any]]:
        with self.engine.connect() as conn:
            q = sa.select(push_subscriptions).where(push_subscriptions.c.user_id == user_id).order_by(push_subscriptions.c.created_at)
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def delete_push_subscription(self, *, user_id: str | None = None, endpoint: str | None = None, sub_id: int | None = None) -> int:
        cond = []
        if user_id is not None:
            cond.append(push_subscriptions.c.user_id == user_id)
        if endpoint is not None:
            cond.append(push_subscriptions.c.endpoint == endpoint)
        if sub_id is not None:
            cond.append(push_subscriptions.c.id == sub_id)
        if not cond:
            return 0
        with self.engine.begin() as conn:
            return conn.execute(push_subscriptions.delete().where(*cond)).rowcount

    def touch_push_subscription(self, sub_id: int) -> None:
        with self.engine.begin() as conn:
            conn.execute(push_subscriptions.update().where(push_subscriptions.c.id == sub_id).values(last_used_at=time.time()))

    # ---- desktop app sign-in handoff -------------------------------------------------------------
    def create_handoff(self, user_id: str, challenge: str, ttl: float = 120) -> str:
        code = secrets.token_urlsafe(32)
        now = time.time()
        with self.engine.begin() as conn:
            conn.execute(desktop_handoffs.delete().where(desktop_handoffs.c.expires_at < now - 3600))
            conn.execute(desktop_handoffs.insert().values(code_hash=hashlib.sha256(code.encode()).hexdigest(), user_id=user_id,
                                                          challenge=challenge, expires_at=now + ttl))
        return code

    def claim_handoff(self, code: str, challenge: str) -> str | None:
        """The user id, once: the code must be fresh, unused, and match the app window's secret."""
        h = hashlib.sha256(code.encode()).hexdigest()
        with self.engine.begin() as conn:
            row = conn.execute(sa.select(desktop_handoffs).where(desktop_handoffs.c.code_hash == h)).mappings().first()
            if not row or row["used"] or row["expires_at"] < time.time():
                return None
            # used up even when the secret doesn't match: a stolen code gets one try, not many
            done = conn.execute(desktop_handoffs.update().where(desktop_handoffs.c.code_hash == h, desktop_handoffs.c.used.is_(False))
                                .values(used=True)).rowcount
            if done != 1 or not secrets.compare_digest(row["challenge"], challenge):
                return None
            return str(row["user_id"])

    # ---- webhook deliveries --------------------------------------------------------------------
    @staticmethod
    def _delivery_key(delivery_id: str) -> str:
        """Ids are opaque and their length isn't promised: a long one is kept as its digest, never cut short."""
        return delivery_id if len(delivery_id) <= 120 else "sha256:" + hashlib.sha256(delivery_id.encode()).hexdigest()

    def record_delivery(self, source: str, delivery_id: str, event: str, *, outcome: str = "received",
                        workspace: str = "", ref: str = "", detail: dict[str, Any] | None = None,
                        body_sha: str | None = None) -> bool:
        """False if this delivery (its id, or its exact signed body) was already recorded: a retry,
        or a replay. Each one is handled once."""
        try:
            with self.engine.begin() as conn:
                conn.execute(webhook_deliveries.insert().values(
                    source=source, delivery_id=self._delivery_key(delivery_id), received_at=time.time(), event=event[:64],
                    workspace=workspace, ref=ref[:200], outcome=outcome, detail=detail or {}, body_sha=body_sha))
            return True
        except sa.exc.IntegrityError:
            return False

    def update_delivery(self, source: str, delivery_id: str, **fields: Any) -> None:
        allowed = {k: v for k, v in fields.items() if k in ("outcome", "workspace", "ref", "detail", "owner_id", "job_id", "event")}
        with self.engine.begin() as conn:
            conn.execute(webhook_deliveries.update().where(
                webhook_deliveries.c.source == source, webhook_deliveries.c.delivery_id == self._delivery_key(delivery_id)).values(**allowed))

    def list_deliveries(self, workspaces: list[str] | None = None, limit: int = 100) -> list[dict[str, Any]]:
        q = sa.select(webhook_deliveries).order_by(webhook_deliveries.c.id.desc()).limit(limit)
        if workspaces is not None:
            q = q.where(sa.func.lower(webhook_deliveries.c.workspace).in_([w.lower() for w in workspaces]))
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def prune_integrations(self, older_than: float) -> int:
        """Old webhook deliveries, and notifications that were sent or gave up."""
        with self.engine.begin() as conn:
            n = conn.execute(webhook_deliveries.delete().where(webhook_deliveries.c.received_at < older_than)).rowcount
            n += conn.execute(notifications.delete().where(notifications.c.created_at < older_than,
                                                           notifications.c.status.in_(("sent", "failed")))).rowcount
        return n

    def auto_starts_since(self, owner_id: str, since: float) -> int:
        q = sa.select(sa.func.count()).select_from(webhook_deliveries).where(
            webhook_deliveries.c.owner_id == owner_id, webhook_deliveries.c.outcome == "started", webhook_deliveries.c.received_at >= since)
        with self.engine.connect() as conn:
            return int(conn.execute(q).scalar() or 0)

    # ---- people, jobs for admins ---------------------------------------------------------
    def list_users(self) -> list[dict[str, Any]]:
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(sa.select(users).order_by(users.c.name, users.c.email)).mappings().all()]

    def query_jobs(self, workspaces: list[str] | None = None, owner_id: str | None = None, status: str | None = None,
                   since: float | None = None, limit: int = 200) -> list[dict[str, Any]]:
        q = sa.select(jobs).order_by(jobs.c.created_at.desc()).limit(limit)
        if workspaces is not None:
            q = q.where(sa.func.lower(jobs.c.workspace).in_([w.lower() for w in workspaces]))
        if owner_id:
            q = q.where(jobs.c.owner_id == owner_id)
        if status:
            q = q.where(jobs.c.status == status)
        if since is not None:
            q = q.where(jobs.c.created_at >= since)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def job_counts(self, since: float, until: float | None = None, workspaces: list[str] | None = None,
                   owner_id: str | None = None) -> dict[str, dict[str, int]]:
        """{workspace: {status: n}} for jobs created in [since, until)."""
        q = sa.select(jobs.c.workspace, jobs.c.status, sa.func.count()).where(jobs.c.created_at >= since).group_by(jobs.c.workspace, jobs.c.status)
        if until is not None:
            q = q.where(jobs.c.created_at < until)
        if owner_id is not None:
            q = q.where(jobs.c.owner_id == owner_id)
        if workspaces is not None:
            q = q.where(sa.func.lower(jobs.c.workspace).in_([w.lower() for w in workspaces]))
        out: dict[str, dict[str, int]] = {}
        with self.engine.connect() as conn:
            for ws, status, n in conn.execute(q).all():
                out.setdefault(ws, {})[status] = int(n)
        return out

    # ---- audit log -----------------------------------------------------------------------
    def audit(self, actor: "Principal | None", action: str, workspace: str = "", target: str = "",
              detail: dict[str, Any] | None = None, ip: str = "", actor_email: str | None = None) -> None:
        """Append to the audit log. `actor` None = alchemica itself; `actor_email` names someone
        who isn't a user (yet), e.g. a refused sign-in."""
        with self.engine.begin() as conn:
            conn.execute(audit.insert().values(
                at=time.time(), actor_id=actor.user_id if actor else None,
                actor_email=actor_email if actor_email is not None else ((actor.email or actor.name) if actor else ""),
                action=action, workspace=workspace or "", target=str(target or "")[:200], detail=detail or {}, ip=ip[:64]))

    def audit_log(self, workspaces: list[str] | None = None, actor_id: str | None = None, action: str | None = None,
                  before_id: int | None = None, limit: int = 100) -> list[dict[str, Any]]:
        """Newest first. `workspaces`: only entries about those companies (plus the viewer's own, via actor_id)."""
        q = sa.select(audit).order_by(audit.c.id.desc()).limit(limit)
        if workspaces is not None:
            q = q.where(sa.func.lower(audit.c.workspace).in_([w.lower() for w in workspaces]))
        if actor_id:
            q = q.where(audit.c.actor_id == actor_id)
        if action:
            q = q.where(audit.c.action.like(action.replace("%", "") + "%"))
        if before_id:
            q = q.where(audit.c.id < before_id)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]

    def prune_audit(self, older_than: float) -> int:
        with self.engine.begin() as conn:
            return conn.execute(audit.delete().where(audit.c.at < older_than)).rowcount

    # ---- events --------------------------------------------------------------------------
    def add_event(self, jid: str, type_: str, data: dict[str, Any]) -> dict[str, Any]:
        ts = time.time()
        with self.engine.begin() as conn:
            res = conn.execute(events.insert().values(job_id=jid, ts=ts, type=type_, data=data))
            eid = res.inserted_primary_key[0]  # type: ignore[index]
        return {"id": eid, "job_id": jid, "ts": ts, "type": type_, "data": data}

    def events(self, jid: str, after: int = 0, limit: int = 2000) -> list[dict[str, Any]]:
        q = sa.select(events).where(events.c.job_id == jid, events.c.id > after).order_by(events.c.id).limit(limit)
        with self.engine.connect() as conn:
            return [dict(r) for r in conn.execute(q).mappings().all()]
