"""Sign in with the group's identity provider (OpenID Connect authorization-code flow + PKCE).

Works with any OIDC provider that publishes discovery metadata: Google Workspace
(`https://accounts.google.com`), Microsoft Entra (`https://login.microsoftonline.com/<tenant>/v2.0`),
Okta, Keycloak, …

The ID token comes straight from the provider's token endpoint over TLS, which OIDC Core
§3.1.3.7 accepts in place of checking its signature. We still validate everything that ties it
to this login: issuer, audience, expiry, and the nonce we generated.
"""

from __future__ import annotations

import base64
import hashlib
import hmac
import json
import secrets
import time
from dataclasses import asdict, dataclass
from typing import Any
from urllib.parse import urlencode

import httpx

from ..config import OIDCConfig

CLOCK_SKEW = 120  # seconds of clock difference we tolerate


class OIDCError(Exception):
    """Sign-in failed. The message is safe to show the person signing in."""


@dataclass
class LoginState:
    state: str
    nonce: str
    verifier: str
    next: str
    created: float


@dataclass
class Identity:
    issuer: str
    subject: str
    email: str
    name: str


# ---- signed, short-lived cookie for the login round-trip ------------------------------------


def _b64(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def _unb64(text: str) -> bytes:
    return base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))


def sign(data: dict[str, Any], key: str) -> str:
    payload = _b64(json.dumps(data, separators=(",", ":")).encode())
    mac = hmac.new(key.encode(), payload.encode(), hashlib.sha256).digest()
    return f"{payload}.{_b64(mac)}"


def unsign(value: str | None, key: str, max_age: float) -> dict[str, Any] | None:
    if not value or "." not in value:
        return None
    payload, mac = value.rsplit(".", 1)
    expected = _b64(hmac.new(key.encode(), payload.encode(), hashlib.sha256).digest())
    if not hmac.compare_digest(mac, expected):
        return None
    try:
        data = json.loads(_unb64(payload))
    except ValueError:
        return None
    if time.time() - float(data.get("created", 0)) > max_age:
        return None
    return data


def safe_next(path: str | None) -> str:
    """Only same-site relative paths, so the login can't be used as an open redirect."""
    if not path or not path.startswith("/") or path.startswith("//") or "\\" in path:
        return "/"
    return path


# ---- the provider ---------------------------------------------------------------------------


class OIDCClient:
    def __init__(self, cfg: OIDCConfig, redirect_uri: str, transport: httpx.AsyncBaseTransport | None = None):
        self.cfg = cfg
        self.redirect_uri = redirect_uri
        self.http = httpx.AsyncClient(timeout=15, transport=transport)
        self._meta: dict[str, Any] | None = None
        self._meta_at = 0.0

    async def aclose(self) -> None:
        await self.http.aclose()

    async def metadata(self) -> dict[str, Any]:
        if self._meta is None or time.time() - self._meta_at > 3600:
            url = self.cfg.issuer.rstrip("/") + "/.well-known/openid-configuration"
            r = await self.http.get(url)
            if r.status_code != 200:
                raise OIDCError(f"Couldn't reach the sign-in provider ({r.status_code}).")
            meta = r.json()
            if meta.get("issuer", "").rstrip("/") != self.cfg.issuer.rstrip("/"):
                raise OIDCError("The sign-in provider's issuer doesn't match the configuration.")
            self._meta, self._meta_at = meta, time.time()
        return self._meta

    async def start(self, next_path: str | None) -> tuple[str, LoginState]:
        """The provider URL to send the browser to, plus the state to remember in a cookie."""
        meta = await self.metadata()
        login = LoginState(
            state=secrets.token_urlsafe(24),
            nonce=secrets.token_urlsafe(24),
            verifier=secrets.token_urlsafe(48),
            next=safe_next(next_path),
            created=time.time(),
        )
        challenge = _b64(hashlib.sha256(login.verifier.encode()).digest())
        params = {
            "response_type": "code",
            "client_id": self.cfg.client_id,
            "redirect_uri": self.redirect_uri,
            "scope": self.cfg.scopes,
            "state": login.state,
            "nonce": login.nonce,
            "code_challenge": challenge,
            "code_challenge_method": "S256",
            "prompt": "select_account",
        }
        return f"{meta['authorization_endpoint']}?{urlencode(params)}", login

    async def finish(self, code: str, returned_state: str, login: LoginState) -> Identity:
        if not hmac.compare_digest(returned_state, login.state):
            raise OIDCError("This sign-in link doesn't match your browser session. Please try again.")
        meta = await self.metadata()
        r = await self.http.post(
            meta["token_endpoint"],
            data={
                "grant_type": "authorization_code",
                "code": code,
                "redirect_uri": self.redirect_uri,
                "client_id": self.cfg.client_id,
                "client_secret": self.cfg.client_secret,
                "code_verifier": login.verifier,
            },
            headers={"Accept": "application/json"},
        )
        if r.status_code != 200:
            raise OIDCError(f"The sign-in provider refused the login ({r.status_code}).")
        tokens = r.json()
        claims = self._claims(tokens.get("id_token", ""), meta, login)
        email = claims.get("email") or claims.get("preferred_username") or ""
        if not email and meta.get("userinfo_endpoint") and tokens.get("access_token"):
            info = await self.http.get(meta["userinfo_endpoint"], headers={"Authorization": f"Bearer {tokens['access_token']}"})
            if info.status_code == 200 and info.json().get("sub") == claims["sub"]:
                claims |= {k: v for k, v in info.json().items() if k in ("email", "email_verified", "name")}
                email = claims.get("email", "")
        if "@" not in email:
            raise OIDCError("Your account didn't share an email address with alchemica.")
        if claims.get("email_verified") is False:
            raise OIDCError("Your email address isn't verified with the sign-in provider.")
        return Identity(issuer=claims["iss"], subject=str(claims["sub"]), email=email.lower(), name=claims.get("name") or email)

    def _claims(self, id_token: str, meta: dict[str, Any], login: LoginState) -> dict[str, Any]:
        parts = id_token.split(".")
        if len(parts) != 3:
            raise OIDCError("The sign-in provider didn't return an ID token.")
        try:
            claims = json.loads(_unb64(parts[1]))
        except ValueError as e:
            raise OIDCError("The sign-in provider returned an unreadable ID token.") from e
        now = time.time()
        aud = claims.get("aud")
        audiences = aud if isinstance(aud, list) else [aud]
        problems = [
            claims.get("iss", "").rstrip("/") != meta["issuer"].rstrip("/") and "issuer",
            self.cfg.client_id not in audiences and "audience",
            len(audiences) > 1 and claims.get("azp") != self.cfg.client_id and "authorized party",
            float(claims.get("exp", 0)) < now - CLOCK_SKEW and "expired",
            float(claims.get("iat", now)) > now + CLOCK_SKEW and "issued in the future",
            not hmac.compare_digest(str(claims.get("nonce", "")), login.nonce) and "nonce",
            not claims.get("sub") and "subject",
        ]
        bad = [p for p in problems if p]
        if bad:
            raise OIDCError(f"The sign-in response failed validation ({', '.join(bad)}). Please try again.")
        return claims


def login_cookie(login: LoginState, key: str) -> str:
    return sign(asdict(login), key)


def read_login_cookie(value: str | None, key: str, max_age: float = 600) -> LoginState | None:
    data = unsign(value, key, max_age)
    if not data:
        return None
    try:
        return LoginState(**data)
    except TypeError:
        return None
