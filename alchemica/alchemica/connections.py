"""Jira and GitHub clients for one user, one per company (workspace) they have credentials for."""

from __future__ import annotations

from collections.abc import Callable

import httpx

from .config import Settings, Workspace
from .credentials import Credentials, EnvCredentials, TokenProvider
from .db import LOCAL_USER_ID
from .github import GitHubClient
from .jira import JiraClient

TransportFor = Callable[[Workspace], httpx.AsyncBaseTransport | None]


class Connections:
    """One user's clients. Only companies with credentials for this user get a client."""

    def __init__(
        self,
        settings: Settings,
        user_id: str = LOCAL_USER_ID,
        credentials: Credentials | None = None,
        jira_transport: TransportFor | None = None,
        gh_transport: TransportFor | None = None,
    ):
        self.s = settings
        self.user_id = user_id
        self.credentials = credentials or EnvCredentials()
        self.jira: dict[str, JiraClient] = {}
        self.gh: dict[str, GitHubClient] = {}
        self._gh_tokens: dict[str, TokenProvider] = {}
        for ws in settings.workspaces:
            jira_auth = self.credentials.jira(user_id, ws)
            if jira_auth:
                self.jira[ws.id] = JiraClient(ws, auth=jira_auth, transport=jira_transport(ws) if jira_transport else None)
            gh_token = self.credentials.github(user_id, ws)
            if gh_token:
                self._gh_tokens[ws.id] = gh_token
                self.gh[ws.id] = GitHubClient(ws, token=gh_token, transport=gh_transport(ws) if gh_transport else None)

    async def github_token(self, ws: Workspace) -> str | None:
        """A current GitHub token for git clone/push in this company, or None (ssh / local mirrors)."""
        provider = self._gh_tokens.get(ws.id)
        return await provider(False) if provider else None

    async def aclose(self) -> None:
        for c in [*self.jira.values(), *self.gh.values()]:
            await c.aclose()


class ConnectionFactory:
    """Builds and caches each user's Connections."""

    def __init__(
        self,
        settings: Settings,
        credentials: Credentials | None = None,
        jira_transport: TransportFor | None = None,
        gh_transport: TransportFor | None = None,
    ):
        self.s = settings
        self.credentials = credentials or EnvCredentials()
        self._transports = (jira_transport, gh_transport)
        self._cache: dict[str, Connections] = {}

    def for_user(self, user_id: str) -> Connections:
        conn = self._cache.get(user_id)
        if conn is None:
            conn = Connections(self.s, user_id, self.credentials, *self._transports)
            self._cache[user_id] = conn
        return conn

    async def forget(self, user_id: str) -> None:
        """Drop a user's cached clients (after they connect or disconnect an account)."""
        conn = self._cache.pop(user_id, None)
        if conn is not None:
            await conn.aclose()

    async def aclose(self) -> None:
        for conn in self._cache.values():
            await conn.aclose()
        self._cache.clear()

    @classmethod
    def fixed(cls, conn: Connections) -> "ConnectionFactory":
        """Every user shares one set of connections (the CLI and simple setups)."""
        factory = cls(conn.s, conn.credentials)
        factory.for_user = lambda user_id: conn  # type: ignore[method-assign]

        async def aclose() -> None:
            await conn.aclose()

        async def forget(user_id: str) -> None:
            return None

        factory.aclose = aclose  # type: ignore[method-assign]
        factory.forget = forget  # type: ignore[method-assign]
        return factory
