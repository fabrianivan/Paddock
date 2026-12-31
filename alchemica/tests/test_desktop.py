"""The desktop app's sign-in: the browser signs in, and a one-time code carries it back to the app
window that asked, and only that window."""

from __future__ import annotations

import re
from urllib.parse import parse_qs, urlsplit

from .test_sso import client, group_settings, idp, sign_in  # noqa: F401 - fixtures


def _cookies(c) -> dict[str, str]:
    return {ck.name: ck.value for ck in c.cookies.jar}


def test_sign_in_through_the_browser(group_settings, idp) -> None:  # noqa: F811
    with client(group_settings, idp) as c:
        # 1. the app's window starts: it keeps a secret, and asks the browser to sign in
        r = c.get("/auth/desktop/start", follow_redirects=False)
        assert r.status_code == 302 and r.headers["location"].startswith("/auth/desktop/browser?c=")
        challenge = parse_qs(urlsplit(r.headers["location"]).query)["c"][0]
        window_secret = _cookies(c)["alc_desktop"]
        c.cookies.clear()

        # 2. the browser: signs in first, then gets the one-time link back to the app
        r = c.get(f"/auth/desktop/browser?c={challenge}", follow_redirects=False)
        assert r.status_code == 302 and r.headers["location"].startswith("/auth/login?next=")
        assert sign_in(c, idp, "alice@alchemica.test", next_path=f"/auth/desktop/browser?c={challenge}").headers["location"] == f"/auth/desktop/browser?c={challenge}"
        page = c.get(f"/auth/desktop/browser?c={challenge}")
        assert page.status_code == 200 and "{{" not in page.text and "You're signed in, Alice" in page.text
        code = re.search(r"alchemica://signed-in\?code=([\w-]+)", page.text).group(1)
        assert c.get("/auth/desktop/browser?c=not-a-hash").status_code == 400
        c.cookies.clear()

        # someone else's window (or a page that grabbed the code) can't use it, and it's used up
        r = c.get(f"/auth/desktop/claim?code={code}", follow_redirects=False)
        assert r.status_code == 400 and "Sign in again" in r.text
        c.cookies.set("alc_desktop", "a-guess", path="/auth/desktop")
        assert c.get(f"/auth/desktop/claim?code={code}", follow_redirects=False).status_code == 400
        c.cookies.clear()
        c.cookies.set("alc_desktop", window_secret, path="/auth/desktop")
        assert c.get(f"/auth/desktop/claim?code={code}", follow_redirects=False).status_code == 400  # a wrong guess used it up

        # 3. a fresh round, finished in the right window: signed in there
        c.cookies.clear()
        challenge = parse_qs(urlsplit(c.get("/auth/desktop/start", follow_redirects=False).headers["location"]).query)["c"][0]
        window_secret = _cookies(c)["alc_desktop"]
        c.cookies.clear()
        sign_in(c, idp, "alice@alchemica.test")
        code = re.search(r"code=([\w-]+)", c.get(f"/auth/desktop/browser?c={challenge}").text).group(1)
        c.cookies.clear()
        c.cookies.set("alc_desktop", window_secret, path="/auth/desktop")
        r = c.get(f"/auth/desktop/claim?code={code}", follow_redirects=False)
        assert r.status_code == 302 and r.headers["location"] == "/"
        assert c.get("/api/me").json()["user"]["email"] == "alice@alchemica.test"
        assert c.get(f"/auth/desktop/claim?code={code}", follow_redirects=False).status_code == 400  # once only
        entry = c.app.state.store.audit_log(action="auth.sign_in")[0]
        assert entry["detail"] == {"via": "desktop app"}


def test_codes_expire(group_settings, idp) -> None:  # noqa: F811
    import hashlib

    with client(group_settings, idp) as c:
        sign_in(c, idp, "alice@alchemica.test")
        store = c.app.state.store
        uid = c.get("/api/me").json()["user"]["id"]
        secret = "window-secret"
        code = store.create_handoff(uid, hashlib.sha256(secret.encode()).hexdigest(), ttl=-1)
        assert store.claim_handoff(code, hashlib.sha256(secret.encode()).hexdigest()) is None
        code = store.create_handoff(uid, hashlib.sha256(secret.encode()).hexdigest())
        assert store.claim_handoff(code, hashlib.sha256(secret.encode()).hexdigest()) == uid


def test_personal_mode_has_no_desktop_sign_in(tmp_path) -> None:
    from fastapi.testclient import TestClient

    from alchemica.config import Settings
    from alchemica.server import create_app

    with TestClient(create_app(Settings(home=tmp_path, server_host="testserver"))) as c:
        assert c.get("/auth/desktop/start", follow_redirects=False).status_code == 404
