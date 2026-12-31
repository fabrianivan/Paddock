"""Record a running alchemica demo's API responses as contract fixtures for the Go port.

The fixtures in internal/contract/testdata/python were made with the Python demos running:

    python dev/record_contract.py http://127.0.0.1:21399 internal/contract/testdata/python/personal
    python dev/record_contract.py http://127.0.0.1:21399 internal/contract/testdata/python/group/gina gina@alchemica.demo --no-job
    python dev/record_contract.py http://127.0.0.1:21399 internal/contract/testdata/python/group/alice alice@alchemica.demo

(the first against dev/demo_personal.py, the other two against dev/demo_group.py).
"""
import http.cookiejar
import json
import pathlib
import sys
import time
import urllib.request

base, out, who = sys.argv[1], pathlib.Path(sys.argv[2]), (sys.argv[3] if len(sys.argv) > 3 else "")
out.mkdir(parents=True, exist_ok=True)
jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))


def call(path, method="GET", body=None):
    req = urllib.request.Request(base + path, method=method, data=json.dumps(body).encode() if body is not None else None,
                                 headers={"X-Alchemica": "1", "Content-Type": "application/json"})
    with opener.open(req, timeout=30) as r:
        return json.loads(r.read().decode())


def save(name, value):
    (out / f"{name}.json").write_text(json.dumps(value, indent=1, sort_keys=True) + "\n")
    print(f"{name:32} {len(json.dumps(value)):6} bytes")


def wait(jid, until):
    for _ in range(240):
        got = call(f"/api/jobs/{jid}")  # {"job": …, "events": […]}
        if got["job"]["status"] in until:
            return got
        time.sleep(0.5)
    return got


if who:
    opener.open(f"{base}/demo-login?who={who}&next=/api/health", timeout=30).read()

for name, path in [("health", "/api/health"), ("config", "/api/config"), ("me", "/api/me"), ("workspaces", "/api/workspaces"),
                   ("steps", "/api/steps"), ("work_jira", "/api/work/jira?workspace=all"),
                   ("work_github_issues", "/api/work/github/issues?workspace=all"),
                   ("work_github_prs", "/api/work/github/prs?workspace=all"),
                   ("work_github_reviews", "/api/work/github/reviews?workspace=all")]:
    save(name, call(path))

# start a job from the first ticket, follow it to "awaiting_approval", send a follow-up, approve it
tickets = call("/api/work/jira?workspace=all")["items"]
if tickets and "--no-job" not in sys.argv:
    t = tickets[0]
    job = call("/api/jobs", "POST", {"source": t["source"], "ref": t["key"], "workspace": t["workspace"]})
    save("job_created", job)
    jid = job["id"]
    got = wait(jid, ("awaiting_approval", "failed", "done"))
    save("job_awaiting", got)
    job = got["job"]
    save("job_diff", call(f"/api/jobs/{jid}/diff"))
    save("job_steps", call(f"/api/jobs/{jid}/steps"))
    if job["status"] == "awaiting_approval":
        save("job_message", call(f"/api/jobs/{jid}/message", "POST", {"text": "also update the README"}))
        time.sleep(1)
        wait(jid, ("awaiting_approval", "failed", "done"))
        save("job_approved", call(f"/api/jobs/{jid}/approve", "POST"))
        save("job_done", wait(jid, ("done", "failed")))
    # the job's whole event stream: every event type the timeline shows
    events = []
    with opener.open(urllib.request.Request(f"{base}/api/jobs/{jid}/stream"), timeout=30) as r:
        kind = None
        for raw in r:
            line = raw.decode().rstrip("\n")
            if line.startswith("event:"):
                kind = line[6:].strip()
            elif line.startswith("data:") and kind:
                if kind == "job":
                    break  # the snapshot after the replayed events
                events.append(json.loads(line[5:]))
    save("job_events", events)
    print("event types:", sorted({e["type"] for e in events}))
    save("jobs", call("/api/jobs"))
    save("command_help", call("/api/command", "POST", {"text": "help"}))
    save("work_jira_after", call("/api/work/jira?workspace=all&refresh=true"))

if who:  # the pages only a signed-in group member or admin sees
    for name, path in [("accounts", "/api/accounts"), ("me_usage", "/api/me/usage"), ("me_preferences", "/api/me/preferences"),
                       ("me_push", "/api/me/push"), ("admin_summary", "/api/admin/summary"), ("admin_people", "/api/admin/people"),
                       ("admin_jobs", "/api/admin/jobs"), ("admin_audit", "/api/admin/audit?limit=20"),
                       ("admin_integrations", "/api/admin/integrations")]:
        try:
            save(name, call(path))
        except Exception as e:  # noqa: BLE001
            print(f"{name:32} skipped: {e}")
