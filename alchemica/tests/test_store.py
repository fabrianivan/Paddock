"""The database layer: same behavior on SQLite and Postgres, and upgrades from older releases."""

from __future__ import annotations

import json
import sqlite3
from pathlib import Path

import pytest
import sqlalchemy as sa

from alchemica.auth.principal import Principal
from alchemica.db import LATEST
from alchemica.store import Store

# The schema the very first release created (before `workspace` and `steps` existed).
FIRST_RELEASE_SCHEMA = """
CREATE TABLE jobs (
    id TEXT PRIMARY KEY, created_at REAL NOT NULL, updated_at REAL NOT NULL, source TEXT NOT NULL,
    ref TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '',
    repo TEXT, base_branch TEXT, branch TEXT, worktree TEXT, status TEXT NOT NULL, stage TEXT,
    session_id TEXT, cost_usd REAL NOT NULL DEFAULT 0, turns INTEGER NOT NULL DEFAULT 0, checks TEXT,
    pr_url TEXT, summary TEXT, error TEXT, spec TEXT NOT NULL
);
CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT, job_id TEXT NOT NULL, ts REAL NOT NULL, type TEXT NOT NULL, data TEXT NOT NULL);
CREATE INDEX events_job ON events(job_id, id);
"""


def test_jobs_events_and_users(database_url: str) -> None:
    st = Store(database_url)
    assert st.schema_version == LATEST
    st.ensure_user("alice", "alice@alchemica.test", "Alice")
    spec = {"source": "jira", "ref": "WEB-1", "nested": {"a": [1, 2]}, "auto_publish": None}
    job = st.create_job("jira", "WEB-1", spec, title="WEB-1", workspace="alchemica", owner_id="alice")
    assert job["owner_id"] == "alice" and job["spec"] == spec and job["checks"] is None and job["status"] == "queued"

    assert st.get_job(job["id"][:4])["id"] == job["id"]  # unique prefix, like git
    assert st.get_job("zz'; drop table jobs; --") is None
    job = st.update_job(job["id"], checks={"passed": True, "exit_code": 0}, steps={"lint": {"status": "done"}}, cost_usd=0.25, turns=3)
    assert job["checks"] == {"passed": True, "exit_code": 0} and job["steps"]["lint"]["status"] == "done"
    assert job["cost_usd"] == 0.25 and job["turns"] == 3
    with pytest.raises(ValueError):
        st.update_job(job["id"], owner_id="mallory")  # ownership is not an updatable field

    ids = [st.add_event(job["id"], "log", {"line": f"l{i}", "path": Path("/tmp/x")})["id"] for i in range(3)]
    evs = st.events(job["id"])
    assert [e["id"] for e in evs] == ids and evs[0]["data"] == {"line": "l0", "path": "/tmp/x"}
    assert [e["data"]["line"] for e in st.events(job["id"], after=ids[0])] == ["l1", "l2"]
    assert [j["id"] for j in st.active_jobs()] == [job["id"]]


def test_visibility_filter(database_url: str) -> None:
    st = Store(database_url)
    for uid in ("alice", "bob"):
        st.ensure_user(uid, f"{uid}@x.test", uid.title())
    a1 = st.create_job("jira", "WEB-1", {}, workspace="alchemica", owner_id="alice")
    a2 = st.create_job("jira", "OPS-7", {}, workspace="acme", owner_id="alice")
    b1 = st.create_job("jira", "WEB-2", {}, workspace="alchemica", owner_id="bob")
    ids = lambda p: {j["id"] for j in st.list_jobs(visible_to=p)}  # noqa: E731
    assert ids(Principal("alice", memberships={"alchemica": "member", "acme": "member"})) == {a1["id"], a2["id"]}
    assert ids(Principal("bob", memberships={"alchemica": "member"})) == {b1["id"]}
    assert ids(Principal("carol", memberships={"acme": "admin"})) == {a2["id"]}
    assert ids(Principal("gina", is_group_admin=True)) == {a1["id"], a2["id"], b1["id"]}


def test_unknown_owner_is_rejected(database_url: str) -> None:
    st = Store(database_url)
    with pytest.raises(sa.exc.IntegrityError):
        st.create_job("jira", "WEB-1", {}, owner_id="nobody")


def test_migrations_are_idempotent(database_url: str) -> None:
    Store(database_url).create_job("adhoc", "", {"x": 1})
    st = Store(database_url)  # second start: nothing to do, nothing lost
    assert st.schema_version == LATEST and len(st.list_jobs()) == 1
    with st.engine.connect() as c:
        assert c.execute(sa.text("SELECT count(*) FROM users WHERE id = 'local'")).scalar_one() == 1
        assert c.execute(sa.text("SELECT count(*) FROM schema_version")).scalar_one() == 1


def test_upgrade_from_first_release(tmp_path: Path) -> None:
    db = tmp_path / "old.db"
    con = sqlite3.connect(db)
    con.executescript(FIRST_RELEASE_SCHEMA)
    con.execute(
        "INSERT INTO jobs (id, created_at, updated_at, source, ref, title, status, checks, spec) VALUES (?,?,?,?,?,?,?,?,?)",
        ("a1b2c3d4", 1.0, 2.0, "jira", "WEB-1", "Dark mode", "awaiting_approval",
         json.dumps({"passed": False, "exit_code": 1}), json.dumps({"source": "jira", "ref": "WEB-1"})),
    )
    con.executemany("INSERT INTO events (job_id, ts, type, data) VALUES (?,?,?,?)",
                    [("a1b2c3d4", 1.5, "log", json.dumps({"line": "old"})), ("a1b2c3d4", 1.6, "status", json.dumps({"status": "done"}))])
    con.commit()
    con.close()

    st = Store(db)
    assert st.schema_version == LATEST
    job = st.get_job("a1b2")
    assert job["owner_id"] == "local" and job["workspace"] == "" and job["steps"] is None
    assert job["checks"] == {"passed": False, "exit_code": 1} and job["spec"]["ref"] == "WEB-1"
    assert [e["data"] for e in st.events("a1b2c3d4")] == [{"line": "old"}, {"status": "done"}]
    assert st.add_event("a1b2c3d4", "log", {"line": "new"})["id"] == 3  # ids keep counting
    st.create_job("adhoc", "", {"x": 1})  # new jobs work too

    fresh = Store(tmp_path / "fresh.db")
    cols = lambda s, t: {c["name"] for c in sa.inspect(s.engine).get_columns(t)}  # noqa: E731
    for table in ("jobs", "events", "users", "sessions", "accounts", "job_keys", "usage", "schema_version"):
        assert cols(st, table) == cols(fresh, table), table
