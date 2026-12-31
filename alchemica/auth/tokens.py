"""People's own tokens: stored encrypted, refreshed on demand, used only on their behalf.

TokenService hands out current access tokens. When one is about to expire (or a provider just
answered 401), it refreshes it under a lock, so concurrent requests, and on Postgres concurrent
processes, never spend the same rotating refresh token twice. If the provider rejects the
refresh token, the account is marked "reconnect" and stops being used until the person
connects again.

DbCredentials plugs these tokens into the Credentials protocol the clients already use.
"""

from __future__ import annotations

import asyncio
import contextlib
import hashlib
import time
from collections import defaultdict
from collections.abc import Iterator
from typing import TYPE_CHECKING, Any

import sqlalchemy as sa

from ..credentials import JiraAuth, TokenProvider
from .connect import AtlassianConnector, Connected, Connector, GitHubConnector, RefreshRejected, normalize_site
from .crypto import Cipher

if TYPE_CHECKING:
    from ..config import Settings, Workspace
    from ..store import Store

EARLY = 60  # refresh this many seconds before expiry


class CredentialError(RuntimeError):
    """No usable token: the account is gone or needs reconnecting."""


class TokenService:
    def __init__(self, store: "Store", cipher: Cipher, connectors: dict[str, Connector]):
        self.store = store
        self.cipher = cipher
        self.connectors = connectors
        self._locks: dict[str, asyncio.Lock] = defaultdict(asyncio.Lock)
        self.refreshes = 0  # for observability and tests

    # ---- storing -------------------------------------------------------------------------
    def save(self, user_id: str, connected: Connected) -> dict[str, Any]:
        t = connected.tokens
        return self.store.upsert_account(
            user_id, connected.provider, connected.host,
            external_id=connected.external_id, login=connected.login, name=connected.name,
            access_token=self.cipher.encrypt(t.access_token),
            refresh_token=self.cipher.encrypt(t.refresh_token) if t.refresh_token else None,
            expires_at=t.expires_at, refresh_expires_at=t.refresh_expires_at, scopes=t.scopes,
            sites=connected.sites,
        )

    # ---- handing out tokens --------------------------------------------------------------
    def provider(self, account_id: str) -> TokenProvider:
        async def provide(force_refresh: bool = False) -> str:
            return await self.access_token(account_id, force_refresh)

        return provide

    async def access_token(self, account_id: str, force_refresh: bool = False) -> str:
        async with self._locks[account_id]:
            acct = self._usable(account_id)
            if not force_refresh and not self._expiring(acct):
                return self.cipher.decrypt(acct["access_token"])
            seen = acct["access_token"]
            with self._cross_process_lock(account_id):
                acct = self._usable(account_id)
                if acct["access_token"] != seen and not self._expiring(acct):
                    return self.cipher.decrypt(acct["access_token"])  # another process just refreshed it
                return await self._refresh(acct)

    def _usable(self, account_id: str) -> dict[str, Any]:
        acct = self.store.get_account_by_id(account_id)
        if acct is None:
            raise CredentialError("This account was disconnected.")
        if acct["status"] != "ok":
            raise CredentialError(f"Your {acct['provider'].title()} connection expired. Reconnect it in alchemica.")
        return acct

    @staticmethod
    def _expiring(acct: dict[str, Any]) -> bool:
        return acct["expires_at"] is not None and acct["expires_at"] < time.time() + EARLY

    async def _refresh(self, acct: dict[str, Any]) -> str:
        connector = self.connectors.get(acct["provider"])
        if connector is None or not acct["refresh_token"]:
            self.store.update_account(acct["id"], status="reconnect")
            raise CredentialError(f"Your {acct['provider'].title()} connection expired. Reconnect it in alchemica.")
        try:
            tokens = await connector.refresh(self.cipher.decrypt(acct["refresh_token"]))
        except RefreshRejected as e:
            self.store.update_account(acct["id"], status="reconnect")
            raise CredentialError(f"Your {acct['provider'].title()} connection expired. Reconnect it in alchemica.") from e
        self.refreshes += 1
        fields: dict[str, Any] = {
            "access_token": self.cipher.encrypt(tokens.access_token),
            "expires_at": tokens.expires_at,
            # rotating refresh tokens: always keep the newest; keep the old one only if none came back
            "refresh_token": self.cipher.encrypt(tokens.refresh_token) if tokens.refresh_token else acct["refresh_token"],
        }
        if tokens.refresh_expires_at:
            fields["refresh_expires_at"] = tokens.refresh_expires_at
        if isinstance(connector, AtlassianConnector):
            with contextlib.suppress(Exception):  # keep sites current; a hiccup here mustn't break the refresh
                fields["sites"] = await connector.sites(tokens.access_token)
        self.store.update_account(acct["id"], **fields)
        return tokens.access_token

    @contextlib.contextmanager
    def _cross_process_lock(self, account_id: str) -> Iterator[None]:
        """On Postgres, also serialize refreshes across processes (web + workers)."""
        if self.store.dialect != "postgresql":
            yield
            return
        key = int.from_bytes(hashlib.sha256(account_id.encode()).digest()[:8], "big", signed=True)
        with self.store.engine.connect() as conn:
            conn.execute(sa.text("SELECT pg_advisory_lock(:k)"), {"k": key})
            try:
                yield
            finally:
                conn.execute(sa.text("SELECT pg_advisory_unlock(:k)"), {"k": key})
                conn.commit()


def site_for(ws: "Workspace", sites: list[dict[str, Any]] | None) -> dict[str, Any] | None:
    """The person's Atlassian site that is this company's Jira, if they have access to it."""
    for site in sites or []:
        if (ws.jira_cloud_id and site["id"] == ws.jira_cloud_id) or (
            ws.jira_base_url and site["url"] == normalize_site(ws.jira_base_url)
        ):
            return site
    return None


class DbCredentials:
    """Each person's own connected accounts (group mode)."""

    def __init__(self, settings: "Settings", store: "Store", tokens: TokenService):
        self.s, self.store, self.tokens = settings, store, tokens

    def jira(self, user_id: str, ws: "Workspace") -> JiraAuth | None:
        acct = self.store.get_account(user_id, "atlassian", AtlassianConnector.host)
        if not acct or acct["status"] != "ok":
            return None
        site = site_for(ws, acct["sites"])
        if site is None:
            return None
        return JiraAuth(self.tokens.provider(acct["id"]), email=None, cloud_id=site["id"])

    def github(self, user_id: str, ws: "Workspace") -> TokenProvider | None:
        connector = self.tokens.connectors.get("github")
        if not isinstance(connector, GitHubConnector) or ws.github_web_url.split("://", 1)[-1].strip("/").lower() != connector.host:
            return None
        acct = self.store.get_account(user_id, "github", connector.host)
        if not acct or acct["status"] != "ok":
            return None
        return self.tokens.provider(acct["id"])
