"""Web Push: notifications to people's browsers and installed apps (phones and desktops).

Standards, implemented here with `cryptography` and `httpx` (no extra dependencies):
- RFC 8292 (VAPID): each request carries a short-lived ES256 JWT, so push services know it's us.
- RFC 8291 + RFC 8188 (aes128gcm): the message is encrypted for that one browser. The push service
  only ever sees ciphertext.

A subscription's endpoint URL comes from the browser, so it's untrusted: alchemica only ever posts
to the known push services (PUSH_HOSTS), over HTTPS, and never follows redirects.
"""

from __future__ import annotations

import base64
import json
import os
import time
from dataclasses import dataclass
from typing import Any
from urllib.parse import urlsplit

import httpx
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.hazmat.primitives.asymmetric.utils import decode_dss_signature
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

# Chrome/Edge/Android (FCM), Firefox (Mozilla), Safari and iOS (Apple), Edge on Windows (WNS)
PUSH_HOSTS = ["fcm.googleapis.com", "*.push.services.mozilla.com", "web.push.apple.com", "*.push.apple.com", "*.notify.windows.com"]
RECORD_SIZE = 4096
MAX_PAYLOAD = 3000  # push services take about 4 KB of ciphertext


def b64u(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def unb64u(text: str) -> bytes:
    return base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))


def host_allowed(url: str) -> bool:
    parts = urlsplit(url)
    host = (parts.hostname or "").lower().rstrip(".")
    if parts.scheme != "https" or not host or parts.username or parts.password:
        return False
    return any(host == p or (p.startswith("*.") and host.endswith(p[1:])) for p in PUSH_HOSTS)


# ---- keys -------------------------------------------------------------------------------------


@dataclass(frozen=True)
class Vapid:
    private: ec.EllipticCurvePrivateKey
    subject: str  # a URL (or mailto:) the push service can contact about this sender

    @classmethod
    def generate(cls, subject: str = "") -> "Vapid":
        return cls(ec.generate_private_key(ec.SECP256R1()), subject)

    @classmethod
    def from_env_value(cls, value: str, subject: str) -> "Vapid":
        """ALCHEMICA_VAPID_PRIVATE_KEY: the raw 32-byte key, base64url (what `alchemica keygen` prints)."""
        raw = unb64u(value.strip())
        if len(raw) != 32:
            raise ValueError("ALCHEMICA_VAPID_PRIVATE_KEY must be 32 bytes, base64url-encoded (run `alchemica keygen`)")
        return cls(ec.derive_private_key(int.from_bytes(raw, "big"), ec.SECP256R1()), subject)

    def private_value(self) -> str:
        return b64u(self.private.private_numbers().private_value.to_bytes(32, "big"))

    @property
    def public_key(self) -> str:
        """For the browser's PushManager.subscribe(applicationServerKey)."""
        return b64u(self.private.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.UncompressedPoint))

    def authorization(self, endpoint: str, now: float | None = None) -> str:
        parts = urlsplit(endpoint)
        claims = {"aud": f"{parts.scheme}://{parts.netloc}", "exp": int((now or time.time()) + 12 * 3600), "sub": self.subject or "https://alchemica.invalid"}
        header = b64u(json.dumps({"typ": "JWT", "alg": "ES256"}, separators=(",", ":")).encode())
        body = b64u(json.dumps(claims, separators=(",", ":")).encode())
        r, s = decode_dss_signature(self.private.sign(f"{header}.{body}".encode(), ec.ECDSA(hashes.SHA256())))
        signature = b64u(r.to_bytes(32, "big") + s.to_bytes(32, "big"))
        return f"vapid t={header}.{body}.{signature}, k={self.public_key}"


# ---- encryption (RFC 8291) ---------------------------------------------------------------------


def _hkdf(salt: bytes, ikm: bytes, info: bytes, length: int) -> bytes:
    return HKDF(algorithm=hashes.SHA256(), length=length, salt=salt, info=info).derive(ikm)


def encrypt(payload: bytes, p256dh: str, auth: str, *, salt: bytes | None = None,
            server_key: ec.EllipticCurvePrivateKey | None = None) -> bytes:
    """The aes128gcm body for one browser subscription (its p256dh and auth keys)."""
    ua_public = unb64u(p256dh)
    auth_secret = unb64u(auth)
    if len(ua_public) != 65 or len(auth_secret) < 16:
        raise ValueError("not a valid push subscription")
    as_private = server_key or ec.generate_private_key(ec.SECP256R1())
    as_public = as_private.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.UncompressedPoint)
    ecdh_secret = as_private.exchange(ec.ECDH(), ec.EllipticCurvePublicKey.from_encoded_point(ec.SECP256R1(), ua_public))
    ikm = _hkdf(auth_secret, ecdh_secret, b"WebPush: info\x00" + ua_public + as_public, 32)
    salt = salt or os.urandom(16)
    cek = _hkdf(salt, ikm, b"Content-Encoding: aes128gcm\x00", 16)
    nonce = _hkdf(salt, ikm, b"Content-Encoding: nonce\x00", 12)
    ciphertext = AESGCM(cek).encrypt(nonce, payload + b"\x02", None)  # 0x02: the last (only) record
    return salt + RECORD_SIZE.to_bytes(4, "big") + bytes([len(as_public)]) + as_public + ciphertext


def decrypt(body: bytes, ua_private: ec.EllipticCurvePrivateKey, auth: str) -> bytes:
    """The browser's side (for tests)."""
    salt, idlen = body[:16], body[20]
    as_public = body[21:21 + idlen]
    ua_public = ua_private.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.UncompressedPoint)
    ecdh_secret = ua_private.exchange(ec.ECDH(), ec.EllipticCurvePublicKey.from_encoded_point(ec.SECP256R1(), as_public))
    ikm = _hkdf(unb64u(auth), ecdh_secret, b"WebPush: info\x00" + ua_public + as_public, 32)
    cek = _hkdf(salt, ikm, b"Content-Encoding: aes128gcm\x00", 16)
    nonce = _hkdf(salt, ikm, b"Content-Encoding: nonce\x00", 12)
    plain = AESGCM(cek).decrypt(nonce, body[21 + idlen:], None)
    return plain.rstrip(b"\x00")[:-1]


# ---- sending -----------------------------------------------------------------------------------


class PushGone(Exception):
    """The browser unsubscribed or the subscription expired (404/410): forget it."""


class PushFailed(Exception):
    def __init__(self, message: str, retry_after: float | None = None, permanent: bool = False):
        super().__init__(message)
        self.retry_after = retry_after
        self.permanent = permanent


async def send(client: httpx.AsyncClient, vapid: Vapid, sub: dict[str, Any], message: dict[str, Any], ttl: int = 86400) -> None:
    endpoint = sub["endpoint"]
    if not host_allowed(endpoint):
        raise PushGone(f"not a known push service: {urlsplit(endpoint).hostname!r}")
    data = json.dumps(message, separators=(",", ":")).encode()
    if len(data) > MAX_PAYLOAD:
        message = {**message, "body": str(message.get("body", ""))[:500]}
        data = json.dumps(message, separators=(",", ":")).encode()[:MAX_PAYLOAD]
    body = encrypt(data, sub["p256dh"], sub["auth"])
    headers = {"Authorization": vapid.authorization(endpoint), "Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream",
               "TTL": str(ttl), "Urgency": "normal"}
    try:
        r = await client.post(endpoint, content=body, headers=headers)
    except httpx.HTTPError as e:
        raise PushFailed(f"network: {type(e).__name__}") from None
    if r.status_code in (404, 410):
        raise PushGone(f"HTTP {r.status_code}")
    if r.status_code == 429 or r.status_code >= 500:
        try:
            retry = float(r.headers.get("retry-after") or 60)
        except ValueError:
            retry = 60
        raise PushFailed(f"HTTP {r.status_code}", retry_after=retry)
    if r.status_code >= 300:
        raise PushFailed(f"HTTP {r.status_code}: {r.text[:200]}", permanent=True)
