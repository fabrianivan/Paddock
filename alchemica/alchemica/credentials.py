"""Where Jira and GitHub tokens come from, per user and per company.

Clients never read tokens directly. They ask a TokenProvider for one on every request, so a
provider can refresh expiring OAuth tokens. Personal mode uses EnvCredentials (the tokens in
.env / alchemica.toml). The group server will plug in per-user OAuth tokens behind the same
`Credentials` protocol.
"""

from __future__ import annotations

import base64
from collections.abc import AsyncGenerator, Awaitable, Callable
from dataclasses import dataclass
from typing import TYPE_CHECKING, Protocol

import httpx

if TYPE_CHECKING:
    from .config import Workspace

TokenProvider = Callable[[bool], Awaitable[str]]  # argument: force_refresh


def static_token(token: str) -> TokenProvider:
    async def provide(force_refresh: bool = False) -> str:
        return token

    return provide


@dataclass(frozen=True)
class JiraAuth:
    token: TokenProvider
    email: str | None = None  # set: Basic auth with an API token; unset: Bearer (OAuth or a Data Center PAT)
    cloud_id: str | None = None  # set: call Jira Cloud through api.atlassian.com/ex/jira/<cloud_id>


class Credentials(Protocol):
    def jira(self, user_id: str, ws: "Workspace") -> JiraAuth | None: ...

    def github(self, user_id: str, ws: "Workspace") -> TokenProvider | None: ...


class EnvCredentials:
    """Personal mode: everyone uses the company tokens configured in .env / alchemica.toml."""

    def jira(self, user_id: str, ws: "Workspace") -> JiraAuth | None:
        if not ws.jira_enabled:
            return None
        return JiraAuth(static_token(ws.jira_token), email=ws.jira_email or None, cloud_id=ws.jira_cloud_id or None)

    def github(self, user_id: str, ws: "Workspace") -> TokenProvider | None:
        return static_token(ws.github_token) if ws.github_enabled else None


class NoCredentials:
    """Group mode before people connect their own accounts: nobody borrows the company tokens."""

    def jira(self, user_id: str, ws: "Workspace") -> JiraAuth | None:
        return None

    def github(self, user_id: str, ws: "Workspace") -> TokenProvider | None:
        return None


class ProviderAuth(httpx.Auth):
    """httpx auth that asks the provider for a token per request, and on a 401 refreshes once."""

    def __init__(self, provider: TokenProvider, email: str | None = None):
        self.provider = provider
        self.email = email

    def _apply(self, request: httpx.Request, token: str) -> None:
        if self.email:
            basic = base64.b64encode(f"{self.email}:{token}".encode()).decode()
            request.headers["Authorization"] = f"Basic {basic}"
        else:
            request.headers["Authorization"] = f"Bearer {token}"

    async def async_auth_flow(self, request: httpx.Request) -> AsyncGenerator[httpx.Request, httpx.Response]:
        token = await self.provider(False)
        self._apply(request, token)
        response = yield request
        if response.status_code == 401:
            fresh = await self.provider(True)
            if fresh != token:  # a static token can't get better by retrying
                self._apply(request, fresh)
                yield request

    def sync_auth_flow(self, request: httpx.Request):  # type: ignore[override]
        raise RuntimeError("alchemica clients are async-only")
