"""The person behind a request, and the access rules for jobs.

- Everyone sees and acts on their own jobs.
- A company (workspace) admin also sees every job in that company and can cancel them.
- A group admin sees and can act on everything.

Personal mode runs as the built-in `local` user, a group admin of every company. Later phases
build Principals from SSO sessions and from the companies each person's accounts can reach.
"""

from __future__ import annotations

from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from types import MappingProxyType
from typing import TYPE_CHECKING, Any

from ..db import LOCAL_USER_ID

if TYPE_CHECKING:
    from ..config import Settings, Workspace

ROLES = ("member", "admin")


@dataclass(frozen=True)
class Principal:
    user_id: str
    email: str | None = None
    name: str = ""
    is_group_admin: bool = False
    memberships: Mapping[str, str] = field(default_factory=dict)  # workspace id -> "member" | "admin"

    def __post_init__(self) -> None:
        bad = {r for r in self.memberships.values() if r not in ROLES}
        if bad:
            raise ValueError(f"Unknown role(s): {bad}")
        object.__setattr__(self, "memberships", MappingProxyType({k.lower(): v for k, v in self.memberships.items()}))

    # ---- companies -----------------------------------------------------------------------
    def member_of(self, workspace: str) -> bool:
        return self.is_group_admin or workspace.lower() in self.memberships

    def admin_of(self, workspace: str) -> bool:
        return self.is_group_admin or self.memberships.get(workspace.lower()) == "admin"

    def admin_workspaces(self) -> list[str]:
        return [ws for ws, role in self.memberships.items() if role == "admin"]

    def visible_workspaces(self, settings: "Settings") -> list["Workspace"]:
        return [ws for ws in settings.workspaces if self.member_of(ws.id)]

    # ---- jobs ----------------------------------------------------------------------------
    def owns(self, job: Mapping[str, Any]) -> bool:
        return job.get("owner_id", LOCAL_USER_ID) == self.user_id

    def can_see(self, job: Mapping[str, Any]) -> bool:
        return self.owns(job) or self.admin_of(job.get("workspace") or "")

    def can_act(self, job: Mapping[str, Any]) -> bool:
        """Approve, retry, follow up, run steps: things that push or spend as the owner."""
        return self.owns(job) or self.is_group_admin

    def can_cancel(self, job: Mapping[str, Any]) -> bool:
        return self.can_act(job) or self.admin_of(job.get("workspace") or "")

    def describe(self) -> dict[str, Any]:
        return {"id": self.user_id, "email": self.email, "name": self.name, "is_group_admin": self.is_group_admin,
                "memberships": dict(self.memberships)}


def principal_for_user(settings: "Settings", user: Mapping[str, Any], accounts: Iterable[Mapping[str, Any]] = ()) -> Principal:
    """A signed-in person.

    - Group admin if listed in [group] admins.
    - Company roles from each workspace's email_domains / admins / members, and
    - member of every company whose Jira site their connected Atlassian account can open.
    """
    from .tokens import site_for  # local import: tokens imports this package

    email = (user.get("email") or "").lower()
    sites = [s for a in accounts if a.get("provider") == "atlassian" for s in (a.get("sites") or [])]
    memberships: dict[str, str] = {}
    for ws in settings.workspaces:
        role = ws.role_for(email) if email else None
        if role is None and site_for(ws, sites) is not None:
            role = "member"
        if role:
            memberships[ws.id] = role
    return Principal(
        user_id=user["id"],
        email=email or None,
        name=user.get("name") or email,
        is_group_admin=bool(email) and email in settings.group.admins,
        memberships=memberships,
    )


def local_principal(settings: "Settings") -> Principal:
    """Personal mode: you, admin of every configured company."""
    return Principal(
        user_id=LOCAL_USER_ID,
        name="You",
        is_group_admin=True,
        memberships={ws.id: "admin" for ws in settings.workspaces},
    )
