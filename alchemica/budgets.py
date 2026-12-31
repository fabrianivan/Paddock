"""Monthly spending limits on the group's Claude key: per person, per company, and for the group.

A limit comes from, in order: an admin's override (set in the admin page), a specific entry in
[budgets] companies / people, then the [budgets] default for that kind. 0 means no limit.
Months are calendar months in UTC.

Limits are checked when a job is submitted or continued, before every agent run, and by the
LLM proxy before every model call. A call already in flight when a limit is reached still
completes, so spend can pass a limit by the cost of that last call.
"""

from __future__ import annotations

import calendar
import time
from dataclasses import dataclass
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any

if TYPE_CHECKING:
    from .config import Settings
    from .store import Store


def month_bounds(month: str | None = None, now: float | None = None) -> tuple[float, float, str]:
    """(start, end, "YYYY-MM") of a calendar month in UTC; default: the current one."""
    if month:
        try:
            year, mon = (int(x) for x in month.split("-", 1))
            if not 1 <= mon <= 12 or not 2000 <= year <= 2100:
                raise ValueError
        except ValueError:
            raise ValueError(f"Not a month: {month!r} (use YYYY-MM)") from None
    else:
        d = datetime.fromtimestamp(now if now is not None else time.time(), tz=timezone.utc)
        year, mon = d.year, d.month
    start = datetime(year, mon, 1, tzinfo=timezone.utc).timestamp()
    days = calendar.monthrange(year, mon)[1]
    return start, start + days * 86400, f"{year:04d}-{mon:02d}"


@dataclass
class Budget:
    scope: str  # "group" | "company:<workspace id>" | "person:<user id>"
    label: str
    limit_usd: float  # 0 = no limit
    spent_usd: float
    source: str  # "admin" | "config" | "default"
    warn_at: float = 0.8

    @property
    def limited(self) -> bool:
        return self.limit_usd > 0

    @property
    def state(self) -> str:
        if not self.limited:
            return "none"
        if self.spent_usd >= self.limit_usd:
            return "over"
        return "warn" if self.spent_usd >= self.warn_at * self.limit_usd else "ok"

    def refusal(self) -> str:
        return (f"{self.label} (${self.limit_usd:,.2f} a month) is used up: ${self.spent_usd:,.2f} spent this month. "
                "A group admin can raise it on the admin page, or it resets on the 1st (UTC).")

    def to_dict(self) -> dict[str, Any]:
        return {"scope": self.scope, "label": self.label, "limit_usd": round(self.limit_usd, 2), "spent_usd": round(self.spent_usd, 4),
                "remaining_usd": round(max(0.0, self.limit_usd - self.spent_usd), 4) if self.limited else None,
                "state": self.state, "source": self.source}


class Budgets:
    def __init__(self, settings: "Settings", store: "Store"):
        self.s, self.store = settings, store

    # ---- limits --------------------------------------------------------------------------
    def limit(self, scope: str, email: str | None = None, overrides: dict[str, dict[str, Any]] | None = None) -> tuple[float, str]:
        overrides = self.store.budget_overrides() if overrides is None else overrides
        if scope in overrides:
            return float(overrides[scope]["monthly_usd"]), "admin"
        cfg = self.s.budgets
        kind, _, key = scope.partition(":")
        specific = (kind == "company" and key.lower() in cfg.companies) or (kind == "person" and (email or "").lower() in cfg.people)
        return cfg.default_for(scope, email), "config" if specific else "default"

    def label(self, scope: str, viewer_id: str | None = None) -> str:
        kind, _, key = scope.partition(":")
        if kind == "group":
            return "The group's monthly budget"
        if kind == "company":
            ws = self.s.find_workspace(key)
            return f"{ws.name if ws else key}'s monthly budget"
        if key == viewer_id:
            return "Your monthly budget"
        user = self.store.get_user(key) or {}
        return f"{user.get('name') or user.get('email') or key}'s monthly budget"

    # ---- spend ---------------------------------------------------------------------------
    def budget(self, scope: str, *, email: str | None = None, viewer_id: str | None = None, month: str | None = None,
               overrides: dict[str, dict[str, Any]] | None = None, with_spend: bool = True) -> Budget:
        limit, source = self.limit(scope, email, overrides)
        spent = 0.0
        if with_spend:
            start, end, _ = month_bounds(month)
            kind, _, key = scope.partition(":")
            spent = self.store.spent(start, end, user_id=key if kind == "person" else None,
                                     workspaces=[key] if kind == "company" else None)
        return Budget(scope, self.label(scope, viewer_id), limit, spent, source, self.s.budgets.warn_at)

    def for_job(self, user_id: str, workspace: str, email: str | None = None) -> list[Budget]:
        """The limits a job's spending counts against, tightest scope first. Spend is only
        computed where there is a limit, so with no budgets set this costs one query."""
        overrides = self.store.budget_overrides()
        if email is None and self.s.budgets.people:
            email = (self.store.get_user(user_id) or {}).get("email")
        out = []
        for scope in (f"person:{user_id}", f"company:{workspace.lower()}", "group"):
            limit, _ = self.limit(scope, email, overrides)
            out.append(self.budget(scope, email=email, viewer_id=user_id, overrides=overrides, with_spend=limit > 0))
        return out

    def exceeded(self, user_id: str, workspace: str, email: str | None = None) -> Budget | None:
        """The first limit this person's work in this company has used up, if any."""
        return next((b for b in self.for_job(user_id, workspace, email) if b.state == "over"), None)

    def for_person(self, user_id: str, email: str | None, workspaces: list[str]) -> list[Budget]:
        """What /api/me shows: the limits (only those set) that this person's jobs count against."""
        overrides = self.store.budget_overrides()
        scopes = [f"person:{user_id}", *(f"company:{w.lower()}" for w in workspaces), "group"]
        out = []
        for scope in scopes:
            limit, _ = self.limit(scope, email, overrides)
            if limit > 0:
                out.append(self.budget(scope, email=email, viewer_id=user_id, overrides=overrides))
        return out


def parse_scope(scope: str) -> tuple[str, str]:
    kind, _, key = scope.partition(":")
    if kind == "group" and not key:
        return kind, ""
    if kind in ("company", "person") and key:
        return kind, key
    raise ValueError(f"Unknown budget scope {scope!r}: use group, company:<id> or person:<user id>")
