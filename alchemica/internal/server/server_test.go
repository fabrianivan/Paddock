package server

import (
	"bytes"
	"encoding/json"
	"html"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/contract"
	"github.com/code-alchemica/alchemica/internal/demo"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/steps"
	"github.com/code-alchemica/alchemica/internal/store"
	"github.com/code-alchemica/alchemica/internal/version"
)

// webApp stands in for the built web app (web/ → internal/webapp/dist), so these tests never
// depend on a Node build. The sign-in page is the real template.
func webApp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	login, err := os.ReadFile(filepath.Join("..", "..", "web", "login.html"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"index.html":                 `<!doctype html><div id="root"></div><script type="module" src="/static/app/assets/app-1a2b3c.js"></script>`,
		"login.html":                 string(login),
		"sw.js":                      "// service worker",
		"manifest.webmanifest":       `{"name": "alchemica"}`,
		"build.json":                 `{"id": "build-42"}`,
		"icons/apple-touch-icon.png": "png",
		"assets/app-1a2b3c.js":       "console.log(1)",
		"assets/styles-9f8e7d.css":   "body{}",
		"assets/inter-5d6e7f.woff2":  "wOF2 font",
		"offline.html":               "<p>offline</p>",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ALCHEMICA_WEB_DIR", dir)
	return dir
}

// twoCompanies is a personal-mode setup like the demo's: two companies, repo rules, custom steps.
func twoCompanies(t *testing.T) *config.Settings {
	t.Helper()
	s := config.New()
	s.Title, s.Home = "Alchemica Group", t.TempDir()
	s.Agent.Backend = "dry-run"
	alch := config.NewWorkspace("alchemica")
	alch.Name, alch.Org, alch.JiraBaseURL, alch.JiraToken, alch.GitHubToken = "Code Alchemica", "code-alchemica", "https://code-alchemica.atlassian.net", "x", "x"
	alch.Repos = []*config.RepoRule{{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}, TestCommand: new("npm test")}}
	acme := config.NewWorkspace("acme")
	acme.Name, acme.Org = "Acme Logistics", "acme-logistics"
	s.Workspaces = []*config.Workspace{alch, acme}
	for i, ws := range s.Workspaces {
		ws.Color = config.Palette[i]
	}
	lint := &steps.Step{Name: "lint", Kind: steps.KindCmd, Cmd: "npm run lint"}
	notes := &steps.Step{Name: "changelog", Kind: steps.KindLLM, Message: "Add a CHANGELOG entry for {key}."}
	if err := s.Steps.Add(lint, lint.Then(notes)); err != nil {
		t.Fatal(err)
	}
	return s
}

func newServer(t *testing.T, s *config.Settings) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "alchemica.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m, err := pipeline.New(s, st, conn.NewFactory(s, nil, demo.Transports())) // the demo's Jira and GitHub, never the real ones
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	return New(s, st, m)
}

type reply struct {
	*httptest.ResponseRecorder
}

func (r reply) json(t *testing.T) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
		t.Fatalf("not JSON (%d): %s", r.Code, r.Body.String())
	}
	return v
}

// do sends a request as a browser on this machine would (Host: localhost), unless headers say otherwise.
func do(sv *Server, method, target string, headers ...string) reply {
	req := httptest.NewRequest(method, target, nil)
	req.Host = "localhost:21312"
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i] == "Host" {
			req.Host = headers[i+1]
		} else {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	w := httptest.NewRecorder()
	sv.Handler().ServeHTTP(w, req)
	return reply{w}
}

func TestPagesAndSecurityHeaders(t *testing.T) {
	webApp(t)
	sv := newServer(t, twoCompanies(t))
	for _, path := range []string{"/", "/jobs/3fa2b1c9", "/settings", "/admin", "/admin/people"} {
		r := do(sv, "GET", path)
		if r.Code != 200 || !strings.Contains(r.Body.String(), `id="root"`) || r.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d cache=%q", path, r.Code, r.Header().Get("Cache-Control"))
		}
	}
	page := do(sv, "GET", "/")
	policy := page.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "script-src 'self'") || !strings.Contains(policy, "frame-ancestors 'none'") || strings.Contains(policy, "unsafe-inline") {
		t.Errorf("CSP: %q", policy)
	}
	if page.Header().Get("X-Frame-Options") != "DENY" || page.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("frame and sniffing headers")
	}
	if got := do(sv, "GET", "/api/health").Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy on the API: %q", got)
	}
	if r := do(sv, "GET", "/nope"); r.Code != 404 {
		t.Errorf("an unknown page: %d", r.Code)
	}
}

func TestStaticFiles(t *testing.T) {
	webApp(t)
	sv := newServer(t, twoCompanies(t))
	// built files carry a content hash in their names, so browsers may keep them forever
	if r := do(sv, "GET", "/static/app/assets/app-1a2b3c.js"); r.Code != 200 || r.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("asset: %d %q", r.Code, r.Header().Get("Cache-Control"))
	}
	if r := do(sv, "GET", "/static/app/build.json"); r.Code != 200 || r.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("build.json: %d %q", r.Code, r.Header().Get("Cache-Control"))
	}
	for _, path := range []string{"/static/app/assets/missing.js", "/static/app/", "/static/app/assets/", "/static/app/%2e%2e/%2e%2e/go.mod", "/static/app/assets/..%2f..%2fsw.js"} {
		if r := do(sv, "GET", path); r.Code != 404 || r.Header().Get("Cache-Control") == "public, max-age=31536000, immutable" {
			t.Errorf("%s: %d", path, r.Code)
		}
	}
	for path, mediaType := range map[string]string{"/sw.js": "text/javascript; charset=utf-8", "/manifest.webmanifest": "application/manifest+json", "/apple-touch-icon.png": "image/png"} {
		r := do(sv, "GET", path)
		if r.Code != 200 || r.Header().Get("Content-Type") != mediaType || r.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: %d %q", path, r.Code, r.Header().Get("Content-Type"))
		}
	}
	// types come from the server's own table, not from whatever this machine's MIME files say
	for path, mediaType := range map[string]string{
		"/static/app/assets/app-1a2b3c.js":      "text/javascript; charset=utf-8",
		"/static/app/assets/styles-9f8e7d.css":  "text/css; charset=utf-8",
		"/static/app/assets/inter-5d6e7f.woff2": "font/woff2",
		"/static/app/offline.html":              "text/html; charset=utf-8",
		"/static/app/build.json":                "application/json",
	} {
		if got := do(sv, "GET", path).Header().Get("Content-Type"); got != mediaType {
			t.Errorf("%s: %q, want %q", path, got, mediaType)
		}
	}
}

// A browser revalidates no-cache files (the service worker above all, which it checks on every
// visit): an unchanged file costs a 304, not the whole file.
func TestRevalidation(t *testing.T) {
	dir := webApp(t)
	sv := newServer(t, twoCompanies(t))
	first := do(sv, "GET", "/sw.js")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || !strings.HasPrefix(tag, `"`) || len(tag) < 10 {
		t.Fatalf("/sw.js: %d ETag %q", first.Code, tag)
	}
	if r := do(sv, "GET", "/sw.js", "If-None-Match", tag, "Service-Worker", "script"); r.Code != 304 || r.Body.Len() != 0 {
		t.Errorf("an unchanged service worker: %d (%d bytes)", r.Code, r.Body.Len())
	}
	if r := do(sv, "GET", "/static/app/offline.html", "If-None-Match", do(sv, "GET", "/static/app/offline.html").Header().Get("ETag")); r.Code != 304 {
		t.Errorf("an unchanged offline page: %d", r.Code)
	}
	// a build served from disk can change under a running server: its validator follows
	if err := os.WriteFile(filepath.Join(dir, "sw.js"), []byte("// service worker, v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := do(sv, "GET", "/sw.js", "If-None-Match", tag)
	if r.Code != 200 || r.Body.String() != "// service worker, v2" || r.Header().Get("ETag") == tag {
		t.Errorf("a changed service worker: %d %q ETag %q", r.Code, r.Body.String(), r.Header().Get("ETag"))
	}
}

func TestAMissingBuildSaysHowToBuildIt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ALCHEMICA_WEB_DIR", dir)
	sv := newServer(t, twoCompanies(t))
	r := do(sv, "GET", "/")
	if r.Code != 503 || !strings.Contains(r.Body.String(), "ALCHEMICA_WEB_DIR has no index.html yet") {
		t.Errorf("%d %s", r.Code, r.Body.String())
	}
	if r := do(sv, "GET", "/sw.js"); r.Code != 404 {
		t.Errorf("/sw.js without a build: %d", r.Code)
	}
	if r := do(sv, "GET", "/api/health"); r.Code != 200 || r.json(t)["app"] != "" {
		t.Errorf("the API still works without the web app: %d %s", r.Code, r.Body.String())
	}
	// a build served from disk can appear while the server runs (a first `vite build` finishing late)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte(`<div id="root"></div>`), 0o644)
	if r := do(sv, "GET", "/settings"); r.Code != 200 || !strings.Contains(r.Body.String(), `id="root"`) {
		t.Errorf("after building: %d %s", r.Code, r.Body.String())
	}
	// a binary built without the app says so, without telling anyone to rebuild a folder
	t.Setenv("ALCHEMICA_WEB_DIR", "")
	sv = newServer(t, twoCompanies(t))
	sv.embedded, sv.built = true, false
	if r := do(sv, "GET", "/"); r.Code != 503 || !strings.Contains(r.Body.String(), "built without its web app") {
		t.Errorf("an embedded build without the app: %d %s", r.Code, r.Body.String())
	}
}

func TestGuard(t *testing.T) {
	webApp(t)
	sv := newServer(t, twoCompanies(t))
	// DNS rebinding: bound to loopback, alchemica only answers to loopback host names
	if r := do(sv, "GET", "/api/health", "Host", "evil.example:21312"); r.Code != 403 || r.json(t)["detail"] != "Host not allowed" {
		t.Errorf("a foreign Host: %d %s", r.Code, r.Body.String())
	}
	for _, host := range []string{"localhost:21312", "127.0.0.1:21312", "[::1]:21312", "localhost"} {
		if r := do(sv, "GET", "/api/health", "Host", host); r.Code != 200 {
			t.Errorf("Host %s: %d", host, r.Code)
		}
	}
	// CSRF: anything that changes state must carry the custom header
	check := func(method string, want bool, headers ...string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/jobs", nil)
		req.Host = "localhost"
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		if got := sv.guard(w, req); got != want {
			t.Errorf("%s %v: guard = %v (%d %s)", method, headers, got, w.Code, w.Body.String())
		}
	}
	check("GET", true)
	check("POST", false)
	check("DELETE", false)
	check("POST", true, "X-Alchemica", "1")
	if r := do(sv, "POST", "/api/nothing-here", "X-Alchemica", "1"); r.Code != 404 {
		t.Errorf("an unknown API route: %d", r.Code)
	}
}

func TestAccessTokenOnANetworkAddress(t *testing.T) {
	webApp(t)
	s := twoCompanies(t)
	s.ServerHost, s.ServerToken = "0.0.0.0", "s3cret-token"
	sv := newServer(t, s)
	host := []string{"Host", "192.168.1.20:21312"}
	if r := do(sv, "GET", "/", host...); r.Code != 401 || !strings.Contains(r.Body.String(), "alchemica serve") {
		t.Errorf("without the token: %d", r.Code)
	}
	if r := do(sv, "GET", "/?token=wrong", host...); r.Code != 401 {
		t.Errorf("a wrong token: %d", r.Code)
	}
	r := do(sv, "GET", "/?token=s3cret-token", host...)
	cookies := r.Result().Cookies()
	if r.Code != 200 || len(cookies) != 1 || cookies[0].Name != "alchemica_token" || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("with the token: %d %+v", r.Code, cookies)
	}
	cookie := "alchemica_token=" + cookies[0].Value
	if r := do(sv, "GET", "/api/me", append(host, "Cookie", cookie)...); r.Code != 200 {
		t.Errorf("the API with the cookie: %d", r.Code)
	}
	if r := do(sv, "GET", "/api/me", append(host, "Authorization", "Bearer s3cret-token")...); r.Code != 200 {
		t.Errorf("the API with a bearer token: %d", r.Code)
	}
	for _, headers := range [][]string{host, append(host, "Authorization", "Bearer nope"), append(host, "Cookie", "alchemica_token=nope")} {
		if r := do(sv, "GET", "/api/me", headers...); r.Code != 401 {
			t.Errorf("the API with %v: %d", headers[2:], r.Code)
		}
	}
	if r := do(sv, "GET", "/settings", host...); r.Code != 302 || r.Header().Get("Location") != "/" {
		t.Errorf("an inner page without the token: %d → %q", r.Code, r.Header().Get("Location"))
	}
	if r := do(sv, "GET", "/settings", append(host, "Cookie", cookie)...); r.Code != 200 {
		t.Errorf("an inner page with the cookie: %d", r.Code)
	}
}

func TestGroupModeBeforeSigningIn(t *testing.T) {
	webApp(t)
	s := twoCompanies(t)
	s.Group.Enabled, s.Group.PublicURL, s.Group.OIDC.Label = true, "https://alchemica.example.com", "Google <Workspace>"
	sv := newServer(t, s)
	host := []string{"Host", "alchemica.example.com"}
	page := do(sv, "GET", "/", host...)
	body := page.Body.String()
	if page.Code != 200 || !strings.Contains(body, "Sign in with Google &lt;Workspace&gt;") || strings.Contains(body, `id="root"`) ||
		strings.Contains(body, "{{") || page.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("the sign-in page: %d\n%s", page.Code, body)
	}
	if !strings.Contains(body, "Alchemica Group") {
		t.Error("the sign-in page should carry the title")
	}
	if r := do(sv, "GET", "/api/me", host...); r.Code != 401 || r.json(t)["detail"] != "Sign in required" {
		t.Errorf("the API before sign-in: %d", r.Code)
	}
	if r := do(sv, "GET", "/settings", host...); r.Code != 302 || r.Header().Get("Location") != "/auth/login?next=/settings" {
		t.Errorf("/settings: %d → %q", r.Code, r.Header().Get("Location"))
	}
	// next= carries the page as one value, escaped as Python's quote() did it
	for path, want := range map[string]string{
		"/jobs/abc&next=x": "/auth/login?next=/jobs/abc%26next%3Dx",
		"/jobs/a+b":        "/auth/login?next=/jobs/a%2Bb",
		"/jobs/a;b":        "/auth/login?next=/jobs/a%3Bb",
	} {
		if r := do(sv, "GET", path, host...); r.Header().Get("Location") != want {
			t.Errorf("%s → %q, want %q", path, r.Header().Get("Location"), want)
		}
	}
	// health checks and uptime monitors need no sign-in (the deploy's container health check)
	for _, h := range []string{"alchemica.example.com", "127.0.0.1:21312"} {
		if r := do(sv, "GET", "/api/health", "Host", h); r.Code != 200 || r.json(t)["ok"] != true {
			t.Errorf("health through %s: %d %s", h, r.Code, r.Body.String())
		}
	}
	if r := do(sv, "GET", "/admin/people", host...); r.Header().Get("Location") != "/auth/login?next=/admin/people" {
		t.Errorf("/admin/people → %q", r.Header().Get("Location"))
	}
	// behind a reverse proxy the public host is allowed, others still aren't
	if r := do(sv, "GET", "/api/health", "Host", "evil.example"); r.Code != 403 {
		t.Errorf("a foreign Host in group mode: %d", r.Code)
	}
	// public_url written in mixed case still matches the lower-case Host browsers send
	s.Group.PublicURL = "https://Alchemica.Example.com"
	sv = newServer(t, s)
	for _, h := range []string{"alchemica.example.com", "ALCHEMICA.example.com:443"} {
		if r := do(sv, "GET", "/api/health", "Host", h); r.Code != 200 {
			t.Errorf("Host %s with a mixed-case public_url: %d", h, r.Code)
		}
	}
}

// The Go server's JSON must have the shape the web app was built against.
func TestContractIdentityAndConfig(t *testing.T) {
	webApp(t)
	sv := newServer(t, twoCompanies(t))
	get := func(path string) any {
		r := do(sv, "GET", path)
		if r.Code != 200 {
			t.Fatalf("%s: %d %s", path, r.Code, r.Body.String())
		}
		var v any
		json.Unmarshal(r.Body.Bytes(), &v)
		return v
	}
	cases := []struct {
		path, fixture string
		opts          contract.Options
	}{
		{"/api/health", "personal/health", contract.Options{}},
		{"/api/config", "personal/config", contract.Options{Extra: []string{"agent.provider"}, Variants: map[string]string{"steps[]": "kind"}}},
		{"/api/workspaces", "personal/workspaces", contract.Options{}},
		{"/api/steps", "personal/steps", contract.Options{Variants: map[string]string{"[]": "kind"}}},
		{"/api/me", "personal/me", contract.Options{Dicts: []string{"workspaces", "user.memberships", "workspaces.*.errors"}}},
	}
	for _, c := range cases {
		want, err := contract.Fixture(c.fixture)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range contract.Diff(want, get(c.path), c.opts) {
			t.Errorf("%s: %s", c.path, d)
		}
	}

	health := do(sv, "GET", "/api/health").json(t)
	if health["version"] != version.Version || health["app"] != "build-42" || health["ok"] != true {
		t.Errorf("health: %v", health)
	}
	cfg := do(sv, "GET", "/api/config").json(t)
	if cfg["mode"] != "personal" || cfg["title"] != "Alchemica Group" || len(cfg["workspaces"].([]any)) != 2 || cfg["session_days"] != nil {
		t.Errorf("config: %v", cfg)
	}
	if agent := cfg["agent"].(map[string]any); agent["backend"] != "dry-run" {
		t.Errorf("agent: %v", agent)
	}
	me := do(sv, "GET", "/api/me").json(t)
	user := me["user"].(map[string]any)
	if user["id"] != "local" || user["email"] != nil || me["is_admin"] != true || user["memberships"].(map[string]any)["acme"] != "admin" {
		t.Errorf("me: %v", me)
	}
	// no secrets in what the API shows
	raw := do(sv, "GET", "/api/config").Body.String()
	if strings.Contains(raw, `"x"`) || strings.Contains(strings.ToLower(raw), "token") {
		t.Errorf("the config response mentions a token: %s", raw)
	}
}

// A known path with a trailing slash is sent on to the path without it (Python's
// redirect_slashes); anything else is a 404 with a JSON body, as FastAPI answered.
func TestTrailingSlashesAndUnknownPaths(t *testing.T) {
	webApp(t)
	sv := newServer(t, twoCompanies(t))
	for path, want := range map[string]string{
		"/settings/": "/settings", "/admin/": "/admin", "/admin/people/": "/admin/people", "/jobs/abc/": "/jobs/abc",
		"/api/health/": "/api/health", "/settings/?tab=me": "/settings?tab=me",
		"/settings//": "/settings/", // Go's mux cleans the path first; the next hop is /settings
	} {
		r := do(sv, "GET", path)
		if r.Code != 307 || r.Header().Get("Location") != want {
			t.Errorf("%s: %d → %q, want %q", path, r.Code, r.Header().Get("Location"), want)
		}
	}
	for _, path := range []string{"/nope", "/nope/", "/api/nothing", "/api/nothing/", "/static/app/assets/"} {
		r := do(sv, "GET", path)
		if r.Code != 404 || !strings.HasPrefix(r.Header().Get("Content-Type"), "application/json") || r.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q %q", path, r.Code, r.Header().Get("Content-Type"), r.Body.String())
		}
		if path == "/nope" && r.json(t)["detail"] != "Not Found" {
			t.Errorf("404 body: %s", r.Body.String())
		}
	}
}

// A pinned token may hold characters a cookie or a query can't carry as they are.
func TestAccessTokenWithAwkwardCharacters(t *testing.T) {
	webApp(t)
	for _, token := range []string{`pa"ss`, "pa;ss", `pa\ss`, "q3Jc+0X9rB6k/1Yh9Zt5=", "with space"} {
		s := twoCompanies(t)
		s.ServerHost, s.ServerToken = "0.0.0.0", token
		sv := newServer(t, s)
		host := []string{"Host", "192.168.1.20:21312"}
		r := do(sv, "GET", "/?token="+url.QueryEscape(token), host...)
		cookies := r.Result().Cookies()
		if r.Code != 200 || len(cookies) != 1 {
			t.Fatalf("%q: the printed link: %d %v", token, r.Code, cookies)
		}
		if strings.Contains(r.Header().Get("Set-Cookie"), token) {
			t.Errorf("%q: the cookie carries the token itself", token)
		}
		if r := do(sv, "GET", "/api/me", append(host, "Cookie", cookies[0].Name+"="+cookies[0].Value)...); r.Code != 200 {
			t.Errorf("%q: the API with the cookie: %d", token, r.Code)
		}
	}
	// a ; belongs to the token, as Python's parse_qsl read it
	s := twoCompanies(t)
	s.ServerHost, s.ServerToken = "0.0.0.0", "pa;ss"
	if r := do(newServer(t, s), "GET", "/?token=pa;ss", "Host", "192.168.1.20"); r.Code != 200 {
		t.Errorf("a raw ; in the link: %d", r.Code)
	}
}

// The request log never shows the access token, in the URL or in the headers.
func TestAccessLogHidesTheToken(t *testing.T) {
	webApp(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	t.Setenv("ALCHEMICA_ACCESS_LOG", "headers")
	s := twoCompanies(t)
	s.ServerHost, s.ServerToken = "0.0.0.0", "s3cret-token"
	sv := newServer(t, s)
	host := []string{"Host", "192.168.1.20:21312"}
	do(sv, "GET", "/?token=s3cret-token&x=1", host...)
	do(sv, "GET", "/api/me", append(host, "Cookie", "alchemica_token="+cookieValue("s3cret-token"), "Authorization", "Bearer s3cret-token",
		"Referer", "http://192.168.1.20:21312/?tok%65n=s3cret-token")...)
	out := buf.String()
	if strings.Contains(out, "s3cret") || strings.Contains(out, cookieValue("s3cret-token")) || !strings.Contains(out, "GET /?token=REDACTED&x=1 → 200") {
		t.Errorf("the log:\n%s", out)
	}
}

// A value JSON can't hold is a clean answer, not a 200 with an empty body.
func TestNonFiniteNumbers(t *testing.T) {
	webApp(t)
	s := twoCompanies(t)
	s.Agent.MaxBudgetUSD = math.Inf(1) // max_budget_usd = inf: no cap, as the Python version allowed
	sv := newServer(t, s)
	r := do(sv, "GET", "/api/config")
	if r.Code != 200 || r.json(t)["agent"].(map[string]any)["max_budget_usd"] != nil {
		t.Errorf("config with an infinite budget: %d %s", r.Code, r.Body.String())
	}
	w := httptest.NewRecorder()
	writeJSON(w, 200, map[string]any{"x": math.NaN()})
	if w.Code != 500 || !strings.Contains(w.Body.String(), "Internal Server Error") {
		t.Errorf("an unencodable answer: %d %s", w.Code, w.Body.String())
	}
}

// Pages and files are served for their route, whatever the URL looks like: no file-server
// redirects for */index.html, no 400 for a ".." in a job id (the Python version served both).
func TestFileServingIgnoresFileServerURLRules(t *testing.T) {
	webApp(t)
	sv := newServer(t, twoCompanies(t))
	for _, path := range []string{"/jobs/index.html", "/admin/index.html", "/jobs/%2e%2e", "/static/app/index.html"} {
		r := do(sv, "GET", path)
		if r.Code != 200 || !strings.Contains(r.Body.String(), `id="root"`) {
			t.Errorf("%s: %d %q", path, r.Code, r.Header().Get("Location"))
		}
	}
	// ranges and revalidation still work
	if r := do(sv, "GET", "/static/app/assets/app-1a2b3c.js", "Range", "bytes=0-6"); r.Code != 206 || r.Body.String() != "console" {
		t.Errorf("a range: %d %q", r.Code, r.Body.String())
	}
}

// With a build folder given relative to where alchemica runs, the advice names it absolutely
// (npm --prefix runs the build inside web/), quoted for the shell.
func TestNotBuiltAdviceForARelativeFolder(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	os.Mkdir("it's served", 0o755)
	t.Setenv("ALCHEMICA_WEB_DIR", "it's served")
	sv := newServer(t, twoCompanies(t))
	r := do(sv, "GET", "/")
	abs, _ := filepath.Abs("it's served")
	quoted := html.EscapeString("'" + strings.ReplaceAll(abs, "'", `'\''`) + "'")
	if r.Code != 503 || !strings.Contains(r.Body.String(), "--outDir "+quoted) {
		t.Errorf("%d %s", r.Code, r.Body.String())
	}
	// the sign-in page names the file it misses
	os.WriteFile(filepath.Join("it's served", "index.html"), []byte(`<div id="root"></div>`), 0o644)
	s := twoCompanies(t)
	s.Group.Enabled, s.Group.PublicURL = true, "https://alchemica.example.com"
	if r := do(newServer(t, s), "GET", "/", "Host", "alchemica.example.com"); r.Code != 503 || !strings.Contains(r.Body.String(), "has no login.html yet") {
		t.Errorf("group mode without login.html: %d %s", r.Code, r.Body.String())
	}
}

// A known path asked for with the wrong method is a 405 naming the right ones, as FastAPI answered;
// HEAD works wherever GET does.
func TestWrongMethods(t *testing.T) {
	webApp(t)
	sv := newServer(t, twoCompanies(t))
	for _, c := range []struct{ method, path, allow string }{
		{"POST", "/api/health", "GET, HEAD"}, {"DELETE", "/api/config", "GET, HEAD"}, {"OPTIONS", "/settings", "GET, HEAD"},
		{"PUT", "/static/app/assets/app-1a2b3c.js", "GET, HEAD"}, {"POST", "/sw.js", "GET, HEAD"}, {"PATCH", "/jobs/abc", "GET, HEAD"},
	} {
		r := do(sv, c.method, c.path, "X-Alchemica", "1")
		if r.Code != 405 || r.Header().Get("Allow") != c.allow || r.json(t)["detail"] != "Method Not Allowed" {
			t.Errorf("%s %s: %d Allow %q", c.method, c.path, r.Code, r.Header().Get("Allow"))
		}
	}
	if r := do(sv, "POST", "/nope", "X-Alchemica", "1"); r.Code != 404 {
		t.Errorf("POST /nope: %d", r.Code)
	}
	if r := do(sv, "HEAD", "/api/health"); r.Code != 200 {
		t.Errorf("HEAD /api/health: %d", r.Code)
	}
	if r := do(sv, "POST", "/settings/", "X-Alchemica", "1"); r.Code != 307 || r.Header().Get("Location") != "/settings" {
		t.Errorf("POST /settings/: %d %q", r.Code, r.Header().Get("Location"))
	}
	if r := do(sv, "GET", "/api"); r.Code != 404 || r.Header().Get("Location") != "" {
		t.Errorf("GET /api: %d %q", r.Code, r.Header().Get("Location"))
	}
}

// A build folder on disk serves its own regular files only: no links out of it, no pipes, no
// devices (a pipe would hold the request forever, /dev/zero would never end).
func TestDiskBuildServesOnlyItsOwnFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("named pipes and /dev/zero are Unix things")
	}
	dir := webApp(t)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("not for you"), 0o644)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "assets", "escape.txt"))
	os.Symlink(outside, filepath.Join(dir, "assets", "outdir"))
	os.Symlink("app-1a2b3c.js", filepath.Join(dir, "assets", "inside.js")) // a link that stays inside is fine
	os.Symlink("/dev/zero", filepath.Join(dir, "assets", "zero.js"))
	if err := syscall.Mkfifo(filepath.Join(dir, "assets", "pipe.js"), 0o644); err != nil {
		t.Fatal(err)
	}
	sv := newServer(t, twoCompanies(t))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, path := range []string{"/static/app/assets/escape.txt", "/static/app/assets/outdir/secret.txt", "/static/app/assets/zero.js", "/static/app/assets/pipe.js"} {
			if r := do(sv, "GET", path); r.Code != 404 {
				t.Errorf("%s: %d %q", path, r.Code, r.Body.String())
			}
		}
		if r := do(sv, "GET", "/static/app/assets/inside.js"); r.Code != 200 || r.Body.String() != "console.log(1)" {
			t.Errorf("a link inside: %d", r.Code)
		}
		os.Remove(filepath.Join(dir, "build.json"))
		syscall.Mkfifo(filepath.Join(dir, "build.json"), 0o644)
		if r := do(sv, "GET", "/api/health"); r.Code != 200 || r.json(t)["app"] != "" {
			t.Errorf("a pipe for build.json: %d %s", r.Code, r.Body.String())
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a request hung on a named pipe")
	}
}
