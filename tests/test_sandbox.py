"""DockerSandbox, driven through a fake `docker` CLI that runs the container's commands locally
with ONLY the container's environment. Verifies the container's settings, that no secrets go
in, per-job clones, the runner protocol, and cleanup. (A real-Docker run is a separate check.)"""

from __future__ import annotations

import json
import os
import stat
import subprocess
import sys
from pathlib import Path

import pytest

from alchemica.config import AgentConfig, RepoRule, SandboxConfig, Settings
from alchemica.models import JobSpec
from alchemica.sandbox import DockerSandbox, clean_event, parse_outcome

from .conftest import FakeGitHub, FakeJira, ISSUE, git, make_manager, workspace

PROJECT = Path(__file__).resolve().parents[1]

FAKE_DOCKER = r'''import json, os, sys
state = os.environ["FAKE_DOCKER_STATE"]
args = sys.argv[1:]
with open(os.path.join(state, "calls.jsonl"), "a") as f:
    f.write(json.dumps(args) + "\n")
spec_path = lambda name: os.path.join(state, name + ".json")
VALUED = {{"--name", "--label", "--network", "--user", "--cpus", "--memory", "--pids-limit", "--cap-drop",
          "--security-opt", "--tmpfs", "-w", "--runtime", "-v", "--env-file", "-e"}}
cmd = args[0]
if cmd != "exec":  # two jobs at once each run this: one at a time may read and write the networks
    import fcntl
    lock = open(os.path.join(state, "lock"), "w")
    fcntl.flock(lock, fcntl.LOCK_EX)
nets_path = os.path.join(state, "networks.json")
nets = json.load(open(nets_path)) if os.path.exists(nets_path) else {{}}
def save():
    with open(nets_path + ".new", "w") as f:
        json.dump(nets, f)
    os.replace(nets_path + ".new", nets_path)  # `exec` reads it without the lock
proxies = os.environ.get("FAKE_DOCKER_PROXIES", "alchemica-llm-proxy alchemica-egress-proxy").split()
if cmd == "network":
    sub, net = args[1], args[-1]
    if sub == "create":
        if net in nets:
            print("Error: network with name " + net + " already exists", file=sys.stderr); sys.exit(1)
        nets[net] = {{"internal": "--internal" in args, "members": {{}},
                     "labels": [args[i + 1] for i in range(len(args) - 1) if args[i] == "--label"]}}
        save(); print("network-id"); sys.exit(0)
    if sub == "connect":
        net, ctr = args[-2], args[-1]
        if net not in nets or ctr not in proxies:
            print("Error: No such container: " + ctr, file=sys.stderr); sys.exit(1)
        nets[net]["members"][ctr] = args[args.index("--alias") + 1] if "--alias" in args else None
        save(); sys.exit(0)
    if sub == "disconnect":
        if args[-2] in nets:
            nets[args[-2]]["members"].pop(args[-1], None); save()
        sys.exit(0)
    if sub == "inspect":
        if net not in nets:
            print("Error: No such network: " + net, file=sys.stderr); sys.exit(1)
        print(" ".join(nets[net]["members"])); sys.exit(0)
    if sub == "rm":
        if nets.get(net, {{}}).get("members"):
            print("Error: network " + net + " has active endpoints", file=sys.stderr); sys.exit(1)
        nets.pop(net, None); save(); sys.exit(0)
    if sub == "ls":
        print("\n".join(l.split("=", 1)[1] for v in nets.values() for l in v["labels"] if l.startswith("alchemica.job="))); sys.exit(0)
if cmd == "ps":
    for f in sorted(os.listdir(state)):
        if f.startswith("alchemica-job-"):
            flags = json.load(open(os.path.join(state, f)))["flags"]
            print(flags[flags.index("--label") + 1].split("=", 1)[1])
    sys.exit(0)
if cmd == "inspect":
    if os.path.exists(spec_path(args[-1])):
        print("true"); sys.exit(0)
    print("Error: No such object", file=sys.stderr); sys.exit(1)
if cmd == "rm":
    try:
        os.remove(spec_path(args[-1]))
    except FileNotFoundError:
        pass
    for v in nets.values():
        v["members"].pop(args[-1], None)
    save()
    sys.exit(0)
if cmd == "run":
    spec = {{"env": {{}}, "mounts": {{}}, "flags": []}}
    i = 1
    while i < len(args):
        a = args[i]
        if a in VALUED:
            v = args[i + 1]
            if a == "--name": spec["name"] = v
            elif a == "-v": host, ctr = v.rsplit(":", 1); spec["mounts"][ctr] = host
            elif a == "--env-file":
                for line in open(v):
                    k, _, val = line.rstrip("\n").partition("="); spec["env"][k] = val
            elif a == "-e": k, _, val = v.partition("="); spec["env"][k] = val
            spec["flags"] += [a, v]
            i += 2
        elif a.startswith("-"):
            spec["flags"].append(a); i += 1
        else:
            spec["image"], spec["cmd"] = a, args[i + 1:]; break
    net = spec["flags"][spec["flags"].index("--network") + 1]
    if net not in nets:
        print("docker: Error response from daemon: network " + net + " not found.", file=sys.stderr); sys.exit(125)
    nets[net]["members"][spec["name"]] = None
    save()
    json.dump(spec, open(spec_path(spec["name"]), "w"))
    print("container-id"); sys.exit(0)
if cmd == "exec":
    i, env = 1, {{}}
    while args[i].startswith("-"):
        if args[i] in ("-w", "-e"):
            if args[i] == "-e":
                k, _, v = args[i + 1].partition("="); env[k] = v
            i += 2
        else:
            i += 1
    name, rest = args[i], args[i + 1:]
    spec = json.load(open(spec_path(name)))
    work = spec["mounts"]["/work"]
    # the container's environment only: nothing from the worker leaks in
    full = {{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "PYTHONPATH": os.environ["FAKE_PYTHONPATH"], **spec["env"], **env,
            "ALCHEMICA_WORKDIR": work, "HOME": spec["mounts"]["/home/runner"]}}
    if rest[:1] == ["pkill"]:
        sys.exit(0)
    if rest[:3] == ["python", "-m", "alchemica.runner"]:
        canned = os.environ.get("FAKE_RUNNER_OUTPUT")
        if canned:
            sys.stdin.read(); sys.stdout.write(open(canned).read()); sys.exit(0)
        rest = [sys.executable, "-m", "alchemica.runner"]
    os.chdir(work)
    os.execve(rest[0] if os.path.isabs(rest[0]) else "/bin/" + rest[0], rest, full)
'''


@pytest.fixture
def fake_docker(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    state = tmp_path / "docker-state"
    state.mkdir()
    script = tmp_path / "fake_docker.py"
    script.write_text(FAKE_DOCKER.format())
    exe = tmp_path / "docker"  # a sh wrapper: the venv's python path may contain spaces, which #! can't handle
    exe.write_text(f'#!/bin/sh\nexec "{sys.executable}" "{script}" "$@"\n')
    exe.chmod(exe.stat().st_mode | stat.S_IEXEC)
    monkeypatch.setenv("FAKE_DOCKER_STATE", str(state))
    monkeypatch.setenv("FAKE_PYTHONPATH", str(PROJECT))
    monkeypatch.setenv("ALCHEMICA_ENCRYPTION_KEY", "super-secret-encryption-key")  # must never reach a container
    monkeypatch.setenv("GITHUB_TOKEN", "ghp_must_not_leak")
    return exe


@pytest.fixture
def docker_settings(tmp_path: Path, remote: Path, fake_docker: Path) -> Settings:
    return Settings(
        workspaces=[workspace("alchemica", "code-alchemica", remote,
                              repos=[RepoRule(repo="code-alchemica/web-app", projects=["WEB"], test_command="test -f ALCHEMICA_NOTES.md")])],
        home=tmp_path / "home", agent=AgentConfig(backend="dry-run", max_budget_usd=3.0),
        sandbox=SandboxConfig(mode="docker", docker=str(fake_docker), runtime="runsc"),
    )


def calls(fake_docker: Path) -> list[list[str]]:
    return [json.loads(line) for line in (fake_docker.parent / "docker-state" / "calls.jsonl").read_text().splitlines()]


def networks(fake_docker: Path) -> dict:
    path = fake_docker.parent / "docker-state" / "networks.json"
    return json.loads(path.read_text()) if path.exists() else {}


def containers(fake_docker: Path) -> list[str]:
    return sorted(p.stem for p in (fake_docker.parent / "docker-state").glob("alchemica-job-*.json"))


async def test_a_job_runs_in_a_locked_down_container_with_no_secrets(docker_settings: Settings, fake_docker: Path, remote: Path) -> None:
    fg = FakeGitHub()
    mgr = make_manager(docker_settings, {"alchemica": FakeJira([ISSUE])}, fg)
    assert isinstance(mgr.sandbox, DockerSandbox)
    seen_spec: dict = {}
    seen_net: dict = {}
    original_open = mgr.sandbox.open

    async def spying_open(job, owner):
        await original_open(job, owner)
        path = fake_docker.parent / "docker-state" / f"alchemica-job-{job['id']}.json"
        seen_spec.update(json.loads(path.read_text()))
        seen_net.update(networks(fake_docker)[f"alchemica-net-{job['id']}"])

    mgr.sandbox.open = spying_open  # type: ignore[method-assign]
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"))
    await mgr.wait(job["id"])
    j = mgr.store.get_job(job["id"])
    assert j["status"] == "awaiting_approval", j["error"]

    # the container's settings
    flags = seen_spec["flags"]
    for expected in (["--cap-drop", "ALL"], ["--security-opt", "no-new-privileges"], ["--network", f"alchemica-net-{job['id']}"],
                     ["--pids-limit", "512"], ["--memory", "4g"], ["--runtime", "runsc"]):
        assert any(flags[i:i + 2] == expected for i in range(len(flags))), expected
    assert "--read-only" in flags and "--user" in flags and seen_spec["cmd"] == ["sleep", "infinity"]
    assert set(seen_spec["mounts"]) == {"/work", "/home/runner"}

    # its own internal network: only the two proxies (under the names the job's env uses) and itself
    assert seen_net["internal"] is True and seen_net["labels"] == [f"alchemica.job={job['id']}"]
    assert seen_net["members"] == {"alchemica-llm-proxy": "llm-proxy", "alchemica-egress-proxy": "egress-proxy",
                                   f"alchemica-job-{job['id']}": None}

    # what's inside: proxies and a throwaway key, and nothing else of ours
    env = seen_spec["env"]
    assert env["ANTHROPIC_BASE_URL"] == "http://llm-proxy:8787" and env["ANTHROPIC_API_KEY"].startswith("alc-job-")
    assert env["HTTPS_PROXY"] == "http://egress-proxy:3128" and env["NO_PROXY"] == "llm-proxy"
    blob = json.dumps(seen_spec) + json.dumps(calls(fake_docker))
    for secret in ("super-secret-encryption-key", "ghp_must_not_leak", "dev@example.com"):
        assert secret not in blob
    assert not any("-e" == a for c in calls(fake_docker) if c[0] == "run" for a in c)  # env via a private file only

    # it really ran "inside": the agent wrote into the mounted checkout; tests ran there too
    wt = Path(j["worktree"])
    assert wt.name == f"job-{job['id']}" and (wt / ".git").is_dir()  # a private clone, not a shared worktree
    assert git(wt, "remote", "get-url", "origin").strip() == f"file://{remote}/code-alchemica/web-app.git"
    assert (wt / "ALCHEMICA_NOTES.md").exists() and j["checks"]["passed"] is True
    assert {"agent.init", "agent.result"} <= {e["type"] for e in mgr.store.events(job["id"])}

    # afterwards: container and network gone, key dead
    assert containers(fake_docker) == [] and networks(fake_docker) == {}
    assert mgr.store.job_key(env["ANTHROPIC_API_KEY"]) is None

    # publishing happens outside, as before
    await mgr.approve(job["id"])
    await mgr.wait(job["id"])
    assert mgr.store.get_job(job["id"])["status"] == "done"
    assert j["branch"] in git(remote / "code-alchemica" / "web-app.git", "branch", "--list")


async def test_untrusted_runner_output_is_filtered(docker_settings: Settings, fake_docker: Path, tmp_path: Path, monkeypatch) -> None:
    canned = tmp_path / "runner-output.txt"
    canned.write_text("\n".join([
        "not json at all",
        json.dumps({"type": "agent.text", "data": {"text": "hello"}}),
        json.dumps({"type": "status", "data": {"status": "done"}}),  # not an agent event: dropped
        json.dumps({"type": "agent.text", "data": "not a dict"}),
        json.dumps({"type": "agent.tool", "data": {"name": "Bash", "command": "x" * 50_000}}),
        json.dumps({"type": "outcome", "data": {"session_id": "s1", "result": "ok", "cost_usd": 999, "turns": 2, "is_error": False, "subtype": "success"}}),
    ]) + "\n")
    monkeypatch.setenv("FAKE_RUNNER_OUTPUT", str(canned))
    docker_settings.workspaces[0].repos[0].test_command = None  # one agent run, no fix round
    mgr = make_manager(docker_settings, {"alchemica": FakeJira([ISSUE])}, FakeGitHub())
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"))
    await mgr.wait(job["id"])
    evs = [e for e in mgr.store.events(job["id"]) if e["type"].startswith("agent.")]
    assert [e["type"] for e in evs] == ["agent.text", "agent.tool"]
    assert len(evs[1]["data"]["command"]) < 20_100
    j = mgr.store.get_job(job["id"])
    assert j["cost_usd"] == 0.0  # the container's own claim ($999) is ignored; the LLM proxy's ledger is the bill
    assert j["session_id"] == "s1"


def test_event_and_outcome_validation() -> None:
    assert clean_event({"type": "agent.text", "data": {"text": "hi"}}) == ("agent.text", {"text": "hi"})
    assert clean_event({"type": "error", "data": {}}) is None
    assert clean_event(["agent.text"]) is None
    deep = {"type": "agent.tool", "data": {"a": {"b": {"c": {"d": {"e": "too deep"}}}}, "l": list(range(500))}}
    cleaned = clean_event(deep)[1]
    assert cleaned["a"]["b"]["c"]["d"] == "…" and len(cleaned["l"]) == 200
    out = parse_outcome({"session_id": 5, "turns": "many", "cost_usd": "free", "subtype": "x" * 500})
    assert out.session_id == "5" and out.turns == 0 and out.cost_usd == 0.0 and out.is_error is True and len(out.subtype) == 64


async def test_jobs_never_share_a_network(docker_settings: Settings, fake_docker: Path) -> None:
    mgr = make_manager(docker_settings, {"alchemica": FakeJira([ISSUE])}, FakeGitHub())
    a = await mgr.submit(JobSpec(source="adhoc", ref="", instructions="task A", repo="code-alchemica/web-app"))
    b = await mgr.submit(JobSpec(source="adhoc", ref="", instructions="task B", repo="code-alchemica/web-app"))
    await mgr.wait(a["id"])
    await mgr.wait(b["id"])
    runs = [c for c in calls(fake_docker) if c[0] == "run"]
    used = {c[c.index("--network") + 1] for c in runs}
    assert used == {f"alchemica-net-{a['id']}", f"alchemica-net-{b['id']}"}
    assert networks(fake_docker) == {} and containers(fake_docker) == []


async def test_a_missing_proxy_fails_the_job_clearly_and_leaves_nothing(docker_settings: Settings, fake_docker: Path, monkeypatch) -> None:
    monkeypatch.setenv("FAKE_DOCKER_PROXIES", "alchemica-llm-proxy")  # the egress proxy isn't running
    mgr = make_manager(docker_settings, {"alchemica": FakeJira([ISSUE])}, FakeGitHub())
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"))
    await mgr.wait(job["id"])
    j = mgr.store.get_job(job["id"])
    assert j["status"] == "failed" and "'alchemica-egress-proxy'" in j["error"] and "egress_proxy_container" in j["error"]
    assert networks(fake_docker) == {} and containers(fake_docker) == []
    assert not [c for c in calls(fake_docker) if c[0] == "run"]  # the job container never started


async def test_a_shared_network_is_used_as_is_and_never_removed(docker_settings: Settings, fake_docker: Path) -> None:
    subprocess.run([str(fake_docker), "network", "create", "--internal", "alchemica-jobs"], check=True, capture_output=True)
    docker_settings.sandbox.network = "alchemica-jobs"
    mgr = make_manager(docker_settings, {"alchemica": FakeJira([ISSUE])}, FakeGitHub())
    job = await mgr.submit(JobSpec(source="jira", ref="WEB-1"))
    await mgr.wait(job["id"])
    assert mgr.store.get_job(job["id"])["status"] == "awaiting_approval"
    assert [c[c.index("--network") + 1] for c in calls(fake_docker) if c[0] == "run"] == ["alchemica-jobs"]
    assert set(networks(fake_docker)) == {"alchemica-jobs"}  # still there
    assert not [c for c in calls(fake_docker) if c[:2] in (["network", "connect"], ["network", "rm"])]


async def test_leftovers_of_a_crashed_worker_are_swept(docker_settings: Settings, fake_docker: Path) -> None:
    mgr = make_manager(docker_settings, {"alchemica": FakeJira([ISSUE])}, FakeGitHub())
    sb = mgr.sandbox
    assert isinstance(sb, DockerSandbox)
    # two jobs whose worker died mid-run (keys still live), and one a live worker is running
    alive = "live1"
    for jid in ("dead1", "dead2", alive):
        await sb.open({"id": jid, "worktree": str(sb.s.home), "workspace": "alchemica"}, None)
    keys = {jid: mgr.store.create_job_key(jid, "local", "alchemica", 1.0) for jid in ("dead1", alive)}
    assert len(containers(fake_docker)) == 3 and len(networks(fake_docker)) == 3

    removed = await sb.sweep(lambda jid: jid == alive)
    assert removed == ["dead1", "dead2"]
    assert containers(fake_docker) == [f"alchemica-job-{alive}"] and set(networks(fake_docker)) == {f"alchemica-net-{alive}"}
    assert mgr.store.job_key(keys["dead1"]) is None and mgr.store.job_key(keys[alive]) is not None
    await sb.close({"id": alive})


def test_group_mode_requires_per_job_networks() -> None:
    from alchemica.runtime import settings_problems

    s = Settings(sandbox=SandboxConfig(mode="docker", network="alchemica-jobs"))
    s.group.enabled = True
    assert any("per-job" in p for p in settings_problems(s))
    s.sandbox.network = "per-job"
    assert not any("per-job" in p for p in settings_problems(s))
