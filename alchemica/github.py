"""GitHub REST client: your issues, PRs, review requests, CI checks, and PR creation."""

from __future__ import annotations

import asyncio
from typing import Any

import httpx

from .config import Workspace
from .credentials import EnvCredentials, ProviderAuth, TokenProvider
from .db import LOCAL_USER_ID
from .models import Comment, WorkItem


class GitHubError(RuntimeError):
    pass


class GitHubClient:
    """Client for one workspace's GitHub org."""

    def __init__(self, ws: Workspace, token: TokenProvider | None = None, transport: httpx.AsyncBaseTransport | None = None):
        self.ws = ws
        provider = token or EnvCredentials().github(LOCAL_USER_ID, ws)
        if provider is None:
            raise ValueError(f"No GitHub credentials for {ws.name}")
        self.http = httpx.AsyncClient(
            base_url=ws.github_api_url,
            auth=ProviderAuth(provider),
            headers={"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"},
            timeout=30,
            transport=transport,
        )
        self._login: str | None = None

    async def aclose(self) -> None:
        await self.http.aclose()

    async def _req(self, method: str, path: str, **kw: Any) -> Any:
        r = await self.http.request(method, path, **kw)
        if r.status_code >= 400:
            raise GitHubError(f"GitHub ({self.ws.name}) {method} {path} -> {r.status_code}: {r.text[:300]}")
        return r.json() if r.content else None

    # ---- identity ------------------------------------------------------------------------
    async def viewer(self) -> dict[str, Any]:
        u = await self._req("GET", "/user")
        self._login = u["login"]
        return {"login": u["login"], "name": u.get("name")}

    async def login(self) -> str:
        if not self._login:
            await self.viewer()
        assert self._login
        return self._login

    # ---- lists for the dashboard ---------------------------------------------------------
    async def _search(self, q: str, limit: int = 30) -> list[dict[str, Any]]:
        if self.ws.org:
            q += f" org:{self.ws.org}"
        data = await self._req("GET", "/search/issues", params={"q": q, "per_page": limit, "sort": "updated"})
        return data.get("items", [])

    async def assigned_issues(self) -> list[WorkItem]:
        me = await self.login()
        items = await self._search(f"is:issue is:open assignee:{me}")
        return [self._issue_to_item(i) for i in items]

    async def my_prs(self, with_checks: bool = True) -> list[dict[str, Any]]:
        me = await self.login()
        items = await self._search(f"is:pr is:open author:{me}")
        prs = [self._pr_summary(i) for i in items]
        if with_checks:
            await asyncio.gather(*(self._attach_checks(p) for p in prs[:15]), return_exceptions=True)
        return prs

    async def review_requests(self) -> list[dict[str, Any]]:
        me = await self.login()
        items = await self._search(f"is:pr is:open review-requested:{me}")
        return [self._pr_summary(i) for i in items]

    # ---- single items --------------------------------------------------------------------
    async def get_issue(self, repo: str, number: int) -> WorkItem:
        issue = await self._req("GET", f"/repos/{repo}/issues/{number}")
        comments = await self._req("GET", f"/repos/{repo}/issues/{number}/comments", params={"per_page": 30})
        item = self._issue_to_item(issue)
        item.comments = [
            Comment(author=(c.get("user") or {}).get("login", "?"), body=c.get("body") or "", created=c.get("created_at", ""))
            for c in comments[-15:]
        ]
        return item

    async def default_branch(self, repo: str) -> str:
        data = await self._req("GET", f"/repos/{repo}")
        return data.get("default_branch") or self.ws.default_base_branch

    async def find_open_pr(self, repo: str, branch: str) -> dict[str, Any] | None:
        owner = repo.split("/")[0]
        prs = await self._req("GET", f"/repos/{repo}/pulls", params={"head": f"{owner}:{branch}", "state": "open"})
        return prs[0] if prs else None

    async def create_pr(self, repo: str, head: str, base: str, title: str, body: str, draft: bool) -> dict[str, Any]:
        return await self._req(
            "POST", f"/repos/{repo}/pulls", json={"title": title, "head": head, "base": base, "body": body, "draft": draft}
        )

    async def comment(self, repo: str, number: int, body: str) -> None:
        await self._req("POST", f"/repos/{repo}/issues/{number}/comments", json={"body": body})

    async def checks(self, repo: str, ref: str) -> dict[str, Any]:
        """Summarize CI for a commit/branch: {state: success|failure|pending|none, total, failed:[names]}."""
        data = await self._req("GET", f"/repos/{repo}/commits/{ref}/check-runs", params={"per_page": 100})
        runs = data.get("check_runs", [])
        if not runs:
            return {"state": "none", "total": 0, "failed": [], "pending": 0}
        failed = [r["name"] for r in runs if r.get("conclusion") in ("failure", "timed_out", "cancelled", "action_required")]
        pending = sum(1 for r in runs if r.get("status") != "completed")
        state = "failure" if failed else "pending" if pending else "success"
        return {"state": state, "total": len(runs), "failed": failed, "pending": pending}

    # ---- mapping -------------------------------------------------------------------------
    @staticmethod
    def _repo_from_url(api_url: str) -> str:
        # https://api.github.com/repos/{owner}/{repo}
        parts = api_url.rstrip("/").split("/")
        return f"{parts[-2]}/{parts[-1]}"

    def _issue_to_item(self, i: dict[str, Any]) -> WorkItem:
        repo = self._repo_from_url(i["repository_url"])
        return WorkItem(
            source="github",
            key=f"{repo}#{i['number']}",
            title=i.get("title") or "",
            url=i.get("html_url", ""),
            status=i.get("state", ""),
            description=i.get("body") or "",
            labels=[lbl["name"] for lbl in i.get("labels", []) if isinstance(lbl, dict)],
            project=repo,
            repo_hint=repo,
            updated=i.get("updated_at", ""),
            workspace=self.ws.id,
        )

    def _pr_summary(self, i: dict[str, Any]) -> dict[str, Any]:
        return {
            "repo": self._repo_from_url(i["repository_url"]),
            "number": i["number"],
            "title": i.get("title"),
            "url": i.get("html_url"),
            "draft": i.get("draft", False),
            "author": (i.get("user") or {}).get("login"),
            "updated": i.get("updated_at"),
            "comments": i.get("comments", 0),
            "workspace": self.ws.id,
        }

    async def _attach_checks(self, pr: dict[str, Any]) -> None:
        detail = await self._req("GET", f"/repos/{pr['repo']}/pulls/{pr['number']}")
        pr["branch"] = detail["head"]["ref"]
        pr["checks"] = await self.checks(pr["repo"], detail["head"]["sha"])
