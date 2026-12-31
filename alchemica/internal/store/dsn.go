package store

import (
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/code-alchemica/alchemica/internal/paths"
)

// Database targets are read the way alchemica's first version (SQLAlchemy) read them, so an
// ALCHEMICA_DATABASE_URL that worked there works here:
//
//	/srv/alchemica.db, ~/alchemica.db        a SQLite file, written as is (~ is the home folder)
//	sqlite:///relative.db, sqlite:////abs.db  SQLAlchemy's SQLite URLs (sqlite+pysqlite:// too): the
//	                                          path is percent-decoded; ?timeout=N waits up to N
//	                                          seconds for a lock
//	postgresql://user:pass@host:5432/db?…    Postgres (postgres:// and postgresql+psycopg:// too),
//	                                          libpq settings in the query; ?host=a&host=b or
//	                                          ?host=a,b&port=p,q lists hosts to try in turn
//
// Errors never quote the URL, or any part of it that could hold a password.

// SQLAlchemy's URL grammar (sqlalchemy.engine.url._parse_url).
var dbURL = regexp.MustCompile(`^(?P<scheme>[\w+]+)://` +
	`(?:(?P<user>[^:/]*)(?::(?P<password>[^@]*))?@)?` +
	`(?:(?:\[(?P<ipv6>[^/?]+)\]|(?P<host>[^/:?]+))?(?::(?P<port>[^/?]*))?)?` +
	`(?:/(?P<db>[^?]*))?` +
	`(?:\?(?P<query>[^\n]*)(?s:\n.*)?)?$`) // like Python's ., the query stops at a line break

type parsedURL struct {
	scheme, user, password, host, port, db string
	hasPassword                            bool
	query                                  [][2]string // in order, decoded
}

func parseDBURL(target string) (*parsedURL, error) {
	m := dbURL.FindStringSubmatchIndex(target)
	if m == nil {
		return nil, errors.New("the database URL can't be read: write it as postgresql://user:password@host:5432/database, " +
			"or give a SQLite file's path")
	}
	get := func(name string) (string, bool) {
		i := dbURL.SubexpIndex(name)
		if m[2*i] < 0 {
			return "", false
		}
		return target[m[2*i]:m[2*i+1]], true
	}
	text := func(name string) string { v, _ := get(name); return v }
	password, hasPassword := get("password")
	u := &parsedURL{
		scheme: strings.ToLower(text("scheme")), user: unquote(text("user")), password: unquote(password), hasPassword: hasPassword,
		host: firstOf(text("ipv6"), text("host")), port: text("port"), db: unquote(text("db")),
	}
	// The grammar ends the password at its first @, so an @ written raw in a password pushes the
	// rest of it into the host, port or database name, none of which can hold one. Say so
	// without quoting any of them.
	if hasPassword && strings.Contains(text("host")+text("port")+text("db"), "@") {
		return nil, errors.New("the database URL has an @ in its password: write it as %40")
	}
	// as Python's parse_qsl: pairs split on &, + is a space, and pairs without a value are dropped
	for _, pair := range strings.Split(text("query"), "&") {
		if k, v, ok := strings.Cut(pair, "="); ok && v != "" {
			u.query = append(u.query, [2]string{unquotePlus(k), unquotePlus(v)})
		}
	}
	if u.port != "" {
		if _, err := strconv.Atoi(u.port); err != nil {
			return nil, errors.New("the database URL's port isn't a number")
		}
	}
	return u, nil
}

// values are the query's values for key, in order.
func (u *parsedURL) values(key string) []string {
	var out []string
	for _, kv := range u.query {
		if kv[0] == key {
			out = append(out, kv[1])
		}
	}
	return out
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// unquote decodes %XX the way Python's urllib.parse.unquote does: a % that doesn't start a valid
// escape stays as it is.
func unquote(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			n, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			b.WriteByte(byte(n))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unquotePlus(s string) string { return unquote(strings.ReplaceAll(s, "+", " ")) }

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// target is a database to open: the driver and its DSN, and for Postgres what stays out of the
// DSN (pgx prints DSNs in its errors) or that pgx can't read from one.
type target struct {
	driver, dsn    string
	password       *string // the URL's password, when it has a non-empty one
	tlsMin, tlsMax uint16  // ssl_min_protocol_version / ssl_max_protocol_version
}

// openDB opens a target. Postgres connections are configured from the parsed DSN, with the
// password set directly, so no error can print it.
func openDB(t *target) (*sql.DB, error) {
	if t.driver != "pgx" {
		return sql.Open(t.driver, t.dsn)
	}
	cfg, err := pgx.ParseConfig(t.dsn)
	if err != nil {
		var pce *pgconn.ParseConfigError
		if errors.As(err, &pce) && pce.Unwrap() != nil {
			err = pce.Unwrap()
		}
		return nil, fmt.Errorf("the database URL: %w", err)
	}
	if t.password != nil {
		cfg.Password = *t.password
	}
	bound := func(c *tls.Config) {
		if c == nil {
			return
		}
		if t.tlsMin != 0 {
			c.MinVersion = t.tlsMin
		}
		if t.tlsMax != 0 {
			c.MaxVersion = t.tlsMax
		}
	}
	bound(cfg.TLSConfig)
	for _, fb := range cfg.Fallbacks {
		bound(fb.TLSConfig)
	}
	return stdlib.OpenDB(*cfg), nil
}

func resolve(raw string) (*target, error) {
	raw = strings.TrimRight(raw, "\r\n") // a secret made from a file keeps its final line break
	scheme, _, isURL := strings.Cut(raw, "://")
	scheme = strings.ToLower(scheme)
	switch {
	case !isURL:
		if raw == ":memory:" {
			return nil, errors.New("alchemica needs a database file: an in-memory SQLite database would lose everything when it stops")
		}
		path, err := paths.Expand(raw)
		if err != nil {
			return nil, fmt.Errorf("the database path: %w", err)
		}
		return sqliteTarget(path, 10000)
	case scheme == "postgres" || scheme == "postgresql" || strings.HasPrefix(scheme, "postgresql+"):
		u, err := parseDBURL(raw)
		if err != nil {
			return nil, err
		}
		return u.pgxTarget()
	case scheme == "sqlite" || scheme == "sqlite+pysqlite":
		u, err := parseDBURL(raw)
		if err != nil {
			return nil, err
		}
		switch {
		case u.password != "":
			return nil, errors.New("a sqlite:// URL can't carry a password: alchemica doesn't open encrypted SQLite databases")
		case u.user != "" || u.host != "" || u.port != "":
			return nil, errors.New("a sqlite:// URL names a file, not a server: write sqlite:////absolute/path.db or sqlite:///relative.db")
		case u.db == "" || u.db == ":memory:":
			return nil, errors.New("alchemica needs a database file: an in-memory SQLite database would lose everything when it stops")
		}
		busy := 10000
		for _, kv := range u.query {
			switch kv[0] {
			case "timeout": // seconds, as Python's sqlite3.connect took it
				secs, err := strconv.ParseFloat(kv[1], 64)
				if err != nil || secs < 0 {
					return nil, fmt.Errorf("the database URL's timeout %q isn't a number of seconds", kv[1])
				}
				busy = int(secs * 1000)
			case "check_same_thread": // a Python sqlite3 detail
			default:
				return nil, fmt.Errorf("the database URL's %q setting isn't supported for SQLite (only timeout is)", kv[0])
			}
		}
		return sqliteTarget(u.db, busy)
	case strings.HasPrefix(scheme, "sqlite+"):
		return nil, fmt.Errorf("the database URL's driver %s:// isn't supported: use sqlite:// (alchemica doesn't open encrypted SQLite databases)", scheme)
	}
	return nil, fmt.Errorf("unsupported database URL %s://…: use a SQLite file's path or postgresql://", scheme)
}

func sqliteTarget(path string, busyMillis int) (*target, error) {
	if path == "" {
		return nil, errors.New("no database path")
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyMillis))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	// Transactions take the write lock when they begin. Otherwise two that read first and write
	// later would fail with "database is locked" instead of waiting their turn.
	q.Set("_txlock", "immediate")
	return &target{driver: "sqlite", dsn: sqliteURI(path) + "?" + q.Encode()}, nil
}

// sqliteURI writes path as a file: URI, in which ?, # and % mean something: a database under a
// folder named "dev#2" must not open a file called "dev" instead.
func sqliteURI(path string) string {
	return fileURI(filepath.ToSlash(path), filepath.VolumeName(path) != "")
}

func fileURI(p string, windowsVolume bool) string {
	switch {
	case strings.HasPrefix(p, "//"): // a UNC path (\\server\share\…): an empty authority, then the path
		p = "//" + p
	case windowsVolume && !strings.HasPrefix(p, "/"): // C:/… is written /C:/…
		p = "/" + p
	}
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(p)
}

// libpq settings a Python URL may carry that pgx doesn't know. pgx would send them to the server
// as settings, which refuses the connection.
var (
	libpqIgnored = []string{"keepalives", "keepalives_idle", "keepalives_interval", "keepalives_count", "tcp_user_timeout",
		"sslcompression", "gsslib", "gssdelegation"}
	libpqRefused = []string{"hostaddr", "requirepeer", "sslcrl", "sslcrldir", "sslkeylogfile"}
	tlsVersions  = map[string]uint16{"TLSv1": tls.VersionTLS10, "TLSv1.1": tls.VersionTLS11, "TLSv1.2": tls.VersionTLS12, "TLSv1.3": tls.VersionTLS13}
)

// hostsAndPorts reads the hosts to try from the query, as SQLAlchemy's psycopg dialect did
// (_split_multihost_from_url): ?host=a&host=b:5433, or ?host=a,b&port=5432,5433, or ?host=a:6543.
// host is "" when the query names none; port is "" when it sets none (a list of empty ports, as
// for ?host=a&host=b, is "," and means each host's default).
func (u *parsedURL) hostsAndPorts() (host, port string, err error) {
	hostVals, portVals := u.values("host"), u.values("port")
	var hosts, ports []string
	together := false // host:port written together
	switch {
	case len(hostVals) > 1:
		together = true
		for _, h := range hostVals {
			name, p, _ := strings.Cut(h, ":")
			if strings.Contains(p, ":") {
				return "", "", errors.New("the database URL's hosts can't be read: write ?host=a:5432&host=b:5432")
			}
			hosts, ports = append(hosts, name), append(ports, p)
		}
	case len(hostVals) == 1:
		hosts = strings.Split(hostVals[0], ",")
		if m := hostPort.FindStringSubmatch(hosts[0]); len(portVals) == 0 && len(hosts) == 1 && strings.Contains(hosts[0], ":") && m != nil {
			together = true
			hosts, ports = []string{m[1]}, []string{m[2]}
		}
	}
	if len(portVals) > 0 {
		if together {
			return "", "", errors.New(`the database URL mixes two ways of listing hosts: use "host=h1,h2&port=p1,p2" or "host=h1:p1&host=h2:p2"`)
		}
		ports = portVals
		if len(portVals) == 1 {
			ports = strings.Split(portVals[0], ",")
		}
	}
	for _, p := range ports {
		if _, err := strconv.Atoi(p); p != "" && err != nil {
			return "", "", errors.New("the database URL's ports aren't numbers")
		}
	}
	if len(ports) > 0 && ((hosts == nil && len(ports) > 1) || (hosts != nil && len(hosts) != len(ports) && (len(hosts) > 1 || len(ports) > 1))) {
		return "", "", errors.New("the database URL lists a different number of hosts and ports")
	}
	if hosts != nil && ports == nil {
		ports = make([]string, len(hosts))
	}
	return strings.Join(hosts, ","), strings.Join(ports, ","), nil
}

var hostPort = regexp.MustCompile(`^([a-zA-Z0-9\-.]*)(?::(\d*))?$`)

// pgxTarget is the URL as a keyword=value connection string, which carries any character in any
// value, plus what goes into the connection's config directly.
func (u *parsedURL) pgxTarget() (*target, error) {
	t := &target{driver: "pgx"}
	if u.hasPassword && u.password != "" { // as SQLAlchemy: an empty password means none (PGPASSWORD, .pgpass)
		pw := u.password
		t.password = &pw
	}
	settings := map[string]string{}
	var order []string
	set := func(k, v string) {
		if _, ok := settings[k]; !ok {
			order = append(order, k)
		}
		settings[k] = v
	}
	if u.host != "" {
		set("host", u.host)
	}
	if u.port != "" {
		set("port", u.port)
	}
	if u.user != "" {
		set("user", u.user)
	}
	if u.db != "" {
		set("dbname", u.db)
	}
	for _, kv := range u.query { // the query's settings override the URL's (opts.update in SQLAlchemy)
		k, v := kv[0], kv[1]
		switch {
		case k == "host" || k == "port": // below
		case k == "password": // kept out of the DSN like the URL's own
			pw := v
			t.password = &pw
		case slices.Contains(libpqIgnored, k):
		case k == "gssencmode":
			if v == "require" {
				return nil, errors.New("the database URL asks for gssencmode=require, which alchemica can't do: use sslmode instead")
			}
		case k == "load_balance_hosts":
			if v != "disable" {
				return nil, fmt.Errorf("the database URL's load_balance_hosts=%s isn't supported", v)
			}
		case k == "requiressl": // the old spelling of sslmode=require
			if v == "1" && u.values("sslmode") == nil {
				set("sslmode", "require")
			}
		case k == "fallback_application_name":
			if u.values("application_name") == nil && os.Getenv("PGAPPNAME") == "" {
				set("application_name", v)
			}
		case k == "ssl_min_protocol_version" || k == "ssl_max_protocol_version":
			ver, ok := tlsVersions[v]
			if !ok {
				return nil, fmt.Errorf("the database URL's %s=%s isn't a TLS version (TLSv1.2, TLSv1.3, …)", k, v)
			}
			if k == "ssl_min_protocol_version" {
				t.tlsMin = ver
			} else {
				t.tlsMax = ver
			}
		case slices.Contains(libpqRefused, k) || strings.HasPrefix(k, "oauth_"):
			return nil, fmt.Errorf("the database URL's %q setting isn't supported", k)
		default:
			set(k, v)
		}
	}
	host, port, err := u.hostsAndPorts()
	if err != nil {
		return nil, err
	}
	if host != "" {
		set("host", host)
	}
	if port != "" {
		set("port", port)
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		v := settings[k]
		if v == "" || strings.ContainsAny(v, " '\\\t\n\r\v\f") {
			v = "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
		}
		parts = append(parts, k+"="+v)
	}
	t.dsn = strings.Join(parts, " ")
	return t, nil
}
