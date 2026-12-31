"""Jira REST client (Cloud v3 by default; set api_version = 2 for Server / Data Center)."""

from __future__ import annotations

from typing import Any

import httpx

from .adf import adf_to_text, text_to_adf
from .config import Workspace
from .credentials import EnvCredentials, JiraAuth, ProviderAuth
from .db import LOCAL_USER_ID
from .models import Comment, WorkItem

FIELDS = [
    "summary",
    "status",
    "issuetype",
    "priority",
    "project",
    "labels",
    "components",
    "assignee",
    "updated",
    "description",
]


class JiraError(RuntimeError):
    pass


class JiraClient:
    """Client for one Jira site (one workspace)."""

    def __init__(self, ws: Workspace, auth: JiraAuth | None = None, transport: httpx.AsyncBaseTransport | None = None):
        self.ws = ws
        self.v = ws.jira_api_version
        self.auth = auth or EnvCredentials().jira(LOCAL_USER_ID, ws)
        if self.auth is None:
            raise ValueError(f"No Jira credentials for {ws.name}")
        base = f"https://api.atlassian.com/ex/jira/{self.auth.cloud_id}" if self.auth.cloud_id else ws.jira_base_url
        self.http = httpx.AsyncClient(
            base_url=base,
            auth=ProviderAuth(self.auth.token, self.auth.email),
            headers={"Accept": "application/json"},
            timeout=30,
            transport=transport,
        )

    async def aclose(self) -> None:
        await self.http.aclose()

    async def _req(self, method: str, path: str, **kw: Any) -> Any:
        r = await self.http.request(method, f"/rest/api/{self.v}{path}", **kw)
        if r.status_code >= 400:
            raise JiraError(f"Jira ({self.ws.name}) {method} {path} -> {r.status_code}: {r.text[:300]}")
        return r.json() if r.content else None

    # ---- reads ---------------------------------------------------------------------------
    async def myself(self) -> dict[str, Any]:
        me = await self._req("GET", "/myself")
        return {"name": me.get("displayName"), "account_id": me.get("accountId") or me.get("name")}

    async def search(self, jql: str | None = None, limit: int = 50) -> list[WorkItem]:
        jql = jql or self.ws.jira_jql
        if self.v >= 3:
            data = await self._req("POST", "/search/jql", json={"jql": jql, "fields": FIELDS, "maxResults": limit})
        else:
            data = await self._req("POST", "/search", json={"jql": jql, "fields": FIELDS, "maxResults": limit})
        return [self._to_item(i) for i in data.get("issues", [])]

    async def get_issue(self, key: str) -> WorkItem:
        data = await self._req("GET", f"/issue/{key}", params={"fields": ",".join(FIELDS + ["comment"])})
        return self._to_item(data, with_comments=True)

    # ---- writes --------------------------------------------------------------------------
    async def add_comment(self, key: str, text: str) -> None:
        body: Any = text_to_adf(text) if self.v >= 3 else text
        await self._req("POST", f"/issue/{key}/comment", json={"body": body})

    async def transition(self, key: str, to_status: str) -> bool:
        """Move the ticket to a status by name. Returns False if no such transition is available."""
        data = await self._req("GET", f"/issue/{key}/transitions")
        for t in data.get("transitions", []):
            names = {t.get("name", "").lower(), ((t.get("to") or {}).get("name") or "").lower()}
            if to_status.lower() in names:
                await self._req("POST", f"/issue/{key}/transitions", json={"transition": {"id": t["id"]}})
                return True
        return False

    # ---- mapping -------------------------------------------------------------------------
    def _to_item(self, issue: dict[str, Any], with_comments: bool = False) -> WorkItem:
        f = issue.get("fields") or {}
        comments: list[Comment] = []
        if with_comments:
            for c in (f.get("comment") or {}).get("comments", [])[-15:]:
                comments.append(
                    Comment(
                        author=(c.get("author") or {}).get("displayName", "?"),
                        body=adf_to_text(c.get("body")),
                        created=c.get("created", ""),
                    )
                )
        return WorkItem(
            source="jira",
            key=issue["key"],
            title=f.get("summary") or "",
            url=f"{self.ws.jira_base_url}/browse/{issue['key']}",
            status=(f.get("status") or {}).get("name", ""),
            description=adf_to_text(f.get("description")),
            issue_type=(f.get("issuetype") or {}).get("name", ""),
            priority=(f.get("priority") or {}).get("name", ""),
            project=(f.get("project") or {}).get("key", ""),
            labels=list(f.get("labels") or []),
            components=[c.get("name", "") for c in f.get("components") or []],
            comments=comments,
            updated=f.get("updated", ""),
            workspace=self.ws.id,
        )
