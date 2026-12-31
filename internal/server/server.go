// Package server is alchemica's HTTP server: it serves the web app, the JSON API under /api,
// and live updates.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/principal"
	"github.com/code-alchemica/alchemica/internal/store"
	"github.com/code-alchemica/alchemica/internal/version"
	"github.com/code-alchemica/alchemica/internal/webapp"
)

// The web app loads nothing from elsewhere and runs no inline code, so the browser is told to
// refuse both.
const csp = "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; " +
	"object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

const (
	tokenCookie = "alchemica_token" // personal mode on a non-loopback address: the access token
	notBuilt    = "<!doctype html><meta charset=utf-8><title>alchemica</title><p style='font-family:sans-serif'>" +
		"This alchemica was built without its web app. To include it, build alchemica from a checkout of its source after running " +
		"<code>npm --prefix web ci &amp;&amp; npm --prefix web run build:go</code>.</p>"
)

// Server holds what the handlers need.
type Server struct {
	S     *config.Settings
	Store *store.Store
	Jobs  *pipeline.Manager
	Conns *conn.Factory // each person's Jira and GitHub clients (the jobs' own)
	// Principal, when set, decides who is asking (tests; group mode's sign-in arrives in P3).
	Principal func(r *http.Request) *principal.Principal

	files      fs.FS // the built web app
	built      bool
	embedded   bool     // the files are inside the binary, so their validators never change
	etags      sync.Map // web app file → its ETag, for embedded files
	group      bool
	publicHost string // the host of [group] public_url: requests arrive under it behind a reverse proxy
	local      *principal.Principal
	mux        *http.ServeMux
	cache      cache // each person's lists, per company, for a minute

	stopping chan struct{} // closed when the server stops: live streams end
	stopOnce sync.Once
}

// New builds the server for these settings, with jobs run by m.
func New(s *config.Settings, st *store.Store, m *pipeline.Manager) *Server {
	sv := &Server{S: s, Store: st, Jobs: m, Conns: m.Conns, group: s.Group.Enabled, local: principal.Local(s), mux: http.NewServeMux(),
		stopping: make(chan struct{})}
	sv.files, sv.built = webapp.FS()
	sv.embedded = webapp.Embedded()
	if sv.group {
		if u, err := url.Parse(s.Group.PublicURL); err == nil {
			sv.publicHost = strings.ToLower(u.Hostname()) // browsers send host names in lower case
		}
	}
	sv.routes()
	return sv
}

// StopStreams ends the live streams (the server is stopping: register it with
// http.Server.RegisterOnShutdown, since Shutdown waits for open requests).
func (sv *Server) StopStreams() { sv.stopOnce.Do(func() { close(sv.stopping) }) }

// Handler is the whole server, with the security headers every response carries.
func (sv *Server) Handler() http.Handler {
	accessLog := os.Getenv("ALCHEMICA_ACCESS_LOG")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", csp)
		if accessLog == "" {
			sv.mux.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		sv.mux.ServeHTTP(rec, r)
		line := fmt.Sprintf("%s %s → %d", r.Method, redactURL(r.URL), rec.status)
		if accessLog == "headers" { // for debugging what a browser really sends
			line += fmt.Sprintf(" host=%q %v", r.Host, redactHeaders(r.Header))
		}
		log.Print(line)
	})
}

// redactURL is a request's path and query with the access token (?token=…) blanked out: the log
// must not hand out what the token grants.
func redactURL(u *url.URL) string {
	out := u.EscapedPath()
	if u.RawQuery == "" {
		return out
	}
	pairs := strings.Split(u.RawQuery, "&")
	for i, pair := range pairs {
		if k, _, _ := strings.Cut(pair, "="); strings.EqualFold(unescape(k), "token") {
			pairs[i] = "token=REDACTED"
		}
	}
	return out + "?" + strings.Join(pairs, "&")
}

func unescape(s string) string {
	if out, err := url.QueryUnescape(s); err == nil {
		return out
	}
	return s
}

// redactHeaders blanks the headers that carry credentials, and the token in a Referer.
func redactHeaders(h http.Header) http.Header {
	out := h.Clone()
	for _, name := range []string{"Cookie", "Authorization", "Proxy-Authorization"} {
		if out.Get(name) != "" {
			out.Set(name, "REDACTED")
		}
	}
	if ref, err := url.Parse(out.Get("Referer")); err == nil && ref.RawQuery != "" {
		path := redactURL(ref)
		ref.Path, ref.RawPath, ref.RawQuery = "", "", ""
		out.Set("Referer", ref.String()+path)
	}
	return out
}

// statusRecorder remembers the status a handler wrote, for the access log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// Flush lets streamed responses (live updates) pass through the recorder.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sv *Server) routes() {
	m := sv.mux
	// pages: the web app routes /, /jobs/<id>, /settings and /admin/<tab> itself
	m.HandleFunc("GET /{$}", sv.index)
	m.HandleFunc("GET /jobs/{id}", sv.page(false))
	m.HandleFunc("GET /settings", sv.page(false))
	m.HandleFunc("GET /admin", sv.page(true))
	m.HandleFunc("GET /admin/{tab}", sv.page(true))
	// the installable app: these live at the site's root (a service worker covers only the path
	// it's served from, and iPhones look for /apple-touch-icon.png)
	m.HandleFunc("GET /sw.js", sv.rootFile("sw.js", "text/javascript; charset=utf-8"))
	m.HandleFunc("GET /manifest.webmanifest", sv.rootFile("manifest.webmanifest", "application/manifest+json"))
	m.HandleFunc("GET /apple-touch-icon.png", sv.rootFile("icons/apple-touch-icon.png", "image/png"))
	m.HandleFunc("GET /static/app/", sv.static)

	// the API: every route passes the guard; all but health need someone signed in. (Health is
	// for health checks and uptime monitors. The Python version also showed /api/steps, with every
	// step's command, to anyone; here it needs a sign-in.)
	m.HandleFunc("GET /api/health", sv.open(sv.health))
	m.HandleFunc("GET /api/config", sv.api(sv.config))
	m.HandleFunc("GET /api/me", sv.api(sv.me))
	m.HandleFunc("GET /api/workspaces", sv.api(sv.workspaces))
	m.HandleFunc("GET /api/steps", sv.api(sv.steps))
	m.HandleFunc("GET /api/work/jira", sv.api(sv.workJira))
	m.HandleFunc("GET /api/work/github/issues", sv.api(sv.workIssues))
	m.HandleFunc("GET /api/work/github/prs", sv.api(sv.workPRs))
	m.HandleFunc("GET /api/work/github/reviews", sv.api(sv.workReviews))
	m.HandleFunc("GET /api/jobs", sv.api(sv.listJobs))
	m.HandleFunc("POST /api/jobs", sv.api(sv.createJob))
	m.HandleFunc("GET /api/jobs/{id}", sv.api(sv.getJob))
	m.HandleFunc("GET /api/jobs/{id}/diff", sv.api(sv.jobDiff))
	m.HandleFunc("GET /api/jobs/{id}/steps", sv.api(sv.jobSteps))
	m.HandleFunc("POST /api/jobs/{id}/steps/{name}", sv.api(sv.runStep))
	m.HandleFunc("POST /api/jobs/{id}/cancel", sv.api(sv.cancel))
	m.HandleFunc("POST /api/jobs/{id}/approve", sv.api(sv.approve))
	m.HandleFunc("POST /api/jobs/{id}/retry", sv.api(sv.retry))
	m.HandleFunc("POST /api/jobs/{id}/message", sv.api(sv.message))
	m.HandleFunc("GET /api/jobs/{id}/stream", sv.api(sv.jobStream))
	m.HandleFunc("GET /api/stream", sv.api(sv.allStream))
	m.HandleFunc("POST /api/command", sv.api(sv.command))
	// FastAPI's generated /api/docs and /openapi.json aren't carried over: Go has no generator, and
	// the Python version served both past the access token, with the CSP turned off.
	m.HandleFunc("/", sv.notFound)
}

// methodsAt lists the methods a real route serves at u's path (HEAD along with GET). The catch-all
// doesn't count, and with exact neither does a subtree such as /static/app/.
func (sv *Server) methodsAt(r *http.Request, u *url.URL, exact bool) []string {
	var out []string
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		probe := r.Clone(r.Context())
		probe.Method, probe.URL = m, u
		if _, pattern := sv.mux.Handler(probe); pattern == "" || pattern == "/" || (exact && strings.HasSuffix(pattern, "/")) {
			continue
		}
		out = append(out, m)
		if m == http.MethodGet {
			out = append(out, http.MethodHead)
		}
	}
	return out
}

// notFound answers what nothing else serves, as the Python version (Starlette) did: a known path
// with a trailing slash (/settings/) is sent on to the path without it, a known path asked for
// with the wrong method is a 405 naming the right ones, and anything else is a 404.
func (sv *Server) notFound(w http.ResponseWriter, r *http.Request) {
	if p := r.URL.EscapedPath(); len(p) > 1 && strings.HasSuffix(p, "/") {
		trimmed := strings.TrimRight(p, "/")
		u := &url.URL{Path: strings.TrimRight(r.URL.Path, "/"), RawPath: trimmed}
		if strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, "//") && len(sv.methodsAt(r, u, true)) > 0 {
			if r.URL.RawQuery != "" {
				trimmed += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, trimmed, http.StatusTemporaryRedirect)
			return
		}
	}
	if allowed := sv.methodsAt(r, r.URL, false); len(allowed) > 0 {
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		fail(w, http.StatusMethodNotAllowed, "Method Not Allowed")
		return
	}
	fail(w, http.StatusNotFound, "Not Found")
}

// ---- responses ---------------------------------------------------------------------------------

// writeJSON encodes before it answers, so a value that can't be encoded is a clean 500, not a
// 200 with an empty body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		log.Printf("alchemica: encoding a response: %v", err)
		status, body = http.StatusInternalServerError, []byte(`{"detail":"Internal Server Error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// finite is f, or nil (null) when it's infinite: JSON has no infinity, and the Python version sent
// null for it (a budget of inf, say).
func finite(f float64) any {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return nil
	}
	return f
}

// fail answers with {"detail": …}, the shape the web app reads refusals from.
func fail(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Cookie")
}

// ---- who is asking, and may they ------------------------------------------------------------------

func isLoopback(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1", "[::1]":
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

func sameSecret(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// cookieValue is what the access cookie holds: a digest of the token rather than the token, since
// a cookie can't carry every character a pinned ALCHEMICA_SERVER_TOKEN may have (" ; \ spaces).
func cookieValue(token string) string {
	sum := sha256.Sum256([]byte("alchemica access cookie\x00" + token))
	return hex.EncodeToString(sum[:])
}

// queryToken is the ?token= of the link `alchemica serve` prints. Only & separates pairs, as for
// the Python version: a ; belongs to the token.
func queryToken(r *http.Request) string {
	for _, pair := range strings.Split(r.URL.RawQuery, "&") {
		if k, v, ok := strings.Cut(pair, "="); ok && k == "token" {
			return unescape(v)
		}
	}
	return ""
}

func (sv *Server) tokenOK(r *http.Request) bool {
	if c, err := r.Cookie(tokenCookie); err == nil && sameSecret(c.Value, cookieValue(sv.S.ServerToken)) {
		return true
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return sameSecret(strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")), sv.S.ServerToken)
	}
	return false
}

// guard refuses requests that shouldn't reach the API at all. It reports whether to go on.
func (sv *Server) guard(w http.ResponseWriter, r *http.Request) bool {
	// DNS-rebinding protection: on loopback, only answer to loopback host names.
	host := strings.ToLower(hostOnly(r.Host))
	if isLoopback(sv.S.ServerHost) && host != "" && !isLoopback(host) && host != sv.publicHost {
		fail(w, http.StatusForbidden, "Host not allowed")
		return false
	}
	if sv.S.ServerToken != "" && !sv.group && !sv.tokenOK(r) { // group mode authenticates with SSO sessions instead
		fail(w, http.StatusUnauthorized, "Unauthorized")
		return false
	}
	// CSRF protection: state-changing calls must carry a custom header (which forces a CORS preflight).
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		if r.Header.Get("X-Alchemica") != "1" {
			fail(w, http.StatusForbidden, "Missing X-Alchemica header")
			return false
		}
	}
	return true
}

// who returns the person behind the request, or nil if nobody is signed in.
func (sv *Server) who(r *http.Request) *principal.Principal {
	if sv.Principal != nil {
		return sv.Principal(r)
	}
	if !sv.group {
		return sv.local
	}
	return nil // group mode: sessions arrive with the sign-in port (P3)
}

type apiHandler func(w http.ResponseWriter, r *http.Request, p *principal.Principal)

// open serves an API route that needs no one signed in (p may be nil); it still passes the guard.
func (sv *Server) open(h apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sv.guard(w, r) {
			h(w, r, sv.who(r))
		}
	}
}

func (sv *Server) api(h apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !sv.guard(w, r) {
			return
		}
		p := sv.who(r)
		if p == nil {
			fail(w, http.StatusUnauthorized, "Sign in required")
			return
		}
		h(w, r, p)
	}
}

// ---- pages -----------------------------------------------------------------------------------------

// hasApp reports whether there is a web app to serve. A build served from disk
// (ALCHEMICA_WEB_DIR) may appear or vanish while the server runs, so it's looked at every time.
func (sv *Server) hasApp() bool {
	if sv.embedded {
		return sv.built
	}
	_, err := fs.Stat(sv.files, "index.html")
	return err == nil
}

// notBuiltPage says the web app's page (index.html, or login.html) isn't there, and how to fix it.
func (sv *Server) notBuiltPage(w http.ResponseWriter, missing string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	msg := notBuilt
	if !sv.embedded {
		// npm --prefix runs the build inside web/, so the folder is given as an absolute path
		dir, err := filepath.Abs(os.Getenv("ALCHEMICA_WEB_DIR"))
		if err != nil {
			dir = os.Getenv("ALCHEMICA_WEB_DIR")
		}
		quoted := "'" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
		msg = "<!doctype html><meta charset=utf-8><title>alchemica</title><p style='font-family:sans-serif'>" +
			"ALCHEMICA_WEB_DIR has no " + missing + " yet: build the web app into it " +
			"(<code>npm --prefix web run build -- --outDir " + html.EscapeString(quoted) + "</code>), then reload.</p>"
	}
	w.Write([]byte(msg))
}

func (sv *Server) appPage(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	if !sv.hasApp() {
		sv.notBuiltPage(w, "index.html")
		return
	}
	sv.serveFile(w, r, "index.html")
}

// mediaTypes are the types of the web app's files. Go's own table lacks some of them (fonts, the
// manifest) and the system's differs from machine to machine, so the server relies on neither.
var mediaTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".json": "application/json", ".map": "application/json",
	".webmanifest": "application/manifest+json", ".svg": "image/svg+xml", ".png": "image/png",
	".ico": "image/x-icon", ".webp": "image/webp", ".woff2": "font/woff2", ".woff": "font/woff",
	".txt": "text/plain; charset=utf-8",
}

// serveFile sends one of the web app's files with its type and a validator, so a browser that
// revalidates a no-cache file (sw.js, the manifest, …) gets a 304 instead of the whole file again.
// A type the caller already set wins.
func (sv *Server) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	h := w.Header()
	if t, ok := mediaTypes[strings.ToLower(path.Ext(name))]; ok && h.Get("Content-Type") == "" {
		h.Set("Content-Type", t)
	}
	if tag := sv.etag(name); tag != "" {
		h.Set("ETag", tag)
	}
	// ServeContent answers ranges and revalidation like a file server, without a file server's
	// rules about the URL (which would send /jobs/index.html to ./ and refuse a ".." in a job id)
	f, err := sv.files.Open(name)
	if err != nil {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	content, ok := f.(io.ReadSeeker)
	if !ok {
		raw, err := io.ReadAll(f)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		content = bytes.NewReader(raw)
	}
	http.ServeContent(w, r, name, st.ModTime(), content)
}

// etag is a hash of the file's content: embedded files carry no modification time to go by.
func (sv *Server) etag(name string) string {
	if tag, ok := sv.etags.Load(name); ok {
		return tag.(string)
	}
	raw, err := fs.ReadFile(sv.files, name)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	tag := `"` + hex.EncodeToString(sum[:12]) + `"`
	if sv.embedded {
		sv.etags.Store(name, tag)
	}
	return tag
}

// loginPage is the sign-in page: the server fills in the title, the button's label and any error
// (as text only).
func (sv *Server) loginPage(w http.ResponseWriter, errText string, status int) {
	noStore(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	raw, err := fs.ReadFile(sv.files, "login.html")
	if err != nil {
		sv.notBuiltPage(w, "login.html")
		return
	}
	hidden := "hidden"
	if errText != "" {
		hidden = ""
	}
	page := strings.NewReplacer(
		"{{title}}", html.EscapeString(sv.S.Title),
		"{{label}}", html.EscapeString(sv.S.Group.OIDC.Label),
		"{{error}}", html.EscapeString(errText),
		"{{error_hidden}}", hidden,
	).Replace(string(raw))
	w.WriteHeader(status)
	w.Write([]byte(page))
}

func (sv *Server) index(w http.ResponseWriter, r *http.Request) {
	if sv.group { // what "/" shows depends on who is signed in: never let a browser cache it
		if sv.who(r) == nil {
			sv.loginPage(w, "", http.StatusOK)
			return
		}
		sv.appPage(w, r)
		return
	}
	if sv.S.ServerToken != "" {
		if token := queryToken(r); token != "" && sameSecret(token, sv.S.ServerToken) {
			http.SetCookie(w, &http.Cookie{Name: tokenCookie, Value: cookieValue(token), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		} else if !sv.tokenOK(r) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte("<p style='font-family:sans-serif'>alchemica: open the link printed by <code>alchemica serve</code> (it carries the access token).</p>"))
			return
		}
	}
	sv.appPage(w, r)
}

// page serves the web app for one of its inner routes, to people who may open it.
func (sv *Server) page(adminsOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sv.group {
			p := sv.who(r)
			if p == nil { // next= carries the page as Python's quote() did: escaped, slashes kept
				http.Redirect(w, r, "/auth/login?next="+strings.ReplaceAll(url.QueryEscape(r.URL.Path), "%2F", "/"), http.StatusFound)
				return
			}
			if adminsOnly && !p.IsAdmin() {
				http.Redirect(w, r, "/", http.StatusFound)
				return
			}
			sv.appPage(w, r)
			return
		}
		if sv.S.ServerToken != "" && !sv.tokenOK(r) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		sv.appPage(w, r)
	}
}

func (sv *Server) rootFile(name, mediaType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := fs.Stat(sv.files, name); err != nil {
			fail(w, http.StatusNotFound, "Not Found")
			return
		}
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Cache-Control", "no-cache")
		sv.serveFile(w, r, name)
	}
}

func (sv *Server) static(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/static/app/")
	if st, err := fs.Stat(sv.files, name); name == "" || !fs.ValidPath(name) || err != nil || st.IsDir() {
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	// the app's built files carry a content hash in their names: they never change
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	sv.serveFile(w, r, name)
}

// ---- API: identity and config ---------------------------------------------------------------------

func (sv *Server) mode() string {
	if sv.group {
		return "group"
	}
	return "personal"
}

// health also names the web app's build: an open page compares it with its own to offer a reload.
func (sv *Server) health(w http.ResponseWriter, _ *http.Request, _ *principal.Principal) {
	app := ""
	if raw, err := fs.ReadFile(sv.files, "build.json"); err == nil {
		var b struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &b) == nil {
			app = b.ID
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": version.Version, "app": app})
}

func (sv *Server) publicWorkspaces(p *principal.Principal) []map[string]any {
	out := []map[string]any{}
	for _, ws := range p.VisibleWorkspaces(sv.S) {
		out = append(out, ws.Public())
	}
	return out
}

func (sv *Server) config(w http.ResponseWriter, _ *http.Request, p *principal.Principal) {
	a := sv.S.Agent
	var sessionDays, configPath any
	if sv.group {
		sessionDays = sv.S.Group.SessionDays
	}
	if sv.S.ConfigPath != "" && p.IsGroupAdmin {
		configPath = sv.S.ConfigPath
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title": sv.S.Title, "mode": sv.mode(), "version": version.Version,
		"workspaces":   sv.publicWorkspaces(p),
		"auto_publish": sv.S.AutoPublish,
		"draft_pr":     sv.S.DraftPR,
		// backend is "agent" (the Python version's "claude") or "dry-run"; provider is new
		"agent":               map[string]any{"backend": a.Backend, "provider": a.Provider, "model": a.Model, "effort": a.Effort, "max_budget_usd": finite(a.MaxBudgetUSD)},
		"steps":               sv.S.Steps.Describe(),
		"max_concurrent_jobs": sv.S.MaxConcurrentJobs,
		"session_days":        sessionDays,
		"config_path":         configPath,
	})
}

func (sv *Server) me(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	refresh, ok := boolParam(w, r, "refresh", false)
	if !ok {
		return
	}
	c := sv.Conns.ForUser(p.UserID)
	visible := p.VisibleWorkspaces(sv.S)
	entries := make([]map[string]any, len(visible))
	var wg sync.WaitGroup
	for i, ws := range visible {
		wg.Add(1)
		go func() { // each company's sites side by side: one slow site doesn't hold up the rest
			defer wg.Done()
			// who you are on this company's Jira and GitHub
			entry := map[string]any{"jira": nil, "github": nil}
			errs := map[string]string{}
			if jc := c.Jira[ws.ID]; jc != nil {
				if v, err := sv.cache.get(r.Context(), p.UserID, "me.jira", ws.ID, refresh, meTTL, func(ctx context.Context) (any, error) { return jc.Myself(ctx) }); err != nil {
					errs["jira"] = err.Error()
				} else {
					entry["jira"] = v
				}
			}
			if gh := c.GitHub[ws.ID]; gh != nil {
				if v, err := sv.cache.get(r.Context(), p.UserID, "me.gh", ws.ID, refresh, meTTL, func(ctx context.Context) (any, error) { return gh.Viewer(ctx) }); err != nil {
					errs["github"] = err.Error()
				} else {
					entry["github"] = v
				}
			}
			entry["errors"] = errs
			entries[i] = entry
		}()
	}
	wg.Wait()
	workspaces := map[string]any{}
	for i, ws := range visible {
		workspaces[ws.ID] = entries[i]
	}
	var signInWith any
	if sv.group {
		signInWith = sv.S.Group.OIDC.Label
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"title": sv.S.Title, "mode": sv.mode(), "user": p.Describe(), "workspaces": workspaces,
		"is_admin": p.IsAdmin(), "sign_in_with": signInWith, "budgets": []any{}, // budgets arrive with group mode (P3)
	})
}

func (sv *Server) workspaces(w http.ResponseWriter, _ *http.Request, p *principal.Principal) {
	writeJSON(w, http.StatusOK, sv.publicWorkspaces(p))
}

func (sv *Server) steps(w http.ResponseWriter, _ *http.Request, _ *principal.Principal) {
	writeJSON(w, http.StatusOK, sv.S.Steps.Describe())
}
