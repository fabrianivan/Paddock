package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/server"
	"github.com/code-alchemica/alchemica/internal/store"
)

// isolate keeps the developer's own settings out: a temporary working folder and home, and none
// of the variables alchemica reads (they come back when the test ends).
func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		for _, prefix := range []string{"ALCHEMICA_", "JIRA_", "GITHUB_TOKEN", "GH_TOKEN", "SLACK_", "TEAMS_"} {
			if strings.HasPrefix(name, prefix) {
				t.Setenv(name, "")
				os.Unsetenv(name)
			}
		}
	}
	return dir
}

func call(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// A wrong command line exits 2 with a hint, as the Python version's CLI did; a failing command
// exits 1.
func TestExitCodes(t *testing.T) {
	isolate(t)
	for _, args := range [][]string{{"serve", "--bogus"}, {"serve", "extra"}, {"serve", "--port", "abc"}, {"bogus"}} {
		code, _, stderr := call(t, args...)
		if code != 2 || !strings.Contains(stderr, "--help' for help.") {
			t.Errorf("%v: exit %d, %q", args, code, stderr)
		}
	}
	if code, stdout, _ := call(t); code != 2 || !strings.Contains(stdout, "serve") {
		t.Errorf("no arguments: exit %d, %q", code, stdout)
	}
	if code, stdout, _ := call(t, "--version"); code != 0 || !strings.Contains(stdout, "alchemica version") {
		t.Errorf("--version: exit %d, %q", code, stdout)
	}
	if code, _, stderr := call(t, "serve", "-c", filepath.Join(t.TempDir(), "missing.toml")); code != 1 || !strings.Contains(stderr, "missing.toml") {
		t.Errorf("a missing config: exit %d, %q", code, stderr)
	}
}

// -c and --with-worker are accepted as the Python version's serve accepted them: a group config
// reaches the group-mode answer instead of a flag error.
func TestServeFlags(t *testing.T) {
	dir := isolate(t)
	path := filepath.Join(dir, "group.toml")
	os.WriteFile(path, []byte("[group]\nenabled = true\n"), 0o600)
	for _, args := range [][]string{{"serve", "-c", path}, {"serve", "--config", path, "--with-worker"}} {
		code, _, stderr := call(t, args...)
		if code != 2 || !strings.Contains(stderr, "group mode") {
			t.Errorf("%v: exit %d, %q", args, code, stderr)
		}
	}
}

// The printed link works for any pinned token, + and = included (openssl rand -base64 makes those).
func TestAccessLinkOpensTheApp(t *testing.T) {
	isolate(t)
	webDir := t.TempDir()
	os.WriteFile(filepath.Join(webDir, "index.html"), []byte(`<div id="root"></div>`), 0o644)
	t.Setenv("ALCHEMICA_WEB_DIR", webDir)
	for _, token := range []string{"q3Jc+0X9rB6k/1Yh9Zt5u8v0J8Q2l3f7mZ0wY1v2r4s=", "a&b#c;d%e", "plain"} {
		s := config.New()
		s.Home, s.ServerHost, s.ServerPort, s.ServerToken = t.TempDir(), "0.0.0.0", 21312, token
		st, err := store.Open(filepath.Join(s.Home, "alchemica.db"))
		if err != nil {
			t.Fatal(err)
		}
		link := accessLink(s)
		if !strings.HasPrefix(link, "http://127.0.0.1:21312/?token=") {
			t.Fatalf("link: %s", link)
		}
		req := httptest.NewRequest("GET", link, nil)
		w := httptest.NewRecorder()
		m, err := pipeline.New(s, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		server.New(s, st, m).Handler().ServeHTTP(w, req)
		if w.Code != 200 || len(w.Result().Cookies()) != 1 {
			t.Errorf("%q: opening %s gave %d", token, link, w.Code)
		}
		st.Close()
	}
}

func TestBanner(t *testing.T) {
	s := config.New()
	s.Title, s.Home, s.MaxConcurrentJobs = "Acme", "/srv/alchemica", 3
	a, b := config.NewWorkspace("a"), config.NewWorkspace("b")
	a.Name, b.Name, a.GitHubToken = "Acme Web", "Acme Ops", "x"
	s.Workspaces = []*config.Workspace{a, b}
	var out bytes.Buffer
	banner(&out, s, "http://127.0.0.1:21312/")
	want := "⚗ Acme → http://127.0.0.1:21312/\n  companies: Acme Web, Acme Ops (not connected)\n" +
		"  agent: anthropic · claude-opus-5-5 · up to 3 job(s) at once\n  data:  /srv/alchemica\n"
	if out.String() != want {
		t.Errorf("banner:\n%s\nwant:\n%s", out.String(), want)
	}
}

// Idle connections and slow requests are cut off; responses (live updates) are not.
func TestHTTPServerTimeouts(t *testing.T) {
	srv := newHTTPServer(":0", http.NotFoundHandler())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 || srv.WriteTimeout != 0 || srv.MaxHeaderBytes <= 0 {
		t.Errorf("%+v", srv)
	}
}
