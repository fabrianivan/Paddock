package cli

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code-alchemica/alchemica/internal/fakes"
	"github.com/code-alchemica/alchemica/internal/jsonv"
)

func gitEnv(t *testing.T) {
	t.Helper()
	for k, v := range fakes.GitIdentity {
		t.Setenv(k, v)
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// syncBuffer is a buffer a running command writes to while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// demo starts `alchemica demo personal` on a free port and returns its address; the demo stops
// when the test ends.
func startDemo(t *testing.T) (string, *syncBuffer) {
	t.Helper()
	gitEnv(t)
	webDir := t.TempDir()
	os.WriteFile(filepath.Join(webDir, "index.html"), []byte(`<div id="root"></div>`), 0o644)
	t.Setenv("ALCHEMICA_WEB_DIR", webDir)
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	out, errOut := &syncBuffer{}, &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- runContext(ctx, []string{"demo", "personal", "--port", fmt.Sprint(port), "--dir", t.TempDir()}, out, errOut)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("the demo exited %d: %s", code, errOut.String())
			}
		case <-time.After(30 * time.Second):
			t.Error("the demo didn't stop")
		}
	})
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	for deadline := time.Now().Add(30 * time.Second); ; {
		if resp, err := http.Get(base + "/api/health"); err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the demo didn't start: %s %s", out.String(), errOut.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	return base, out
}

// The demo runs the whole dashboard: three companies, one of them down, and jobs that reach a PR.
// The job commands drive it as they'd drive `alchemica serve`.
func TestDemoAndTheJobCommands(t *testing.T) {
	isolate(t)
	base, out := startDemo(t)
	if !strings.Contains(out.String(), "⚗ Alchemica Group → "+base+"/") || !strings.Contains(out.String(), "companies: Code Alchemica, Acme Logistics, Globex Retail") {
		t.Errorf("banner: %s", out.String())
	}
	resp, err := http.Get(base + "/api/me")
	if err != nil {
		t.Fatal(err)
	}
	me, _ := jsonv.Decode(resp.Body)
	resp.Body.Close()
	errs := jsonv.Obj(jsonv.Obj(jsonv.Obj(jsonv.Obj(me)["workspaces"])["globex"])["errors"])
	if errs["jira"] != "Jira (Globex Retail) GET /myself -> 503: site down" {
		t.Errorf("%v", me)
	}

	// the commands reach the server through the address in the settings
	port := strings.TrimPrefix(base, "http://127.0.0.1:")
	t.Setenv("ALCHEMICA_PORT", port)
	code, stdout, stderr := call(t, "do", "build", "WEB-142", "-f")
	if code != 0 || !strings.Contains(stdout, "Started job ") || !strings.Contains(stdout, "(Code Alchemica)") ||
		!strings.Contains(stdout, "✓ checks `test -f ALCHEMICA_NOTES.md` exit 0") || !strings.Contains(stdout, "Waiting for your review. Approve with `alchemica approve ") {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	jid := strings.Fields(strings.SplitN(stdout, "Started job ", 2)[1])[0]
	if code, stdout, _ := call(t, "jobs"); code != 0 || !strings.Contains(stdout, jid+"  awaiting_approval") || !strings.Contains(stdout, "WEB-142") {
		t.Errorf("jobs: %d\n%s", code, stdout)
	}
	if code, stdout, _ := call(t, "logs", jid); code != 0 || !strings.Contains(stdout, "WEB-142: Add a dark mode toggle to the header") || !strings.Contains(stdout, "status: awaiting_approval") {
		t.Errorf("logs: %d\n%s", code, stdout)
	}
	if code, stdout, _ := call(t, "say", jid, "also", "the", "README"); code != 0 || !strings.Contains(stdout, "you: also the README") {
		t.Errorf("say: %d\n%s", code, stdout)
	}
	if code, stdout, _ := call(t, "step", jid, "e2e"); code != 0 || !strings.Contains(stdout, "12 passed") {
		t.Errorf("step: %d\n%s", code, stdout)
	}
	if code, stdout, _ := call(t, "approve", jid); code != 0 || !strings.Contains(stdout, "⇪ pull request: https://github.com/code-alchemica/x/pull/60") {
		t.Errorf("approve: %d\n%s", code, stdout)
	}
	if code, _, stderr := call(t, "approve", jid); code != 1 || !strings.Contains(stderr, "is done, not awaiting approval") {
		t.Errorf("approving twice: %d %s", code, stderr)
	}
	if code, _, stderr := call(t, "cancel", "fff"); code != 1 || !strings.Contains(stderr, "No job 'fff'.") {
		t.Errorf("cancel: %d %s", code, stderr)
	}
	code, stdout, _ = call(t, "build", "OPS-7", "-w", "acme", "--repo", "warehouse", "-m", "keep it small")
	if code != 0 || !strings.Contains(stdout, "(Acme Logistics)") {
		t.Fatalf("build: %d\n%s", code, stdout)
	}
	ops := strings.Fields(strings.SplitN(stdout, "Started job ", 2)[1])[0]
	if code, stdout, _ := call(t, "cancel", ops); code != 0 || stdout != ops+" → cancelled\n" {
		t.Errorf("cancel: %d %q", code, stdout)
	}
	if code, stdout, _ := call(t, "retry", ops, "-f"); code != 0 || !strings.HasPrefix(stdout, ops+" → queued\n") || !strings.Contains(stdout, "Waiting for your review") {
		t.Errorf("retry: %d\n%s", code, stdout)
	}
	if code, _, stderr := call(t, "do", "make", "me", "a", "sandwich"); code != 1 || !strings.Contains(stderr, "Didn't understand 'make me a sandwich'.") {
		t.Errorf("do: %d %s", code, stderr)
	}
}

// Without a server, the job commands say how to start one.
func TestJobCommandsWithoutAServer(t *testing.T) {
	isolate(t)
	t.Setenv("ALCHEMICA_PORT", fmt.Sprint(freePort(t)))
	code, _, stderr := call(t, "jobs")
	if code != 2 || !strings.Contains(stderr, "the alchemica server isn't running. Start it with `alchemica serve`") {
		t.Errorf("%d %q", code, stderr)
	}
}

// `run` builds one job in this process: an ad-hoc task needs no Jira or GitHub.
func TestRunHeadless(t *testing.T) {
	dir := isolate(t)
	gitEnv(t)
	remotes := filepath.Join(dir, "remotes")
	if _, err := fakes.MakeRemote(remotes, "acme/web-app"); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "alchemica.toml")
	os.WriteFile(cfg, []byte(fmt.Sprintf(`[general]
home = %q

[[workspaces]]
id = "acme"
github_org = "acme"

[workspaces.github]
git_base_url = "file://%s"

[agent]
backend = "dry-run"
`, filepath.Join(dir, "home"), filepath.ToSlash(remotes))), 0o644)
	code, stdout, stderr := call(t, "run", "-c", cfg, "task web-app: add a CHANGELOG")
	if code != 0 || !strings.Contains(stdout, "Dry run: reading the work item and exploring `acme/web-app`.") || !strings.Contains(stdout, "Done. Worktree: ") ||
		!strings.Contains(stdout, "rerun with --publish") {
		t.Errorf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if code, _, stderr := call(t, "run", "-c", cfg, "jobs"); code != 2 || !strings.Contains(stderr, "`run` takes a ticket or a task.") {
		t.Errorf("%d %s", code, stderr)
	}
	if code, _, stderr := call(t, "run", "-c", cfg, "make me a sandwich"); code != 2 || !strings.Contains(stderr, "Didn't understand") {
		t.Errorf("%d %s", code, stderr)
	}
	// a [sandbox] this build doesn't have stops the run before anything happens
	t.Setenv("ALCHEMICA_SANDBOX", "docker")
	if code, _, stderr := call(t, "run", "-c", cfg, "task web-app: x"); code != 1 || !strings.Contains(stderr, "the Docker sandbox isn't in the Go version") {
		t.Errorf("%d %s", code, stderr)
	}
	if code, _, stderr := call(t, "serve", "-c", cfg); code != 2 || !strings.Contains(stderr, "the Docker sandbox isn't in the Go version") {
		t.Errorf("serve: %d %s", code, stderr)
	}
}

// The local commands read the settings and answer without a server.
func TestLocalCommands(t *testing.T) {
	dir := isolate(t)
	cfg := filepath.Join(dir, "alchemica.toml")
	os.WriteFile(cfg, []byte(`[[workspaces]]
id = "acme"
name = "Acme"
github_org = "acme-logistics"

[[workspaces]]
id = "globex"

[[tasks]]
name = "lint"
cmd = "npm run lint"

[[tasks]]
name = "notes"
message = "Write notes for {key}"
needs = ["lint"]
repos = ["web-app"]
`), 0o644)
	code, stdout, _ := call(t, "companies", "-c", cfg)
	if code != 0 || !strings.Contains(stdout, "acme           Acme                       jira –  github –  org=acme-logistics") || !strings.Contains(stdout, "org=-") {
		t.Errorf("%d\n%s", code, stdout)
	}
	code, stdout, _ = call(t, "steps", "-c", cfg)
	if code != 0 || !strings.Contains(stdout, "lint             after_checks    cmd  on_fail=fail  [*/*]  npm run lint") ||
		!strings.Contains(stdout, "notes            after_checks    llm  on_fail=fail  needs lint [*/web-app]  Write notes for {key}") {
		t.Errorf("%d\n%s", code, stdout)
	}
	if code, _, stderr := call(t, "jira", "-c", cfg); code != 1 || !strings.Contains(stderr, "no company has Jira configured") {
		t.Errorf("%d %s", code, stderr)
	}
	if code, _, stderr := call(t, "gh", "prs", "-c", cfg, "-w", "nope"); code != 2 || !strings.Contains(stderr, "unknown company 'nope'. Known: acme, globex") {
		t.Errorf("%d %s", code, stderr)
	}
}

// Events read as the Python version's terminal showed them.
func TestFormatEvent(t *testing.T) {
	var p paint
	ev := func(raw string) map[string]any { v, _ := jsonv.DecodeBytes([]byte(raw)); return jsonv.Obj(v) }
	for _, c := range []struct{ typ, data, want string }{
		{"stage", `{"stage": "checks", "status": "done", "detail": "exit 0"}`, "✓ checks — exit 0"},
		{"stage", `{"stage": "agent", "status": "start", "detail": ""}`, "▸ agent"},
		{"log", `{"stream": "git", "line": "Cloning"}`, "  [git] Cloning"},
		{"agent.tool", `{"name": "TodoWrite", "todos": [{"content": "a", "status": "completed"}, {"content": "b", "status": "pending"}]}`, "  ● a\n  ○ b"},
		{"agent.tool", `{"name": "Bash", "command": "npm test\nnpm run lint"}`, "  ⚙ Bash npm test"},
		{"agent.tool_result", `{"is_error": false}`, ""},
		{"agent.result", `{"subtype": "success", "turns": 3, "cost_usd": 0.125}`, "■ agent success · 3 turns · $0.12"},
		{"checks", `{"command": "npm test", "passed": false, "exit_code": 1}`, "✗ checks `npm test` exit 1"},
		{"status", `{"status": "done"}`, "status → done"},
		{"ticket", `{"key": "WEB-1", "title": "T", "url": "https://x/WEB-1"}`, "WEB-1: T  https://x/WEB-1"},
		{"user.step", `{"name": "e2e"}`, ""},
	} {
		if got := p.formatEvent(c.typ, ev(c.data)); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.typ, c.data, got, c.want)
		}
	}
	if got := paint(true).style("x", "red", "bold"); got != "\x1b[31;1mx\x1b[0m" {
		t.Errorf("%q", got)
	}
}
