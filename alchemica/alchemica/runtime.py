"""Wiring shared by the web server and workers: whose credentials a job's clients use.

Personal mode: everyone uses the company tokens from .env / alchemica.toml.
Group mode: everyone uses their own connected Atlassian / GitHub accounts (encrypted, refreshed).
"""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any

import httpx

from .auth.connect import AtlassianConnector, Connector, GitHubConnector
from .auth.crypto import Cipher
from .auth.tokens import DbCredentials, TokenService
from .config import Settings
from .connections import ConnectionFactory
from .credentials import NoCredentials
from .store import Store


@dataclass
class Runtime:
    factory: ConnectionFactory
    connectors: dict[str, Connector] = field(default_factory=dict)
    tokens: TokenService | None = None
    oauth_http: httpx.AsyncClient | None = None

    async def aclose(self) -> None:
        await self.factory.aclose()
        if self.oauth_http:
            await self.oauth_http.aclose()


def build_runtime(
    s: Settings,
    store: Store,
    oauth_transport: httpx.AsyncBaseTransport | None = None,
    jira_transport: Any = None,
    gh_transport: Any = None,
) -> Runtime:
    if not s.group.enabled:
        return Runtime(ConnectionFactory(s, jira_transport=jira_transport, gh_transport=gh_transport))
    oauth_http = httpx.AsyncClient(timeout=20, transport=oauth_transport)
    connectors: dict[str, Connector] = {}
    if s.group.atlassian.configured:
        connectors["atlassian"] = AtlassianConnector(s.group.atlassian, s.group.public_url + "/connect/atlassian/callback", oauth_http)
    if s.group.github.configured:
        connectors["github"] = GitHubConnector(s.group.github, s.group.public_url + "/connect/github/callback", oauth_http)
    tokens = TokenService(store, Cipher(s.group.encryption_keys), connectors) if connectors and s.group.encryption_keys else None
    credentials = DbCredentials(s, store, tokens) if tokens else NoCredentials()
    factory = ConnectionFactory(s, credentials, jira_transport=jira_transport, gh_transport=gh_transport)
    return Runtime(factory, connectors, tokens, oauth_http)


def settings_problems(s: Settings, role: str = "all") -> list[str]:
    """Everything that must be fixed before a group-mode web server ("web") or worker ("worker") may start."""
    problems = list(s.group.problems(role)) if s.group.enabled else []
    if s.group.enabled and s.sandbox.mode != "docker":
        problems.append('[sandbox] mode = "docker": on a shared server every job runs in its own locked-down container')
    if s.group.enabled and s.sandbox.mode == "docker" and s.sandbox.network != "per-job":
        problems.append('[sandbox] network = "per-job": on a shared server each job needs its own network, '
                        'or one person\'s job could reach another\'s containers')
    if s.group.enabled and s.group.encryption_keys:
        from .auth.crypto import CipherError

        try:
            Cipher(s.group.encryption_keys)
        except CipherError as e:
            problems.append(str(e))
    return problems
