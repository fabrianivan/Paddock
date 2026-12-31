"""Notifications on people's devices (Web Push): the encryption, who can register what, delivery."""

from __future__ import annotations

import json
import os

import httpx
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import ec
from fastapi.testclient import TestClient

from alchemica import webpush
from alchemica.notify import Notifier
from alchemica.store import Store

from .test_access import two_companies  # noqa: F401 - a fixture
from .test_sso import client, group_settings, idp, sign_in  # noqa: F401 - fixtures

H = {"X-Alchemica": "1"}
FCM = "https://fcm.googleapis.com/fcm/send/abc123"


def browser() -> tuple[ec.EllipticCurvePrivateKey, str, str]:
    """A browser's push keys: its private key, and the p256dh / auth it hands the server."""
    key = ec.generate_private_key(ec.SECP256R1())
    pub = key.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.UncompressedPoint)
    return key, webpush.b64u(pub), webpush.b64u(os.urandom(16))


# ---- the standards ------------------------------------------------------------------------------

def test_rfc8291_example() -> None:
    """The worked example in RFC 8291, Appendix A: same keys and salt, same bytes."""
    ua_private = ec.derive_private_key(int.from_bytes(webpush.unb64u("q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"), "big"), ec.SECP256R1())
    as_private = ec.derive_private_key(int.from_bytes(webpush.unb64u("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"), "big"), ec.SECP256R1())
    ua_public = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
    auth = "BTBZMqHH6r4Tts7J_aSIgg"
    body = webpush.encrypt(b"When I grow up, I want to be a watermelon", ua_public, auth,
                           salt=webpush.unb64u("DGv6ra1nlYgDCS1FRnbzlw"), server_key=as_private)
    assert webpush.b64u(body) == (
        "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6c"
        "VPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN")
    assert webpush.decrypt(body, ua_private, auth) == b"When I grow up, I want to be a watermelon"


def test_vapid_header_is_a_valid_es256_jwt() -> None:
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.primitives.asymmetric.utils import encode_dss_signature

    v = webpush.Vapid.generate("https://alchemica.example")
    again = webpush.Vapid.from_env_value(v.private_value(), v.subject)
    assert again.public_key == v.public_key and len(webpush.unb64u(v.public_key)) == 65
    header = v.authorization(FCM, now=1_700_000_000)
    token, key = header.removeprefix("vapid t=").split(", k=")
    assert key == v.public_key
    h, b, sig = token.split(".")
    claims = json.loads(webpush.unb64u(b))
    assert claims == {"aud": "https://fcm.googleapis.com", "exp": 1_700_000_000 + 12 * 3600, "sub": "https://alchemica.example"}
    raw = webpush.unb64u(sig)
    der = encode_dss_signature(int.from_bytes(raw[:32], "big"), int.from_bytes(raw[32:], "big"))
    v.private.public_key().verify(der, f"{h}.{b}".encode(), ec.ECDSA(hashes.SHA256()))  # raises if wrong


def test_only_known_push_services() -> None:
    ok = ["https://fcm.googleapis.com/fcm/send/x", "https://updates.push.services.mozilla.com/wpush/v2/x",
          "https://web.push.apple.com/QG", "https://wns2-par02p.notify.windows.com/w/?token=x"]
    bad = ["http://fcm.googleapis.com/x", "https://evil.example/x", "https://fcm.googleapis.com.evil.example/x",
           "https://169.254.169.254/latest/meta-data", "https://user:pw@fcm.googleapis.com/x", "https://localhost:21399/api/jobs"]
    assert all(webpush.host_allowed(u) for u in ok)
    assert not any(webpush.host_allowed(u) for u in bad)


# ---- registering a device -------------------------------------------------------------------------

def test_registering_devices(group_settings, idp) -> None:  # noqa: F811
    _, p256dh, auth = browser()
    with client(group_settings, idp) as c:
        sign_in(c, idp, "alice@alchemica.test")
        assert c.get("/api/me/push").json() == {"available": False, "public_key": None, "devices": []}
        assert c.post("/api/me/push", json={"endpoint": FCM, "keys": {"p256dh": p256dh, "auth": auth}}, headers=H).status_code == 409

        group_settings.notifications.vapid_private_key = webpush.Vapid.generate().private_value()
        info = c.get("/api/me/push").json()
        assert info["available"] and len(webpush.unb64u(info["public_key"])) == 65
        # an endpoint is the browser's to say: anything but a push service is refused (no requests to internal URLs)
        for endpoint in ("https://169.254.169.254/x", "http://fcm.googleapis.com/x", "https://localhost/api/jobs"):
            r = c.post("/api/me/push", json={"endpoint": endpoint, "keys": {"p256dh": p256dh, "auth": auth}}, headers=H)
            assert r.status_code == 400, endpoint
        assert c.post("/api/me/push", json={"endpoint": FCM, "keys": {"p256dh": "short", "auth": auth}}, headers=H).status_code == 400
        assert c.post("/api/me/push", json={"endpoint": FCM, "keys": {"p256dh": p256dh, "auth": auth}, "label": "Chrome on macOS"}).status_code == 403

        assert c.post("/api/me/push", json={"endpoint": FCM, "keys": {"p256dh": p256dh, "auth": auth}, "label": "Chrome on macOS"}, headers=H).json()["ok"]
        devices = c.get("/api/me/push").json()["devices"]
        assert [d["label"] for d in devices] == ["Chrome on macOS"] and "endpoint" not in devices[0]
        import hashlib
        assert devices[0]["endpoint_sha"] == hashlib.sha256(FCM.encode()).hexdigest()
        assert c.post("/api/me/push/test", headers=H).json()["queued"]

        sign_in(c, idp, "bob@alchemica.test")  # someone else can't see or remove Alice's devices
        assert c.get("/api/me/push").json()["devices"] == []
        assert c.post("/api/me/push/remove", json={"id": devices[0]["id"]}, headers=H).json()["removed"] == 0
        sign_in(c, idp, "alice@alchemica.test")
        assert c.post("/api/me/push/remove", json={"endpoint": FCM}, headers=H).json()["removed"] == 1


# ---- delivering -----------------------------------------------------------------------------------

async def test_delivery_is_encrypted_for_each_device(two_companies) -> None:  # noqa: F811
    s, _, _ = two_companies
    store = Store(s.db_url)
    s.notifications.vapid_private_key = webpush.Vapid.generate().private_value()
    store.ensure_user("alice", "alice@alchemica.test", "Alice")
    key, p256dh, auth = browser()
    store.save_push_subscription("alice", FCM, p256dh, auth, "Phone")
    gone = "https://updates.push.services.mozilla.com/wpush/v2/old"
    store.save_push_subscription("alice", gone, *browser()[1:], "Old laptop")
    seen: list[httpx.Request] = []

    def push_service(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        return httpx.Response(410 if req.url.host.endswith("mozilla.com") else 201)

    n = Notifier(s, store, transport=httpx.MockTransport(push_service))
    job = store.create_job("jira", "WEB-1", {"source": "jira", "ref": "WEB-1"}, title="Add <b>dark</b> mode", workspace="alchemica", owner_id="alice")
    assert n.job_event("awaiting_approval", job) == 1  # no company channels set: just Alice's devices
    assert await n.deliver_due("w1") == 1

    sent = next(r for r in seen if r.url.host == "fcm.googleapis.com")
    assert sent.headers["content-encoding"] == "aes128gcm" and sent.headers["authorization"].startswith("vapid t=")
    shown = json.loads(webpush.decrypt(sent.content, key, auth))
    assert shown["title"] == "Ready for review · WEB-1" and "Add <b>dark</b> mode" in shown["body"]
    assert shown["url"].endswith(f"/jobs/{job['id']}")
    assert [d["label"] for d in store.push_subscriptions_for("alice")] == ["Phone"]  # the gone one was forgotten

    store.set_preferences("alice", {"notify": {"done": False}})  # opted out of this event
    assert n.job_event("done", job) == 0
