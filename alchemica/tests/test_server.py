from __future__ import annotations

import time

from fastapi.testclient import TestClient

from alchemica.server import create_app

H = {"X-Alchemica": "1"}


def wait_status(c: TestClient, jid: str, want: str, timeout: float = 30) -> dict:
    end = time.time() + timeout
    while time.time() < end:
        job = c.get(f"/api/jobs/{jid}").json()["job"]
        if job["status"] == want:
            return job
        time.sleep(0.1)
    raise AssertionError(f"job stuck in {job['status']}: {job.get('error')}")


def test_dashboard_flow(settings, manager) -> None:
    app = create_app(settings, manager=manager)
    with TestClient(app) as c:
        assert c.get("/").status_code == 200
        assert 'id="root"' in c.get("/jobs/abc").text
        me = c.get("/api/me").json()
        assert me["workspaces"]["alchemica"]["jira"]["name"] == "Dev Eloper" and me["workspaces"]["alchemica"]["github"]["login"] == "dev"

        work = c.get("/api/work/jira").json()
        assert work["items"][0]["key"] == "WEB-1" and work["items"][0]["repo"] == "code-alchemica/web-app"

        # CSRF guard: state-changing calls need the custom header
        assert c.post("/api/command", json={"text": "build WEB-1"}).status_code == 403

        res = c.post("/api/command", json={"text": "build WEB-1"}, headers=H).json()
        jid = res["job"]["id"]
        job = wait_status(c, jid, "awaiting_approval")
        assert c.get("/api/work/jira").json()["items"][0]["job"]["status"] == "awaiting_approval"
        assert "ALCHEMICA_NOTES.md" in c.get(f"/api/jobs/{jid}/diff").json()["stat"]

        assert c.post("/api/command", json={"text": f"approve {jid[:4]}"}, headers=H).status_code == 200
        job = wait_status(c, jid, "done")
        assert job["pr_url"].endswith("/pull/7")

        bad = c.post("/api/command", json={"text": "build NOPE"}, headers=H)
        assert bad.status_code == 400 and "Didn't understand" in bad.json()["error"]


def test_host_and_token_guards(settings, manager) -> None:
    settings.server_host = "127.0.0.1"
    app = create_app(settings, manager=manager)
    with TestClient(app, base_url="http://127.0.0.1:21312") as c:
        assert c.get("/api/health").status_code == 200
        assert c.get("/api/health", headers={"Host": "evil.example"}).status_code == 403

    settings.server_host, settings.server_token = "0.0.0.0", "s3cret"
    app = create_app(settings, manager=manager)
    with TestClient(app) as c:
        assert c.get("/api/health").status_code == 401
        assert c.get("/api/health", headers={"Authorization": "Bearer s3cret"}).status_code == 200
        assert c.get("/").status_code == 401
        assert c.get("/?token=s3cret").status_code == 200
        assert c.get("/api/health").status_code == 200  # cookie set by the line above
