package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// SchemaVersion is the schema this build creates and expects. Add a numbered step to migrations
// whenever a table or column is added.
const SchemaVersion = 1

// The baseline. {{id}} is an auto-incrementing primary key; JSON values are stored as TEXT.
const baseline = `
CREATE TABLE users (
    id VARCHAR(64) NOT NULL PRIMARY KEY,
    email VARCHAR(320) UNIQUE,
    name VARCHAR(200) NOT NULL DEFAULT '',
    is_group_admin BOOLEAN NOT NULL DEFAULT FALSE,
    created_at DOUBLE PRECISION NOT NULL,
    oidc_issuer VARCHAR(255),
    oidc_subject VARCHAR(255),
    last_login_at DOUBLE PRECISION,
    preferences TEXT
);
CREATE UNIQUE INDEX users_oidc ON users (oidc_issuer, oidc_subject);

CREATE TABLE sessions (
    id VARCHAR(64) NOT NULL PRIMARY KEY,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at DOUBLE PRECISION NOT NULL,
    expires_at DOUBLE PRECISION NOT NULL,
    last_seen_at DOUBLE PRECISION NOT NULL,
    user_agent VARCHAR(300) NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user ON sessions (user_id);

CREATE TABLE jobs (
    id VARCHAR(16) NOT NULL PRIMARY KEY,
    created_at DOUBLE PRECISION NOT NULL,
    updated_at DOUBLE PRECISION NOT NULL,
    source VARCHAR(16) NOT NULL,
    workspace VARCHAR(64) NOT NULL DEFAULT '',
    owner_id VARCHAR(64) NOT NULL DEFAULT 'local' REFERENCES users(id),
    ref TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    url TEXT NOT NULL DEFAULT '',
    repo TEXT,
    base_branch TEXT,
    branch TEXT,
    worktree TEXT,
    status VARCHAR(32) NOT NULL,
    stage VARCHAR(32),
    session_id TEXT,
    cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    turns INTEGER NOT NULL DEFAULT 0,
    checks TEXT,
    steps TEXT,
    pr_url TEXT,
    summary TEXT,
    error TEXT,
    spec TEXT NOT NULL,
    action VARCHAR(16),
    action_arg TEXT,
    claimed_by VARCHAR(64),
    heartbeat_at DOUBLE PRECISION,
    cancel_requested BOOLEAN NOT NULL DEFAULT FALSE
);
CREATE INDEX jobs_owner ON jobs (owner_id, created_at);
CREATE INDEX jobs_workspace ON jobs (workspace, created_at);

CREATE TABLE events (
    id {{id}},
    job_id VARCHAR(16) NOT NULL,
    ts DOUBLE PRECISION NOT NULL,
    type VARCHAR(64) NOT NULL,
    data TEXT NOT NULL
);
CREATE INDEX events_job ON events (job_id, id);

CREATE TABLE accounts (
    id VARCHAR(32) NOT NULL PRIMARY KEY,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider VARCHAR(16) NOT NULL,
    host VARCHAR(255) NOT NULL,
    external_id VARCHAR(255) NOT NULL,
    login VARCHAR(255) NOT NULL DEFAULT '',
    name VARCHAR(255) NOT NULL DEFAULT '',
    access_token TEXT NOT NULL,
    refresh_token TEXT,
    expires_at DOUBLE PRECISION,
    refresh_expires_at DOUBLE PRECISION,
    scopes TEXT NOT NULL DEFAULT '',
    sites TEXT,
    status VARCHAR(16) NOT NULL DEFAULT 'ok',
    created_at DOUBLE PRECISION NOT NULL,
    updated_at DOUBLE PRECISION NOT NULL,
    CONSTRAINT accounts_user_provider_host UNIQUE (user_id, provider, host)
);

CREATE TABLE job_keys (
    id VARCHAR(64) NOT NULL PRIMARY KEY,
    job_id VARCHAR(16) NOT NULL,
    user_id VARCHAR(64) NOT NULL,
    workspace VARCHAR(64) NOT NULL DEFAULT '',
    budget_usd DOUBLE PRECISION NOT NULL,
    spent_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    created_at DOUBLE PRECISION NOT NULL,
    revoked_at DOUBLE PRECISION
);
CREATE INDEX job_keys_job ON job_keys (job_id);

CREATE TABLE usage (
    id {{id}},
    job_id VARCHAR(16) NOT NULL,
    key_id VARCHAR(64) NOT NULL,
    user_id VARCHAR(64) NOT NULL,
    workspace VARCHAR(64) NOT NULL DEFAULT '',
    model VARCHAR(128) NOT NULL,
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens INTEGER NOT NULL DEFAULT 0,
    cost_usd DOUBLE PRECISION NOT NULL,
    at DOUBLE PRECISION NOT NULL
);
CREATE INDEX usage_job ON usage (job_id);
CREATE INDEX usage_user_at ON usage (user_id, at);
CREATE INDEX usage_workspace_at ON usage (workspace, at);
CREATE INDEX usage_at ON usage (at);

CREATE TABLE budgets (
    scope VARCHAR(100) NOT NULL PRIMARY KEY,
    monthly_usd DOUBLE PRECISION NOT NULL,
    updated_by VARCHAR(64) NOT NULL,
    updated_at DOUBLE PRECISION NOT NULL
);

CREATE TABLE audit (
    id {{id}},
    at DOUBLE PRECISION NOT NULL,
    actor_id VARCHAR(64),
    actor_email VARCHAR(320) NOT NULL DEFAULT '',
    action VARCHAR(64) NOT NULL,
    workspace VARCHAR(64) NOT NULL DEFAULT '',
    target VARCHAR(200) NOT NULL DEFAULT '',
    detail TEXT,
    ip VARCHAR(64) NOT NULL DEFAULT ''
);
CREATE INDEX audit_at ON audit (at);
CREATE INDEX audit_workspace_at ON audit (workspace, at);
CREATE INDEX audit_actor_at ON audit (actor_id, at);

CREATE TABLE notifications (
    id {{id}},
    created_at DOUBLE PRECISION NOT NULL,
    event VARCHAR(64) NOT NULL,
    channel VARCHAR(32) NOT NULL,
    target VARCHAR(200) NOT NULL,
    workspace VARCHAR(64) NOT NULL DEFAULT '',
    job_id VARCHAR(16) NOT NULL DEFAULT '',
    user_id VARCHAR(64) NOT NULL DEFAULT '',
    payload TEXT NOT NULL,
    status VARCHAR(16) NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at DOUBLE PRECISION NOT NULL,
    claimed_by VARCHAR(64),
    claimed_at DOUBLE PRECISION,
    sent_at DOUBLE PRECISION,
    last_error TEXT
);
CREATE INDEX notifications_due ON notifications (status, next_attempt_at);
CREATE INDEX notifications_created ON notifications (created_at);

CREATE TABLE webhook_deliveries (
    id {{id}},
    source VARCHAR(16) NOT NULL,
    delivery_id VARCHAR(128) NOT NULL,
    received_at DOUBLE PRECISION NOT NULL,
    event VARCHAR(64) NOT NULL DEFAULT '',
    workspace VARCHAR(64) NOT NULL DEFAULT '',
    ref VARCHAR(200) NOT NULL DEFAULT '',
    outcome VARCHAR(16) NOT NULL,
    owner_id VARCHAR(64) NOT NULL DEFAULT '',
    job_id VARCHAR(16) NOT NULL DEFAULT '',
    detail TEXT,
    body_sha VARCHAR(64)
);
CREATE UNIQUE INDEX webhook_deliveries_once ON webhook_deliveries (source, delivery_id);
CREATE UNIQUE INDEX webhook_deliveries_body_once ON webhook_deliveries (source, body_sha);
CREATE INDEX webhook_deliveries_received ON webhook_deliveries (received_at);

CREATE TABLE push_subscriptions (
    id {{id}},
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    endpoint VARCHAR(1000) NOT NULL,
    p256dh VARCHAR(200) NOT NULL,
    auth VARCHAR(100) NOT NULL,
    label VARCHAR(120) NOT NULL DEFAULT '',
    created_at DOUBLE PRECISION NOT NULL,
    last_used_at DOUBLE PRECISION
);
CREATE UNIQUE INDEX push_subscriptions_endpoint ON push_subscriptions (endpoint);
CREATE INDEX push_subscriptions_user ON push_subscriptions (user_id);

CREATE TABLE desktop_handoffs (
    code_hash VARCHAR(64) NOT NULL PRIMARY KEY,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    challenge VARCHAR(64) NOT NULL,
    expires_at DOUBLE PRECISION NOT NULL,
    used BOOLEAN NOT NULL DEFAULT FALSE
);
`

// migrations bring an existing database from one version to the next: migrations[0] takes a
// version-1 database to version 2, and so on. The baseline above is always the latest schema.
var migrations = []func(ctx context.Context, tx *sql.Tx, s *Store) error{}

func (s *Store) ddl(script string) []string {
	id := "INTEGER PRIMARY KEY AUTOINCREMENT"
	if s.postgres {
		id = "BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY"
	}
	var out []string
	for _, stmt := range strings.Split(strings.ReplaceAll(script, "{{id}}", id), ";") {
		if strings.TrimSpace(stmt) != "" {
			out = append(out, stmt)
		}
	}
	return out
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) tableExists(ctx context.Context, name string) (bool, error) {
	return s.hasTable(ctx, s.DB, name)
}

func (s *Store) hasTable(ctx context.Context, db queryRower, name string) (bool, error) {
	query := "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?"
	if s.postgres {
		query = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?"
	}
	var n int
	err := db.QueryRowContext(ctx, s.q(query), name).Scan(&n)
	return n > 0, err
}

// migrateLock is the Postgres advisory lock that lets one process at a time create or migrate the
// schema: a web server and a worker often start together. SQLite needs none, since its
// transactions take the write lock when they begin.
const migrateLock = 727274

// migrate creates the schema in an empty database, or brings an older one up to date, and makes
// sure the local user exists (personal mode runs as it, and jobs.owner_id defaults to it).
// Everything, the checks included, happens in one transaction, so processes starting together
// can't both decide the database is empty.
func (s *Store) migrate(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if s.postgres {
			if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", migrateLock); err != nil {
				return fmt.Errorf("waiting for the schema lock: %w", err)
			}
		}
		// schema_meta marks this version's databases. The Python version's have jobs and events
		// (and, after its first release, schema_version) but no schema_meta. If the Python version
		// once opened one of ours, it added its schema_version table: the database is still ours.
		exists, err := s.hasTable(ctx, tx, "schema_meta")
		if err != nil {
			return err
		}
		if !exists {
			for _, table := range []string{"schema_version", "jobs", "events"} {
				if legacy, err := s.hasTable(ctx, tx, table); err != nil {
					return err
				} else if legacy {
					return fmt.Errorf("this database was created by alchemica's earlier Python version, which this version can't read; " +
						"start with a new database (move the old alchemica.db aside, or point ALCHEMICA_DATABASE_URL at an empty database)")
				}
			}
			for _, stmt := range s.ddl(baseline) {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("creating the schema: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx, "CREATE TABLE schema_meta (version INTEGER NOT NULL)"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.q("INSERT INTO schema_meta (version) VALUES (?)"), SchemaVersion); err != nil {
				return err
			}
			return s.seed(ctx, tx)
		}
		var version int
		if err := tx.QueryRowContext(ctx, "SELECT version FROM schema_meta").Scan(&version); err != nil {
			return fmt.Errorf("reading the schema version: %w", err)
		}
		if version > SchemaVersion {
			return fmt.Errorf("this database is at schema version %d, newer than this alchemica understands (%d): upgrade alchemica", version, SchemaVersion)
		}
		if version < 1 {
			return fmt.Errorf("this database records schema version %d, which no alchemica wrote", version)
		}
		for v := version; v < SchemaVersion; v++ {
			if err := migrations[v-1](ctx, tx, s); err != nil {
				return fmt.Errorf("migrating the database from version %d: %w", v, err)
			}
		}
		if _, err := tx.ExecContext(ctx, s.q("UPDATE schema_meta SET version = ?"), SchemaVersion); err != nil {
			return err
		}
		return s.seed(ctx, tx)
	})
}

// seed adds the rows every database has: the local user.
func (s *Store) seed(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, s.q("INSERT INTO users (id, email, name, is_group_admin, created_at) VALUES (?, NULL, 'You', ?, ?) "+
		"ON CONFLICT (id) DO NOTHING"), LocalUserID, true, s.Now())
	return err
}
