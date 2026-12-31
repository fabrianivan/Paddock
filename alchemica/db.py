"""Database schema and migrations.

SQLite for personal use and tests, Postgres for the shared group server. A fresh database is
created straight from the table definitions below. An existing one is brought up to date by the
numbered steps in MIGRATIONS, so add a step there whenever a table or column is added.
"""

from __future__ import annotations

import json
import time
from collections.abc import Callable
from pathlib import Path

import sqlalchemy as sa

LOCAL_USER_ID = "local"  # the built-in user personal mode runs as

metadata = sa.MetaData()


def _json() -> sa.JSON:
    return sa.JSON(none_as_null=True)


users = sa.Table(
    "users",
    metadata,
    sa.Column("id", sa.String(64), primary_key=True),
    sa.Column("email", sa.String(320), unique=True, nullable=True),
    sa.Column("name", sa.String(200), nullable=False, server_default=""),
    sa.Column("is_group_admin", sa.Boolean, nullable=False, server_default=sa.false()),
    sa.Column("created_at", sa.Double, nullable=False),
    sa.Column("oidc_issuer", sa.String(255)),
    sa.Column("oidc_subject", sa.String(255)),
    sa.Column("last_login_at", sa.Double),
    sa.Column("preferences", _json()),  # notifications and auto-start choices (see prefs.py)
    sa.Index("users_oidc", "oidc_issuer", "oidc_subject", unique=True),
)

sessions = sa.Table(
    "sessions",
    metadata,
    sa.Column("id", sa.String(64), primary_key=True),  # sha256 of the cookie value; the raw token is never stored
    sa.Column("user_id", sa.String(64), sa.ForeignKey("users.id", ondelete="CASCADE"), nullable=False),
    sa.Column("created_at", sa.Double, nullable=False),
    sa.Column("expires_at", sa.Double, nullable=False),
    sa.Column("last_seen_at", sa.Double, nullable=False),
    sa.Column("user_agent", sa.String(300), nullable=False, server_default=""),
    sa.Index("sessions_user", "user_id"),
)

jobs = sa.Table(
    "jobs",
    metadata,
    sa.Column("id", sa.String(16), primary_key=True),
    sa.Column("created_at", sa.Double, nullable=False),
    sa.Column("updated_at", sa.Double, nullable=False),
    sa.Column("source", sa.String(16), nullable=False),
    sa.Column("workspace", sa.String(64), nullable=False, server_default=""),
    sa.Column("owner_id", sa.String(64), sa.ForeignKey("users.id"), nullable=False, server_default=LOCAL_USER_ID),
    sa.Column("ref", sa.Text, nullable=False, server_default=""),
    sa.Column("title", sa.Text, nullable=False, server_default=""),
    sa.Column("url", sa.Text, nullable=False, server_default=""),
    sa.Column("repo", sa.Text),
    sa.Column("base_branch", sa.Text),
    sa.Column("branch", sa.Text),
    sa.Column("worktree", sa.Text),
    sa.Column("status", sa.String(32), nullable=False),
    sa.Column("stage", sa.String(32)),
    sa.Column("session_id", sa.Text),
    sa.Column("cost_usd", sa.Double, nullable=False, server_default="0"),
    sa.Column("turns", sa.Integer, nullable=False, server_default="0"),
    sa.Column("checks", _json()),
    sa.Column("steps", _json()),
    sa.Column("pr_url", sa.Text),
    sa.Column("summary", sa.Text),
    sa.Column("error", sa.Text),
    sa.Column("spec", _json(), nullable=False),
    # the job queue (group mode: web enqueues, workers claim)
    sa.Column("action", sa.String(16)),  # full | followup | publish | step
    sa.Column("action_arg", _json()),
    sa.Column("claimed_by", sa.String(64)),
    sa.Column("heartbeat_at", sa.Double),
    sa.Column("cancel_requested", sa.Boolean, nullable=False, server_default=sa.false()),
    sa.Index("jobs_owner", "owner_id", "created_at"),
    sa.Index("jobs_workspace", "workspace", "created_at"),
)

events = sa.Table(
    "events",
    metadata,
    sa.Column("id", sa.BigInteger().with_variant(sa.Integer, "sqlite"), primary_key=True, autoincrement=True),
    sa.Column("job_id", sa.String(16), nullable=False),
    sa.Column("ts", sa.Double, nullable=False),
    sa.Column("type", sa.String(64), nullable=False),
    sa.Column("data", _json(), nullable=False),
    sa.Index("events_job", "job_id", "id"),
)

accounts = sa.Table(
    "accounts",  # a person's connected Atlassian / GitHub account; tokens are encrypted
    metadata,
    sa.Column("id", sa.String(32), primary_key=True),
    sa.Column("user_id", sa.String(64), sa.ForeignKey("users.id", ondelete="CASCADE"), nullable=False),
    sa.Column("provider", sa.String(16), nullable=False),  # "atlassian" | "github"
    sa.Column("host", sa.String(255), nullable=False),  # "atlassian.com", "github.com", a GHE host
    sa.Column("external_id", sa.String(255), nullable=False),
    sa.Column("login", sa.String(255), nullable=False, server_default=""),
    sa.Column("name", sa.String(255), nullable=False, server_default=""),
    sa.Column("access_token", sa.Text, nullable=False),
    sa.Column("refresh_token", sa.Text),
    sa.Column("expires_at", sa.Double),
    sa.Column("refresh_expires_at", sa.Double),
    sa.Column("scopes", sa.Text, nullable=False, server_default=""),
    sa.Column("sites", _json()),  # Atlassian: [{id (cloudId), url, name}]
    sa.Column("status", sa.String(16), nullable=False, server_default="ok"),  # "ok" | "reconnect"
    sa.Column("created_at", sa.Double, nullable=False),
    sa.Column("updated_at", sa.Double, nullable=False),
    sa.UniqueConstraint("user_id", "provider", "host", name="accounts_user_provider_host"),
)

job_keys = sa.Table(
    "job_keys",  # throwaway LLM keys handed to job containers; only hashes are stored
    metadata,
    sa.Column("id", sa.String(64), primary_key=True),
    sa.Column("job_id", sa.String(16), nullable=False),
    sa.Column("user_id", sa.String(64), nullable=False),
    sa.Column("workspace", sa.String(64), nullable=False, server_default=""),
    sa.Column("budget_usd", sa.Double, nullable=False),
    sa.Column("spent_usd", sa.Double, nullable=False, server_default="0"),
    sa.Column("created_at", sa.Double, nullable=False),
    sa.Column("revoked_at", sa.Double),
    sa.Index("job_keys_job", "job_id"),
)

usage = sa.Table(
    "usage",  # every model call a job made, priced by the LLM proxy
    metadata,
    sa.Column("id", sa.BigInteger().with_variant(sa.Integer, "sqlite"), primary_key=True, autoincrement=True),
    sa.Column("job_id", sa.String(16), nullable=False),
    sa.Column("key_id", sa.String(64), nullable=False),
    sa.Column("user_id", sa.String(64), nullable=False),
    sa.Column("workspace", sa.String(64), nullable=False, server_default=""),
    sa.Column("model", sa.String(64), nullable=False),
    sa.Column("input_tokens", sa.Integer, nullable=False, server_default="0"),
    sa.Column("output_tokens", sa.Integer, nullable=False, server_default="0"),
    sa.Column("cache_write_tokens", sa.Integer, nullable=False, server_default="0"),
    sa.Column("cache_read_tokens", sa.Integer, nullable=False, server_default="0"),
    sa.Column("cost_usd", sa.Double, nullable=False),
    sa.Column("at", sa.Double, nullable=False),
    sa.Index("usage_job", "job_id"),
    sa.Index("usage_user_at", "user_id", "at"),
    sa.Index("usage_workspace_at", "workspace", "at"),
    sa.Index("usage_at", "at"),
)

budgets = sa.Table(
    "budgets",  # monthly limits set by group admins; they override the [budgets] defaults
    metadata,
    sa.Column("scope", sa.String(100), primary_key=True),  # "group" | "company:<ws>" | "person:<user id>"
    sa.Column("monthly_usd", sa.Double, nullable=False),  # 0 = no limit
    sa.Column("updated_by", sa.String(64), nullable=False),
    sa.Column("updated_at", sa.Double, nullable=False),
)

audit = sa.Table(
    "audit",  # who did what, when: sign-ins, connected accounts, job actions, budget changes, refusals
    metadata,
    sa.Column("id", sa.BigInteger().with_variant(sa.Integer, "sqlite"), primary_key=True, autoincrement=True),
    sa.Column("at", sa.Double, nullable=False),
    sa.Column("actor_id", sa.String(64)),  # None: alchemica itself (a worker, the LLM proxy)
    sa.Column("actor_email", sa.String(320), nullable=False, server_default=""),
    sa.Column("action", sa.String(64), nullable=False),
    sa.Column("workspace", sa.String(64), nullable=False, server_default=""),
    sa.Column("target", sa.String(200), nullable=False, server_default=""),
    sa.Column("detail", _json()),
    sa.Column("ip", sa.String(64), nullable=False, server_default=""),
    sa.Index("audit_at", "at"),
    sa.Index("audit_workspace_at", "workspace", "at"),
    sa.Index("audit_actor_at", "actor_id", "at"),
)

notifications = sa.Table(
    "notifications",  # the outbox: messages to Slack / Teams, delivered (and retried) by workers
    metadata,
    sa.Column("id", sa.BigInteger().with_variant(sa.Integer, "sqlite"), primary_key=True, autoincrement=True),
    sa.Column("created_at", sa.Double, nullable=False),
    sa.Column("event", sa.String(64), nullable=False),  # e.g. job.awaiting_approval
    sa.Column("channel", sa.String(32), nullable=False),  # slack | teams | slack_dm
    sa.Column("target", sa.String(200), nullable=False),  # a workspace id, "group", or a user id (DMs)
    sa.Column("workspace", sa.String(64), nullable=False, server_default=""),
    sa.Column("job_id", sa.String(16), nullable=False, server_default=""),
    sa.Column("user_id", sa.String(64), nullable=False, server_default=""),  # whose event it is
    sa.Column("payload", _json(), nullable=False),  # what to say (rendered per channel at delivery)
    sa.Column("status", sa.String(16), nullable=False),  # pending | sending | sent | failed (gave up)
    sa.Column("attempts", sa.Integer, nullable=False, server_default="0"),
    sa.Column("next_attempt_at", sa.Double, nullable=False),
    sa.Column("claimed_by", sa.String(64)),
    sa.Column("claimed_at", sa.Double),
    sa.Column("sent_at", sa.Double),
    sa.Column("last_error", sa.Text),
    sa.Index("notifications_due", "status", "next_attempt_at"),
    sa.Index("notifications_created", "created_at"),
)

webhook_deliveries = sa.Table(
    "webhook_deliveries",  # every webhook call that reached us, and what it led to
    metadata,
    sa.Column("id", sa.BigInteger().with_variant(sa.Integer, "sqlite"), primary_key=True, autoincrement=True),
    sa.Column("source", sa.String(16), nullable=False),  # github | jira
    sa.Column("delivery_id", sa.String(128), nullable=False),  # the sender's id for this delivery
    sa.Column("received_at", sa.Double, nullable=False),
    sa.Column("event", sa.String(64), nullable=False, server_default=""),
    sa.Column("workspace", sa.String(64), nullable=False, server_default=""),
    sa.Column("ref", sa.String(200), nullable=False, server_default=""),
    sa.Column("outcome", sa.String(16), nullable=False),  # received | started | skipped | ignored | rejected
    sa.Column("owner_id", sa.String(64), nullable=False, server_default=""),  # whose job it started (rate limits)
    sa.Column("job_id", sa.String(16), nullable=False, server_default=""),
    sa.Column("detail", _json()),
    # sha256 of the signed body. The delivery-id header isn't signed, so someone holding an old
    # delivery could resend it under a new id: the body itself must be new, too.
    sa.Column("body_sha", sa.String(64), nullable=True),
    sa.Index("webhook_deliveries_once", "source", "delivery_id", unique=True),
    sa.Index("webhook_deliveries_body_once", "source", "body_sha", unique=True),
    sa.Index("webhook_deliveries_received", "received_at"),
)

push_subscriptions = sa.Table(
    "push_subscriptions",  # a browser or installed app where someone gets notifications (Web Push)
    metadata,
    sa.Column("id", sa.BigInteger().with_variant(sa.Integer, "sqlite"), primary_key=True, autoincrement=True),
    sa.Column("user_id", sa.String(64), sa.ForeignKey("users.id", ondelete="CASCADE"), nullable=False),
    sa.Column("endpoint", sa.String(1000), nullable=False),  # the push service URL (only known services are used)
    sa.Column("p256dh", sa.String(200), nullable=False),  # the browser's public key: messages are encrypted for it
    sa.Column("auth", sa.String(100), nullable=False),
    sa.Column("label", sa.String(120), nullable=False, server_default=""),  # e.g. "Chrome on macOS"
    sa.Column("created_at", sa.Double, nullable=False),
    sa.Column("last_used_at", sa.Double, nullable=True),
    sa.Index("push_subscriptions_endpoint", "endpoint", unique=True),
    sa.Index("push_subscriptions_user", "user_id"),
)

desktop_handoffs = sa.Table(
    "desktop_handoffs",  # one-time codes that carry a browser sign-in into the desktop app
    metadata,
    sa.Column("code_hash", sa.String(64), primary_key=True),  # sha256 of the code; the code itself isn't stored
    sa.Column("user_id", sa.String(64), sa.ForeignKey("users.id", ondelete="CASCADE"), nullable=False),
    sa.Column("challenge", sa.String(64), nullable=False),  # sha256 of the secret the app's window holds
    sa.Column("expires_at", sa.Double, nullable=False),
    sa.Column("used", sa.Boolean, nullable=False, server_default=sa.false()),
)

schema_version = sa.Table("schema_version", metadata, sa.Column("version", sa.Integer, nullable=False))


# ---- engine ------------------------------------------------------------------------------


def sqlite_url(path: str | Path) -> sa.URL:
    return sa.URL.create("sqlite", database=str(Path(path).expanduser()))


def make_engine(url: str | sa.URL) -> sa.Engine:
    url = sa.make_url(url)
    dumps = lambda o: json.dumps(o, default=str)  # noqa: E731 - event payloads may hold Paths etc.
    if url.get_backend_name() == "sqlite":
        if url.database and url.database != ":memory:":
            Path(url.database).parent.mkdir(parents=True, exist_ok=True)
        engine = sa.create_engine(url, connect_args={"check_same_thread": False}, json_serializer=dumps)

        @sa.event.listens_for(engine, "connect")
        def _pragmas(dbapi_conn, _record):  # type: ignore[no-untyped-def]
            cur = dbapi_conn.cursor()
            cur.execute("PRAGMA journal_mode=WAL")
            cur.execute("PRAGMA foreign_keys=ON")
            cur.execute("PRAGMA busy_timeout=5000")
            cur.close()

        return engine
    return sa.create_engine(url, pool_pre_ping=True, json_serializer=dumps)


# ---- migrations --------------------------------------------------------------------------


def _columns(conn: sa.Connection, table: str) -> set[str]:
    return {c["name"] for c in sa.inspect(conn).get_columns(table)}


def _m1_baseline(conn: sa.Connection) -> None:
    """Databases from before versioned migrations: add the columns later releases introduced."""
    have = _columns(conn, "jobs")
    if "workspace" not in have:
        conn.execute(sa.text("ALTER TABLE jobs ADD COLUMN workspace VARCHAR(64) NOT NULL DEFAULT ''"))
    if "steps" not in have:
        conn.execute(sa.text("ALTER TABLE jobs ADD COLUMN steps TEXT"))
    if not sa.inspect(conn).has_table("events"):
        events.create(conn)


def _m2_users_and_owners(conn: sa.Connection) -> None:
    """Every job gets an owner; existing jobs belong to the built-in local user."""
    users.create(conn, checkfirst=True)
    _seed(conn)
    if "owner_id" not in _columns(conn, "jobs"):
        conn.execute(sa.text(f"ALTER TABLE jobs ADD COLUMN owner_id VARCHAR(64) NOT NULL DEFAULT '{LOCAL_USER_ID}'"))
    existing = {ix["name"] for ix in sa.inspect(conn).get_indexes("jobs")}
    for ix in jobs.indexes:
        if ix.name not in existing:
            ix.create(conn)


def _m3_sign_in(conn: sa.Connection) -> None:
    """SSO: users remember their identity-provider subject; browser sessions get a table."""
    have = _columns(conn, "users")
    for col, ddl in (("oidc_issuer", "VARCHAR(255)"), ("oidc_subject", "VARCHAR(255)"), ("last_login_at", "DOUBLE PRECISION")):
        if col not in have:
            conn.execute(sa.text(f"ALTER TABLE users ADD COLUMN {col} {ddl}"))
    existing = {ix["name"] for ix in sa.inspect(conn).get_indexes("users")}
    for ix in users.indexes:
        if ix.name not in existing:
            ix.create(conn)
    sessions.create(conn, checkfirst=True)


def _m4_accounts(conn: sa.Connection) -> None:
    """People connect their own Atlassian and GitHub accounts."""
    accounts.create(conn, checkfirst=True)


def _m5_queue_and_usage(conn: sa.Connection) -> None:
    """Workers claim queued jobs; job containers get throwaway LLM keys; usage is recorded."""
    have = _columns(conn, "jobs")
    for col, ddl in (
        ("action", "VARCHAR(16)"), ("action_arg", "TEXT"), ("claimed_by", "VARCHAR(64)"),
        ("heartbeat_at", "DOUBLE PRECISION"), ("cancel_requested", "BOOLEAN NOT NULL DEFAULT FALSE"),
    ):
        if col not in have:
            conn.execute(sa.text(f"ALTER TABLE jobs ADD COLUMN {col} {ddl}"))
    if conn.dialect.name == "postgresql" and "action_arg" not in have:
        conn.execute(sa.text("ALTER TABLE jobs ALTER COLUMN action_arg TYPE JSON USING action_arg::json"))
    job_keys.create(conn, checkfirst=True)
    usage.create(conn, checkfirst=True)


def _m6_budgets_and_audit(conn: sa.Connection) -> None:
    """Monthly budgets set by admins, and the audit log."""
    budgets.create(conn, checkfirst=True)
    audit.create(conn, checkfirst=True)
    existing = {ix["name"] for ix in sa.inspect(conn).get_indexes("usage")}
    for ix in usage.indexes:
        if ix.name not in existing:
            ix.create(conn)


def _m7_notifications_and_webhooks(conn: sa.Connection) -> None:
    """Slack / Teams notifications (an outbox), webhook deliveries, and people's preferences."""
    if "preferences" not in _columns(conn, "users"):
        conn.execute(sa.text("ALTER TABLE users ADD COLUMN preferences " + ("JSON" if conn.dialect.name == "postgresql" else "TEXT")))
    notifications.create(conn, checkfirst=True)
    webhook_deliveries.create(conn, checkfirst=True)


def _m8_webhook_body_hash(conn: sa.Connection) -> None:
    """Webhook deliveries are handled once per signed body, not only per (unsigned) delivery id."""
    if "body_sha" not in _columns(conn, "webhook_deliveries"):
        conn.execute(sa.text("ALTER TABLE webhook_deliveries ADD COLUMN body_sha VARCHAR(64)"))
    if "webhook_deliveries_body_once" not in {i["name"] for i in sa.inspect(conn).get_indexes("webhook_deliveries")}:
        conn.execute(sa.text("CREATE UNIQUE INDEX webhook_deliveries_body_once ON webhook_deliveries (source, body_sha)"))


def _m9_push_and_desktop(conn: sa.Connection) -> None:
    """Notifications to browsers and installed apps (Web Push), and the desktop app's sign-in."""
    push_subscriptions.create(conn, checkfirst=True)
    desktop_handoffs.create(conn, checkfirst=True)


MIGRATIONS: list[tuple[int, str, Callable[[sa.Connection], None]]] = [
    (1, "baseline", _m1_baseline),
    (2, "users_and_owners", _m2_users_and_owners),
    (3, "sign_in", _m3_sign_in),
    (4, "accounts", _m4_accounts),
    (5, "queue_and_usage", _m5_queue_and_usage),
    (6, "budgets_and_audit", _m6_budgets_and_audit),
    (7, "notifications_and_webhooks", _m7_notifications_and_webhooks),
    (8, "webhook_body_hash", _m8_webhook_body_hash),
    (9, "push_and_desktop", _m9_push_and_desktop),
]
LATEST = MIGRATIONS[-1][0]


def _seed(conn: sa.Connection) -> None:
    if conn.execute(sa.select(users.c.id).where(users.c.id == LOCAL_USER_ID)).first() is None:
        conn.execute(users.insert().values(id=LOCAL_USER_ID, email=None, name="You", is_group_admin=True, created_at=time.time()))


def migrate(engine: sa.Engine) -> int:
    """Create or upgrade the schema. Safe to call on every start; returns the schema version."""
    with engine.begin() as conn:
        if conn.dialect.name == "postgresql":
            conn.execute(sa.text("SELECT pg_advisory_xact_lock(727274)"))  # one migrator at a time
        insp = sa.inspect(conn)
        if not insp.has_table("schema_version"):
            if not insp.has_table("jobs"):  # brand new database
                metadata.create_all(conn)
                conn.execute(schema_version.insert().values(version=LATEST))
                _seed(conn)
                return LATEST
            schema_version.create(conn)  # a database from before versioned migrations
            conn.execute(schema_version.insert().values(version=0))
        current = conn.execute(sa.select(schema_version.c.version)).scalar_one()
        for version, _name, step in MIGRATIONS:
            if version > current:
                step(conn)
                conn.execute(schema_version.update().values(version=version))
                current = version
        _seed(conn)
        return current
