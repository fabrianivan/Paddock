"""Connecting a person's own Atlassian and GitHub accounts (OAuth), and refreshing their tokens.

Atlassian: an OAuth 2.0 (3LO) app. One consent covers every Jira Cloud site the person can open;
`accessible-resources` lists them. Access tokens last about an hour; refresh tokens rotate
(each refresh returns a new one and retires the old) and expire after 90 days unused.

GitHub: a GitHub App's user-to-server tokens. They act as the person, limited to repos where
the App is installed AND the person has access. Access tokens last 8 hours, refresh tokens
6 months.
"""

from __future__ import annotations

import time
from dataclasses import dataclass, field
from typing import Any
from urllib.parse import urlencode

import httpx

from ..config import AtlassianAppConfig, GitHubAppConfig

ATLASSIAN_AUTHORIZE = "https://auth.atlassian.com/authorize"
ATLASSIAN_TOKEN = "https://auth.atlassian.com/oauth/token"
ATLASSIAN_API = "https://api.atlassian.com"
ATLASSIAN_SCOPES = "read:jira-work write:jira-work read:jira-user read:me offline_access"


class ConnectError(Exception):
    """Connecting failed; the message is safe to show the person."""


class RefreshRejected(Exception):
    """The provider no longer accepts the refresh token: the person must reconnect."""


@dataclass
class TokenSet:
    access_token: str
    refresh_token: str | None = None
    expires_at: float | None = None
    refresh_expires_at: float | None = None
    scopes: str = ""


@dataclass
class Connected:
    provider: str
    host: str
    external_id: str
    login: str
    name: str
    tokens: TokenSet
    sites: list[dict[str, Any]] | None = field(default=None)


def _tokens(data: dict[str, Any], now: float | None = None) -> TokenSet:
    now = now or time.time()
    return TokenSet(
        access_token=data["access_token"],
        refresh_token=data.get("refresh_token") or None,
        expires_at=now + float(data["expires_in"]) if data.get("expires_in") else None,
        refresh_expires_at=now + float(data["refresh_token_expires_in"]) if data.get("refresh_token_expires_in") else None,
        scopes=str(data.get("scope", "")),
    )


def normalize_site(url: str) -> str:
    return url.strip().rstrip("/").lower()


class AtlassianConnector:
    provider = "atlassian"
    host = "atlassian.com"
    label = "Atlassian"

    def __init__(self, cfg: AtlassianAppConfig, redirect_uri: str, http: httpx.AsyncClient):
        self.cfg, self.redirect_uri, self.http = cfg, redirect_uri, http

    def authorize_url(self, state: str) -> str:
        return ATLASSIAN_AUTHORIZE + "?" + urlencode({
            "audience": "api.atlassian.com",
            "client_id": self.cfg.client_id,
            "scope": ATLASSIAN_SCOPES,
            "redirect_uri": self.redirect_uri,
            "state": state,
            "response_type": "code",
            "prompt": "consent",
        })

    async def _token(self, body: dict[str, Any]) -> dict[str, Any]:
        r = await self.http.post(ATLASSIAN_TOKEN, json={"client_id": self.cfg.client_id, "client_secret": self.cfg.client_secret, **body})
        if r.status_code >= 400:
            if body.get("grant_type") == "refresh_token" and r.status_code in (400, 401, 403):
                raise RefreshRejected(r.text[:200])
            raise ConnectError(f"Atlassian refused the connection ({r.status_code}).")
        return r.json()

    async def exchange(self, code: str) -> Connected:
        tokens = _tokens(await self._token({"grant_type": "authorization_code", "code": code, "redirect_uri": self.redirect_uri}))
        auth = {"Authorization": f"Bearer {tokens.access_token}", "Accept": "application/json"}
        me = await self.http.get(f"{ATLASSIAN_API}/me", headers=auth)
        if me.status_code != 200:
            raise ConnectError(f"Couldn't read your Atlassian profile ({me.status_code}).")
        profile = me.json()
        return Connected(
            provider=self.provider, host=self.host, external_id=profile["account_id"],
            login=profile.get("email", ""), name=profile.get("name", ""), tokens=tokens,
            sites=await self.sites(tokens.access_token),
        )

    async def sites(self, access_token: str) -> list[dict[str, Any]]:
        """The Jira Cloud sites this person granted access to (cloudId + URL)."""
        r = await self.http.get(f"{ATLASSIAN_API}/oauth/token/accessible-resources",
                                headers={"Authorization": f"Bearer {access_token}", "Accept": "application/json"})
        if r.status_code != 200:
            raise ConnectError(f"Couldn't list your Atlassian sites ({r.status_code}).")
        return [{"id": s["id"], "url": normalize_site(s["url"]), "name": s.get("name", "")} for s in r.json()]

    async def refresh(self, refresh_token: str) -> TokenSet:
        return _tokens(await self._token({"grant_type": "refresh_token", "refresh_token": refresh_token}))


class GitHubConnector:
    provider = "github"
    label = "GitHub"

    def __init__(self, cfg: GitHubAppConfig, redirect_uri: str, http: httpx.AsyncClient):
        self.cfg, self.redirect_uri, self.http = cfg, redirect_uri, http
        self.host = cfg.host

    @property
    def install_url(self) -> str | None:
        return f"{self.cfg.web_url}/apps/{self.cfg.slug}/installations/new" if self.cfg.slug else None

    def authorize_url(self, state: str) -> str:
        return f"{self.cfg.web_url}/login/oauth/authorize?" + urlencode({
            "client_id": self.cfg.client_id, "redirect_uri": self.redirect_uri, "state": state,
        })

    async def _token(self, body: dict[str, Any]) -> dict[str, Any]:
        r = await self.http.post(f"{self.cfg.web_url}/login/oauth/access_token", headers={"Accept": "application/json"},
                                 data={"client_id": self.cfg.client_id, "client_secret": self.cfg.client_secret, **body})
        data = r.json() if r.content else {}
        if r.status_code >= 400 or "error" in data:  # GitHub reports OAuth errors with HTTP 200
            if body.get("grant_type") == "refresh_token":
                raise RefreshRejected(str(data.get("error", r.status_code)))
            raise ConnectError(f"GitHub refused the connection ({data.get('error_description') or data.get('error') or r.status_code}).")
        return data

    async def exchange(self, code: str) -> Connected:
        tokens = _tokens(await self._token({"code": code, "redirect_uri": self.redirect_uri}))
        r = await self.http.get(f"{self.cfg.api_url}/user", headers={
            "Authorization": f"Bearer {tokens.access_token}", "Accept": "application/vnd.github+json"})
        if r.status_code != 200:
            raise ConnectError(f"Couldn't read your GitHub profile ({r.status_code}).")
        user = r.json()
        return Connected(provider=self.provider, host=self.host, external_id=str(user["id"]),
                         login=user["login"], name=user.get("name") or user["login"], tokens=tokens)

    async def refresh(self, refresh_token: str) -> TokenSet:
        return _tokens(await self._token({"grant_type": "refresh_token", "refresh_token": refresh_token}))


Connector = AtlassianConnector | GitHubConnector
