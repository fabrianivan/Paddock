package store

import (
	"context"
	"crypto/tls"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Each runs a test on SQLite, and on Postgres too when ALCHEMICA_TEST_DATABASE_URL is set (each
// test then gets its own schema, dropped afterwards).
func Each(t *testing.T, fn func(t *testing.T, s *Store)) {
	t.Helper()
	eachTarget(t, func(t *testing.T, target string, _ *sql.DB) {
		s, err := Open(target)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		fn(t, s)
	})
}

// eachTarget hands fn an empty database to open (a SQLite file, then a Postgres schema), and a
// plain connection to it for setting the scene behind the store's back.
func eachTarget(t *testing.T, fn func(t *testing.T, target string, raw *sql.DB)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "alchemica.db")
		raw, err := sql.Open("sqlite", sqliteURI(path))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		fn(t, path, raw)
	})
	base := os.Getenv("ALCHEMICA_TEST_DATABASE_URL")
	if base == "" {
		return
	}
	t.Run("postgres", func(t *testing.T) {
		base := mustResolve(t, base)
		admin, err := openDB(base)
		if err != nil {
			t.Fatal(err)
		}
		schema := "t_" + strings.ToLower(strings.NewReplacer("/", "_", "#", "_", " ", "_").Replace(t.Name()))
		if len(schema) > 50 {
			schema = schema[:50]
		}
		schema = fmt.Sprintf("%s_%d", schema, os.Getpid())
		if _, err := admin.Exec(`CREATE SCHEMA "` + schema + `"`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			admin.Exec(`DROP SCHEMA "` + schema + `" CASCADE`)
			admin.Close()
		})
		sep := "?"
		if strings.Contains(os.Getenv("ALCHEMICA_TEST_DATABASE_URL"), "?") {
			sep = "&"
		}
		target := os.Getenv("ALCHEMICA_TEST_DATABASE_URL") + sep + "search_path=" + schema
		raw, err := openDB(mustResolve(t, target))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { raw.Close() })
		fn(t, target, raw)
	})
}

func TestSchemaAndUsers(t *testing.T) {
	Each(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		for _, table := range []string{"users", "sessions", "jobs", "events", "accounts", "job_keys", "usage", "budgets", "audit",
			"notifications", "webhook_deliveries", "push_subscriptions", "desktop_handoffs", "schema_meta"} {
			if ok, err := s.tableExists(ctx, table); err != nil || !ok {
				t.Errorf("table %s: exists=%v err=%v", table, ok, err)
			}
		}
		if u, err := s.GetUser(ctx, "nobody"); err != nil || u != nil {
			t.Fatalf("a missing user: %v %v", u, err)
		}
		// the local user is there from the start: personal mode runs as it, and jobs.owner_id defaults to it
		local, err := s.GetUser(ctx, LocalUserID)
		if err != nil || local == nil || local.Name != "You" || !local.IsGroupAdmin || local.Email != "" || local.CreatedAt <= 0 {
			t.Fatalf("local user: %+v %v", local, err)
		}
		s.Now = func() float64 { return 1_700_000_000.5 }
		// the local user's profile never changes; anyone else's is refreshed
		if again, _ := s.EnsureUser(ctx, LocalUserID, "x@y.z", "Someone", false); again.Name != "You" || again.Email != "" {
			t.Errorf("local user changed: %+v", again)
		}
		if u, _ := s.EnsureUser(ctx, "u1", "alice@alchemica.test", "Alice", false); u.CreatedAt != 1_700_000_000.5 || u.IsGroupAdmin {
			t.Errorf("new user: %+v", u)
		}
		if u, _ := s.EnsureUser(ctx, "u1", "alice@alchemica.test", "Alice A.", true); u.Name != "Alice A." || !u.IsGroupAdmin || u.LastLoginAt != nil {
			t.Errorf("refreshed user: %+v", u)
		}
		// a text key can't be NULL (SQLite allows that unless the column says NOT NULL)
		for _, stmt := range []string{"INSERT INTO users (id, name, created_at) VALUES (NULL, 'x', 1)", "INSERT INTO budgets (scope, monthly_usd, updated_at) VALUES (NULL, 1, 1)"} {
			if _, err := s.DB.Exec(stmt); err == nil {
				t.Errorf("a NULL key was accepted: %s", stmt)
			}
		}
		// emails are unique
		if _, err := s.EnsureUser(ctx, "u2", "alice@alchemica.test", "Other", false); !IsUnique(err) {
			t.Errorf("a duplicate email should be refused, got %v", err)
		}
	})
}

func TestReopenAndVersions(t *testing.T) {
	ctx := context.Background()
	eachTarget(t, func(t *testing.T, target string, raw *sql.DB) {
		s, err := Open(target)
		if err != nil {
			t.Fatal(err)
		}
		s.EnsureUser(ctx, "u1", "a@b.c", "A", false)
		s.Close()
		if !strings.Contains(target, "://") {
			target = "sqlite:///" + target // the URL spelling opens the same file
		}
		s, err = Open(target) // opening again keeps the data
		if err != nil {
			t.Fatal(err)
		}
		if u, _ := s.GetUser(ctx, "u1"); u == nil {
			t.Error("the user is gone after reopening")
		}
		s.Close()
		var rows int
		if err := raw.QueryRow("SELECT COUNT(*) FROM schema_meta").Scan(&rows); err != nil || rows != 1 {
			t.Errorf("schema_meta should hold one row: %d %v", rows, err)
		}
		raw.Exec(fmt.Sprintf("UPDATE schema_meta SET version = %d", SchemaVersion+1))
		if _, err := Open(target); err == nil || !strings.Contains(err.Error(), "newer than this alchemica") {
			t.Errorf("a newer database should be refused, got %v", err)
		}
	})
	// a database from the Python version is refused with a clear message, never half-read: one
	// with its schema_version table, and one from its first release, which had none
	for _, legacy := range []string{"CREATE TABLE schema_version (version INTEGER)", "CREATE TABLE jobs (id VARCHAR(16) PRIMARY KEY)"} {
		eachTarget(t, func(t *testing.T, target string, raw *sql.DB) {
			if _, err := raw.Exec(legacy); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(target); err == nil || !strings.Contains(err.Error(), "Python version") {
				t.Errorf("a legacy database should be refused, got %v", err)
			}
			if ok, _ := (&Store{DB: raw, postgres: strings.Contains(target, "://")}).tableExists(ctx, "users"); ok {
				t.Error("refusing a legacy database must leave it untouched")
			}
		})
	}
	// the Python version opening one of ours adds its schema_version table: it stays ours
	eachTarget(t, func(t *testing.T, target string, raw *sql.DB) {
		s, err := Open(target)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		raw.Exec("CREATE TABLE schema_version (version INTEGER NOT NULL)")
		raw.Exec("INSERT INTO schema_version (version) VALUES (9)")
		if s, err := Open(target); err != nil {
			t.Errorf("our database, after the Python version opened it: %v", err)
		} else {
			s.Close()
		}
	})
	if _, err := Open("mysql://x"); err == nil {
		t.Error("an unsupported URL should be refused")
	}
}

// A web server and a worker often start together on an empty database: exactly one of them
// creates the schema, and both start.
func TestConcurrentStart(t *testing.T) {
	eachTarget(t, func(t *testing.T, target string, raw *sql.DB) {
		const n = 4
		errs := make(chan error, n)
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s, err := Open(target)
				if err == nil {
					s.Close()
				}
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("a store starting alongside others: %v", err)
			}
		}
		var rows, locals int
		if err := raw.QueryRow("SELECT COUNT(*) FROM schema_meta").Scan(&rows); err != nil || rows != 1 {
			t.Errorf("schema_meta should hold one row: %d %v", rows, err)
		}
		if err := raw.QueryRow("SELECT COUNT(*) FROM users WHERE id = 'local'").Scan(&locals); err != nil || locals != 1 {
			t.Errorf("the local user should exist once: %d %v", locals, err)
		}
	})
}

// A database path may hold characters that a file: URI gives meanings to (Go's own test folders
// do: "TestX/sqlite#01").
func TestAwkwardPaths(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"dev#2", "what?", "100%", "x%23y", "a b", "ünï"} {
		parent := t.TempDir()
		path := filepath.Join(parent, name, "alchemica.db")
		s, err := Open(path)
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		s.EnsureUser(ctx, "u1", "a@b.c", "A", false)
		s.Close()
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%q: the database isn't where it was asked to be: %v", name, err)
		}
		if entries, _ := os.ReadDir(parent); len(entries) != 1 || entries[0].Name() != name {
			t.Errorf("%q: files appeared beside it: %v", name, entries)
		}
		s, err = Open("sqlite:///" + (&url.URL{Path: path}).EscapedPath()) // SQLAlchemy decodes the URL's path
		if err != nil {
			t.Fatalf("%q, reopened: %v", name, err)
		}
		if u, _ := s.GetUser(ctx, "u1"); u == nil {
			t.Errorf("%q: reopening found another database", name)
		}
		s.Close()
	}
}

func TestFileURI(t *testing.T) {
	for _, c := range []struct {
		path    string
		windows bool
		want    string
	}{
		{"/srv/alchemica.db", false, "file:/srv/alchemica.db"},
		{"/srv/dev#2/what?/100%/x.db", false, "file:/srv/dev%232/what%3F/100%25/x.db"},
		{"relative/x.db", false, "file:relative/x.db"},
		{"C:/Users/dev#2/alchemica.db", true, "file:/C:/Users/dev%232/alchemica.db"},
		{"//fileserver/home/dev/alchemica.db", true, "file:////fileserver/home/dev/alchemica.db"},
		{"//tmp/x.db", false, "file:////tmp/x.db"},
	} {
		if got := fileURI(c.path, c.windows); got != c.want {
			t.Errorf("fileURI(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

func mustResolve(t *testing.T, raw string) *target {
	t.Helper()
	tg, err := resolve(raw)
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

// Database URLs are read as SQLAlchemy read them for the Python version. The password never goes
// into the DSN: pgx prints DSNs in its errors.
func TestDatabaseURLs(t *testing.T) {
	t.Setenv("PGAPPNAME", "")
	for raw, want := range map[string]struct{ dsn, password string }{
		"postgresql+psycopg://alchemica:ab/cd+ef=@db:5432/alchemica":                                         {"host=db port=5432 user=alchemica dbname=alchemica", "ab/cd+ef="},
		"postgresql://u:p%40ss%zz@db/x?sslmode=require&connect_timeout=5":                                    {"host=db user=u dbname=x sslmode=require connect_timeout=5", "p@ss%zz"},
		"postgres://u:it's me@[::1]:5433/x":                                                                  {"host=::1 port=5433 user=u dbname=x", "it's me"},
		"postgresql://u:@db/x":                                                                               {"host=db user=u dbname=x", ""}, // empty: PGPASSWORD / .pgpass, as SQLAlchemy
		"postgresql://u:a%0Db%0Bc%0Cd@db/x?application_name=a%0Db":                                           {"host=db user=u dbname=x application_name='a\rb'", "a\rb\vc\fd"},
		"postgresql://db/x?gssencmode=disable&keepalives=1&keepalives_idle=30&fallback_application_name=alc": {"host=db dbname=x application_name=alc", ""},
		"postgresql://db/x?application_name=a&fallback_application_name=b":                                   {"host=db dbname=x application_name=a", ""},
		"postgresql://postgres@/alchemica?host=/var/run/postgresql&port=5439":                                {"user=postgres dbname=alchemica host=/var/run/postgresql port=5439", ""},
		"postgresql://db/x?requiressl=1":                                                                     {"host=db dbname=x sslmode=require", ""},
		"postgresql://u@db/x?password=from%20query":                                                          {"host=db user=u dbname=x", "from query"},
		// hosts to try in turn, as SQLAlchemy's psycopg dialect passed them to libpq
		"postgresql+psycopg://u:pw@/db?host=pg1&host=pg2":           {"user=u dbname=db host=pg1,pg2 port=,", "pw"},
		"postgresql+psycopg://u:pw@/db?host=pg1:5432&host=pg2:5433": {"user=u dbname=db host=pg1,pg2 port=5432,5433", "pw"},
		"postgresql+psycopg://u:pw@/db?host=pg1:6543":               {"user=u dbname=db host=pg1 port=6543", "pw"},
		"postgresql+psycopg://u:pw@/db?host=pg1,pg2&port=5432,5433": {"user=u dbname=db host=pg1,pg2 port=5432,5433", "pw"},
		"postgresql+psycopg://u:pw@main:5432/db?host=pg1":           {"host=pg1 port=5432 user=u dbname=db", "pw"},
		"postgresql+psycopg://u:pw@main:6000/db?host=pg1,pg2":       {"host=pg1,pg2 port=, user=u dbname=db", "pw"},
		"postgresql+psycopg://u:pw@/db?host=pg1:&host=pg2:5433":     {"user=u dbname=db host=pg1,pg2 port=,5433", "pw"},
	} {
		tg, err := resolve(raw)
		if err != nil || tg.driver != "pgx" || tg.dsn != want.dsn {
			var dsn string
			if tg != nil {
				dsn = tg.dsn
			}
			t.Errorf("%s:\n got  %q %v\n want %q", raw, dsn, err, want.dsn)
			continue
		}
		if got := ""; tg.password != nil {
			got = *tg.password
			if got != want.password {
				t.Errorf("%s: password %q, want %q", raw, got, want.password)
			}
		} else if want.password != "" {
			t.Errorf("%s: no password, want %q", raw, want.password)
		}
	}
	if tg := mustResolve(t, "postgresql://db/x?sslmode=require&ssl_min_protocol_version=TLSv1.3"); tg.tlsMin != tls.VersionTLS13 {
		t.Errorf("TLS minimum: %x", tg.tlsMin)
	}
	// URLs that can't be used are refused, and the error never shows the password, or the part
	// of it a raw @ pushes into the host, port or database name
	for _, raw := range []string{
		"postgresql://u:Fake/Pw+Ex@db:54x2/x", "postgresql://u:Fake/Pw@db/x?hostaddr=10.0.0.1", "postgresql://u:Fake/Pw@db/x?gssencmode=require",
		"postgresql://alice:s3cr@t:FakePass@localhost:1/app", "postgresql://alice:s3cr@tFakePass@localhost:1/app", "postgresql://alice:s3cr@t/FakePass@db/app",
		"postgresql+psycopg://u:Fake@/db?host=pg1&host=pg2&port=5432", "postgresql+psycopg://u:Fake@/db?host=a,b&port=1,2,3",
		"postgresql://u:Fake@db/x?ssl_min_protocol_version=SSLv3", "postgresql://u:Fake@db/x?oauth_issuer=x",
		"postgresql+psycopg://u:Fake@/db?port=1,2",
	} {
		if _, err := resolve(raw); err == nil || strings.Contains(err.Error(), "Fake") {
			t.Errorf("%s: %v", raw, err)
		}
	}
	// a configuration mistake pgx finds is reported without the connection string
	if _, err := openDB(mustResolve(t, "postgresql://u:it's%20FakeSecret@127.0.0.1:1/app?sslmode=verify-ful")); err == nil || strings.Contains(err.Error(), "Fake") {
		t.Errorf("pgx's error: %v", err)
	}
	// SQLite: plain paths as written (~ is the home folder); URLs as SQLAlchemy reads them
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for raw, want := range map[string]string{
		"~/team/alchemica.db":                            "file:" + filepath.ToSlash(home) + "/team/alchemica.db?",
		"sqlite:///" + home + "/my%20db/x.db?timeout=30": "file:" + filepath.ToSlash(home) + "/my db/x.db?",
		"sqlite+pysqlite:///" + home + "/y.db":           "file:" + filepath.ToSlash(home) + "/y.db?",
	} {
		tg, err := resolve(raw)
		if err != nil || !strings.HasPrefix(tg.dsn, want) {
			t.Errorf("%s: %+v %v", raw, tg, err)
		}
	}
	if tg := mustResolve(t, "sqlite:///"+home+"/x.db?timeout=2.5"); !strings.Contains(tg.dsn, "busy_timeout%282500%29") {
		t.Errorf("timeout: %s", tg.dsn)
	}
	for _, raw := range []string{"sqlite://", "sqlite:///:memory:", ":memory:", "sqlite:///x.db?isolation_level=foo", "sqlite://host/x.db", "mysql://x",
		"sqlite+pysqlcipher://:passphrase@/" + home + "/enc.db", "sqlite://:pw@/" + home + "/x.db", "~no-such-user-x9/alchemica.db"} {
		if _, err := resolve(raw); err == nil {
			t.Errorf("%s should be refused", raw)
		}
	}
}

// A secret made from a file keeps its final line break; SQLAlchemy ignored what followed a line
// break in the query.
func TestDatabaseURLWithALineBreak(t *testing.T) {
	for _, raw := range []string{"postgresql://u:pw@db/x?sslmode=require\n", "postgresql://u:pw@db/x?sslmode=require\r\n", "postgresql://u:pw@db/x\n",
		"postgresql://u:pw@db/x?sslmode=require\nignored=1"} {
		tg, err := resolve(raw)
		if err != nil || !strings.HasPrefix(tg.dsn, "host=db user=u dbname=x") || strings.Contains(tg.dsn, "ignored") || strings.Contains(tg.dsn, "\n") {
			t.Errorf("%q: %+v %v", raw, tg, err)
		}
	}
}
