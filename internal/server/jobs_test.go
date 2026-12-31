package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/code-alchemica/alchemica/internal/agent"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/contract"
	"github.com/code-alchemica/alchemica/internal/demo"
	"github.com/code-alchemica/alchemica/internal/fakes"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/principal"
	"github.com/code-alchemica/alchemica/internal/steps"
	"github.com/code-alchemica/alchemica/internal/store"
)

func gitEnv(t *testing.T) {
	t.Helper()
	for k, v := range fakes.GitIdentity {
		t.Setenv(k, v)
	}
}

// jobServer is a server whose companies' Jira and GitHub are the given handlers (by company id),
// with the dry-run agent.
func jobServer(t *testing.T, s *config.Settings, jiras map[string]http.Handler, gh http.Handler, delay time.Duration) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(s.Home, "alchemica.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	missing := http.NotFoundHandler()
	transports := conn.Transports{
		Jira: func(ws *config.Workspace) http.RoundTripper {
			if h := jiras[ws.ID]; h != nil {
				return fakes.RoundTripper(h)
			}
			return fakes.RoundTripper(missing)
		},
		GitHub: func(*config.Workspace) http.RoundTripper { return fakes.RoundTripper(gh) },
	}
	m, err := pipeline.New(s, st, conn.NewFactory(s, nil, transports))
	if err != nil {
		t.Fatal(err)
	}
	m.NewBackend = func() agent.Backend { return agent.NewDryRun(delay) }
	t.Cleanup(m.Shutdown)
	return New(s, st, m)
}

// conftest's settings: Code Alchemica builds its WEB tickets in code-alchemica/web-app.
func conftest(t *testing.T) (*config.Settings, string) {
	t.Helper()
	gitEnv(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	if _, err := fakes.MakeRemote(remotes, "code-alchemica/web-app"); err != nil {
		t.Fatal(err)
	}
	ws := fakes.Workspace("alchemica", "code-alchemica", remotes)
	ws.Name, ws.JiraTransitionOnPR = "Code Alchemica", "In Review"
	ws.Repos = []*config.RepoRule{{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}}}
	s := config.New()
	s.Workspaces, s.Home, s.ServerHost = []*config.Workspace{ws}, filepath.Join(root, "home"), "testserver"
	s.Agent.Backend, s.Agent.FixAttempts = "dry-run", 1
	return s, remotes
}

type client struct {
	t  *testing.T
	sv *Server
}

func (c client) call(method, path string, body any, headers ...string) (int, map[string]any, []any) {
	c.t.Helper()
	var r *http.Request
	if body != nil {
		raw, _ := json.Marshal(body)
		r = httptest.NewRequest(method, path, strings.NewReader(string(raw)))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.Host = "localhost"
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	c.sv.Handler().ServeHTTP(w, r)
	var obj map[string]any
	var list []any
	if json.Unmarshal(w.Body.Bytes(), &obj) != nil {
		json.Unmarshal(w.Body.Bytes(), &list)
	}
	return w.Code, obj, list
}

func (c client) get(path string) map[string]any {
	c.t.Helper()
	code, obj, _ := c.call("GET", path, nil)
	if code != 200 {
		c.t.Fatalf("GET %s: %d %v", path, code, obj)
	}
	return obj
}

func (c client) post(path string, body any) (int, map[string]any) {
	c.t.Helper()
	code, obj, _ := c.call("POST", path, body, "X-Alchemica", "1")
	return code, obj
}

func (c client) waitStatus(jid, want string) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		job := c.get("/api/jobs/" + jid)["job"].(map[string]any)
		if job["status"] == want {
			return job
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("job stuck in %v: %v", job["status"], job["error"])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// test_server.py: test_dashboard_flow
func TestDashboardFlow(t *testing.T) {
	webApp(t)
	s, _ := conftest(t)
	jira, gh := fakes.NewJira(nil, ""), fakes.NewGitHub()
	c := client{t, jobServer(t, s, map[string]http.Handler{"alchemica": jira}, gh, 0)}
	if code, _, _ := c.call("GET", "/", nil); code != 200 {
		t.Fatal(code)
	}
	ws := c.get("/api/me")["workspaces"].(map[string]any)["alchemica"].(map[string]any)
	if ws["jira"].(map[string]any)["name"] != "Dev Eloper" || ws["github"].(map[string]any)["login"] != "dev" {
		t.Errorf("%v", ws)
	}
	item := c.get("/api/work/jira")["items"].([]any)[0].(map[string]any)
	if item["key"] != "WEB-1" || item["repo"] != "code-alchemica/web-app" || item["job"] != nil {
		t.Errorf("%v", item)
	}
	// CSRF guard: state-changing calls need the custom header
	if code, _, _ := c.call("POST", "/api/command", map[string]any{"text": "build WEB-1"}); code != 403 {
		t.Errorf("without the header: %d", code)
	}
	code, res := c.post("/api/command", map[string]any{"text": "build WEB-1"})
	if code != 200 || res["message"] == nil {
		t.Fatalf("%d %v", code, res)
	}
	jid := res["job"].(map[string]any)["id"].(string)
	c.waitStatus(jid, "awaiting_approval")
	if got := c.get("/api/work/jira")["items"].([]any)[0].(map[string]any)["job"].(map[string]any); got["status"] != "awaiting_approval" || got["id"] != jid {
		t.Errorf("%v", got)
	}
	if !strings.Contains(c.get("/api/jobs/" + jid + "/diff")["stat"].(string), "ALCHEMICA_NOTES.md") {
		t.Error("diff")
	}
	if code, res := c.post("/api/command", map[string]any{"text": "approve " + jid[:4]}); code != 200 || !strings.Contains(res["message"].(string), "approve: job "+jid+" is now queued.") {
		t.Errorf("%d %v", code, res)
	}
	if job := c.waitStatus(jid, "done"); !strings.HasSuffix(job["pr_url"].(string), "/pull/7") {
		t.Errorf("%v", job)
	}
	if code, res := c.post("/api/command", map[string]any{"text": "build NOPE"}); code != 400 || !strings.Contains(res["error"].(string), "Didn't understand") {
		t.Errorf("%d %v", code, res)
	}
	// the other ways in: the job routes themselves
	if code, res := c.post("/api/jobs", map[string]any{"source": "bogus"}); code != 400 || res["detail"] != "source must be jira, github or adhoc" {
		t.Errorf("%d %v", code, res)
	}
	if code, _ := c.post("/api/jobs", map[string]any{"ref": "WEB-1"}); code != 422 {
		t.Errorf("no source: %d", code)
	}
	if code, res := c.post("/api/jobs/"+jid+"/message", map[string]any{"text": "  "}); code != 400 || res["detail"] != "Empty message" {
		t.Errorf("%d %v", code, res)
	}
	if code, res := c.post("/api/jobs/"+jid+"/approve", nil); code != 400 || !strings.Contains(res["error"].(string), "not awaiting approval") {
		t.Errorf("%d %v", code, res)
	}
	if code, res := c.post("/api/jobs/nope/cancel", nil); code != 404 || res["error"] != "No job 'nope'." {
		t.Errorf("%d %v", code, res)
	}
	_, _, list := c.call("GET", "/api/jobs?limit=5", nil)
	if len(list) != 1 {
		t.Errorf("%v", list)
	}
	if code, _, _ := c.call("GET", "/api/jobs?limit=x", nil); code != 422 {
		t.Errorf("a limit that isn't a number: %d", code)
	}
	if got := c.get("/api/jobs/" + jid + "?events=false"); len(got["events"].([]any)) != 0 {
		t.Error("events=false")
	}
	for text, want := range map[string]string{"jobs": jid + "  done", "steps": "No custom steps defined.", "companies": "alchemica      Code Alchemica           jira:✓ github:✓ org:code-alchemica", "help": "build WEB-123"} {
		if code, res := c.post("/api/command", map[string]any{"text": text}); code != 200 || !strings.Contains(res["message"].(string), want) {
			t.Errorf("%s: %d %v", text, code, res)
		}
	}
}

// test_multi.py: test_dashboard_aggregates_companies_and_survives_a_down_site
func TestDashboardAggregatesCompaniesAndSurvivesADownSite(t *testing.T) {
	webApp(t)
	gitEnv(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	fakes.MakeRemote(remotes, "code-alchemica/web-app")
	fakes.MakeRemote(remotes, "acme-logistics/warehouse")
	alch := fakes.Workspace("alchemica", "code-alchemica", remotes)
	alch.Name, alch.Repos = "Code Alchemica", []*config.RepoRule{{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}}}
	acme := fakes.Workspace("acme", "acme-logistics", remotes)
	acme.Name, acme.Repos = "Acme Logistics", []*config.RepoRule{{Repo: "acme-logistics/warehouse", Projects: []string{"OPS", "WEB"}}}
	s := config.New()
	s.Workspaces, s.Home = []*config.Workspace{alch, acme}, filepath.Join(root, "home")
	for i, ws := range s.Workspaces {
		ws.Color = config.Palette[i]
	}
	s.Agent.Backend = "dry-run"
	jiras := map[string]*fakes.Jira{"alchemica": fakes.NewJira(nil, "Dev @ Alchemica"), "acme": fakes.NewJira([]map[string]any{fakes.MakeIssue("OPS-7", "Pallet scanner times out", "OPS")}, "Dev @ Acme")}
	jiras["acme"].FailSearch(true)
	c := client{t, jobServer(t, s, map[string]http.Handler{"alchemica": jiras["alchemica"], "acme": jiras["acme"]}, fakes.NewGitHub(), 0)}

	var ids []string
	for _, w := range c.get("/api/config")["workspaces"].([]any) {
		ids = append(ids, w.(map[string]any)["id"].(string))
		if w.(map[string]any)["color"] == "" {
			t.Error("every company has a color")
		}
	}
	if strings.Join(ids, ",") != "alchemica,acme" {
		t.Errorf("%v", ids)
	}
	me := c.get("/api/me")["workspaces"].(map[string]any)
	if me["alchemica"].(map[string]any)["jira"].(map[string]any)["name"] != "Dev @ Alchemica" || me["acme"].(map[string]any)["jira"].(map[string]any)["name"] != "Dev @ Acme" {
		t.Errorf("%v", me)
	}
	keys := func(work map[string]any) string {
		var out []string
		for _, i := range work["items"].([]any) {
			out = append(out, fmt.Sprint(i.(map[string]any)["workspace"], ":", i.(map[string]any)["key"]))
		}
		return strings.Join(out, ",")
	}
	work := c.get("/api/work/jira")
	if keys(work) != "alchemica:WEB-1" || !strings.Contains(work["errors"].(map[string]any)["acme"].(string), "503") {
		t.Errorf("%v", work)
	}
	jiras["acme"].FailSearch(false)
	if work = c.get("/api/work/jira?refresh=true"); keys(work) != "alchemica:WEB-1,acme:OPS-7" || len(work["errors"].(map[string]any)) != 0 {
		t.Errorf("%v", work)
	}
	if only := c.get("/api/work/jira?workspace=acme"); keys(only) != "acme:OPS-7" {
		t.Errorf("%v", only)
	}
	if code, obj, _ := c.call("GET", "/api/work/jira?workspace=globex", nil); code != 404 || obj["detail"] != "No workspace globex" {
		t.Errorf("%d %v", code, obj)
	}
	code, res := c.post("/api/command", map[string]any{"text": "build acme:OPS-7"})
	if code != 200 || res["job"].(map[string]any)["workspace"] != "acme" || !strings.Contains(res["message"].(string), "Acme Logistics") {
		t.Errorf("%d %v", code, res)
	}
	if _, res := c.post("/api/command", map[string]any{"text": "companies"}); strings.Count(res["message"].(string), "jira:✓") != 2 {
		t.Errorf("%v", res)
	}
	c.waitStatus(res["job"].(map[string]any)["id"].(string), "awaiting_approval")
}

// test_access.py: test_api_enforces_the_same_rules
func TestAPIEnforcesTheSameRules(t *testing.T) {
	webApp(t)
	gitEnv(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	fakes.MakeRemote(remotes, "code-alchemica/web-app")
	fakes.MakeRemote(remotes, "acme-logistics/warehouse")
	alch := fakes.Workspace("alchemica", "code-alchemica", remotes)
	alch.Repos = []*config.RepoRule{{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}}}
	acme := fakes.Workspace("acme", "acme-logistics", remotes)
	acme.Repos = []*config.RepoRule{{Repo: "acme-logistics/warehouse", Projects: []string{"OPS"}}}
	s := config.New()
	s.Workspaces, s.Home = []*config.Workspace{alch, acme}, filepath.Join(root, "home")
	s.Agent.Backend = "dry-run"
	s.Steps.Add(&steps.Step{Name: "e2e", Kind: steps.KindCmd, Cmd: "true", Hook: "manual"})
	sv := jobServer(t, s, map[string]http.Handler{"alchemica": fakes.NewJira(nil, ""), "acme": fakes.NewJira([]map[string]any{fakes.MakeIssue("OPS-7", "Scanner timeout", "OPS")}, "")}, fakes.NewGitHub(), 0)
	alice := principal.New("alice", "alice@alchemica.test", "Alice", false, principal.Membership{Workspace: "alchemica", Role: "member"}, principal.Membership{Workspace: "acme", Role: "member"})
	bob := principal.New("bob", "bob@alchemica.test", "Bob", false, principal.Membership{Workspace: "alchemica", Role: "member"})
	carol := principal.New("carol", "carol@acme.test", "Carol", false, principal.Membership{Workspace: "acme", Role: "admin"})
	who := alice
	sv.Principal = func(*http.Request) *principal.Principal { return who }
	c := client{t, sv}
	_, res := c.post("/api/command", map[string]any{"text": "build acme:OPS-7"})
	jid := res["job"].(map[string]any)["id"].(string)
	c.waitStatus(jid, "awaiting_approval")

	who = bob
	for _, path := range []string{"/api/jobs/" + jid, "/api/jobs/" + jid + "/diff", "/api/jobs/" + jid + "/stream", "/api/jobs/" + jid + "/steps"} {
		if code, _, _ := c.call("GET", path, nil); code != 404 {
			t.Errorf("%s: %d", path, code)
		}
	}
	for _, action := range []string{"approve", "cancel", "retry", "steps/e2e"} {
		if code, _ := c.post("/api/jobs/"+jid+"/"+action, nil); code != 404 {
			t.Errorf("%s: %d", action, code)
		}
	}
	if code, _ := c.post("/api/jobs/"+jid+"/message", map[string]any{"text": "hi"}); code != 404 {
		t.Errorf("message: %d", code)
	}
	if code, _ := c.post("/api/command", map[string]any{"text": "approve " + jid}); code != 404 {
		t.Errorf("command: %d", code)
	}
	if _, _, list := c.call("GET", "/api/jobs", nil); len(list) != 0 {
		t.Errorf("%v", list)
	}
	if me := c.get("/api/me")["workspaces"].(map[string]any); len(me) != 1 || me["alchemica"] == nil {
		t.Errorf("%v", me)
	}
	if ws := c.get("/api/config")["workspaces"].([]any); len(ws) != 1 {
		t.Errorf("%v", ws)
	}
	for _, i := range c.get("/api/work/jira")["items"].([]any) {
		if i.(map[string]any)["workspace"] != "alchemica" {
			t.Errorf("%v", i)
		}
	}
	if code, _, _ := c.call("GET", "/api/work/jira?workspace=acme", nil); code != 404 {
		t.Errorf("%d", code)
	}
	if code, _ := c.post("/api/command", map[string]any{"text": "build acme:OPS-7"}); code != 403 {
		t.Errorf("%d", code)
	}

	who = carol
	if code, _, _ := c.call("GET", "/api/jobs/"+jid, nil); code != 200 {
		t.Errorf("%d", code)
	}
	if code, _ := c.post("/api/jobs/"+jid+"/approve", nil); code != 403 {
		t.Errorf("%d", code)
	}
	if code, res := c.post("/api/jobs/"+jid+"/cancel", nil); code != 200 || res["status"] != "cancelled" {
		t.Errorf("%d %v", code, res)
	}

	who = alice
	me := c.get("/api/me")
	if me["user"].(map[string]any)["id"] != "alice" || len(me["workspaces"].(map[string]any)) != 2 {
		t.Errorf("%v", me)
	}
	if _, _, list := c.call("GET", "/api/jobs", nil); len(list) != 1 {
		t.Errorf("%v", list)
	}
}

// ---- live updates ---------------------------------------------------------------------------------

type sse struct {
	event, id, data string
}

// readSSE reads messages from a stream until stop says so or the time is up.
func readSSE(t *testing.T, sc *bufio.Scanner, stop func(sse) bool) []sse {
	t.Helper()
	var out []sse
	var cur sse
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if cur.event != "" || cur.data != "" {
				out = append(out, cur)
				if stop(cur) {
					return out
				}
			}
			cur = sse{}
		case strings.HasPrefix(line, "event: "):
			cur.event = line[7:]
		case strings.HasPrefix(line, "id: "):
			cur.id = line[4:]
		case strings.HasPrefix(line, "data: "):
			cur.data = line[6:]
		case strings.HasPrefix(line, ":"):
			out = append(out, sse{event: "comment", data: line})
			if stop(out[len(out)-1]) {
				return out
			}
		}
	}
	t.Fatalf("the stream ended: %v (after %d messages)", sc.Err(), len(out))
	return nil
}

func status(m sse) string {
	var j struct {
		Status string `json:"status"`
	}
	json.Unmarshal([]byte(m.data), &j)
	return j.Status
}

// A job's stream replays its events (from where a reconnecting browser left off), then sends the
// job as it is, then what happens next. A real server's read timeout doesn't cut it short.
func TestJobStream(t *testing.T) {
	webApp(t)
	s, _ := conftest(t)
	sv := jobServer(t, s, map[string]http.Handler{"alchemica": fakes.NewJira(nil, "")}, fakes.NewGitHub(), 0)
	ts := httptest.NewUnstartedServer(sv.Handler())
	ts.Config.ReadTimeout = 300 * time.Millisecond // shorter than the stream lives
	ts.Start()
	t.Cleanup(ts.Close) // after the streams below are closed (cleanups run last-first)
	open := func(path string, headers ...string) (*http.Response, *bufio.Scanner) {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.Host = "localhost"
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp, bufio.NewScanner(resp.Body)
	}
	all, everyone := open("/api/stream")
	if all.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" || all.Header.Get("Cache-Control") != "no-cache" || all.Header.Get("X-Accel-Buffering") != "no" {
		t.Errorf("%v", all.Header)
	}
	job, err := sv.Jobs.Submit(context.Background(), jiraSpec("WEB-1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, sc := open("/api/jobs/" + job.ID + "/stream")
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var lastID string
	// the job's new state goes out first, then the status event that tells the timeline
	got := readSSE(t, sc, func(m sse) bool {
		if m.event == "event" {
			lastID = m.id
		}
		return m.event == "event" && strings.Contains(m.data, `"type":"status","data":{"status":"awaiting_approval"}`)
	})
	time.Sleep(500 * time.Millisecond) // past the read timeout: the stream must still be open
	if got[0].event != "event" || got[0].id == "" || !strings.Contains(got[0].data, `"type":"status"`) {
		t.Errorf("%v", got[0])
	}
	// everyone's stream gets the job's states, never its events
	seen := readSSE(t, everyone, func(m sse) bool { return status(m) == "awaiting_approval" })
	for _, m := range seen {
		if m.event != "job" {
			t.Errorf("%v", m)
		}
	}
	// a reconnecting browser gets what it missed, from the last event it saw
	_, again := open("/api/jobs/"+job.ID+"/stream", "Last-Event-ID", lastID)
	replay := readSSE(t, again, func(m sse) bool { return m.event == "job" })
	if len(replay) != 1 || replay[0].event != "job" {
		t.Errorf("after the last event, only the job: %v", replay)
	}
	_, from := open("/api/jobs/" + job.ID + "/stream?after=0")
	full := readSSE(t, from, func(m sse) bool { return m.event == "job" })
	if len(full) < 10 {
		t.Errorf("%d", len(full))
	}
	// and the stream goes on after the read timeout
	if _, err := sv.Jobs.Approve(context.Background(), job.ID, nil); err != nil {
		t.Fatal(err)
	}
	more := readSSE(t, sc, func(m sse) bool { return m.event == "job" && status(m) == "done" })
	approved := false
	for _, m := range more {
		approved = approved || strings.Contains(m.data, `"type":"user.approve"`)
	}
	if !approved {
		t.Errorf("%v", more)
	}
	// when the server stops, its streams end (they'd hold the shutdown up otherwise)
	sv.StopStreams()
	ended := make(chan struct{})
	go func() {
		for sc.Scan() {
		}
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("a stream outlived the server")
	}
}

func jiraSpec(ref string) models.JobSpec { return models.JobSpec{Source: models.SourceJira, Ref: ref} }

// ---- the contract: the demo's answers have the shapes the Python demo's had ----------------------

// The Python version's fixtures were recorded from its demo (dev/record_contract.py), so the Go
// demo is put through the same steps: the work lists, a job from the first ticket to its PR, and
// the job's whole event stream.
func TestContractWorkAndJobs(t *testing.T) {
	webApp(t)
	gitEnv(t)
	root := t.TempDir()
	remotes, err := demo.Prepare(root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := demo.Settings(filepath.Join(root, "home"), remotes)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, err := pipeline.New(s, st, conn.NewFactory(s, nil, demo.Transports()))
	if err != nil {
		t.Fatal(err)
	}
	m.NewBackend = func() agent.Backend { return agent.NewDryRun(0) }
	defer m.Shutdown()
	sv := New(s, st, m)
	c := client{t, sv}

	check := func(name string, got any, opts contract.Options) {
		t.Helper()
		want, err := contract.Fixture("personal/" + name)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(got)
		var decoded any
		json.Unmarshal(raw, &decoded)
		for _, d := range contract.Diff(want, decoded, opts) {
			t.Errorf("%s: %s", name, d)
		}
	}
	jobOpts := contract.Options{}
	events := contract.Options{Variants: map[string]string{"events[]": "type,data.kind,data.status"}}
	work := contract.Options{Dicts: []string{"errors"}}
	me := contract.Options{Dicts: []string{"workspaces", "user.memberships", "workspaces.*.errors"}}
	check("me", c.get("/api/me"), me)
	if errs := c.get("/api/me")["workspaces"].(map[string]any)["globex"].(map[string]any)["errors"].(map[string]any); errs["jira"] != "Jira (Globex Retail) GET /myself -> 503: site down" {
		t.Errorf("%v", errs)
	}
	for name, path := range map[string]string{"work_jira": "/api/work/jira?workspace=all", "work_github_issues": "/api/work/github/issues?workspace=all",
		"work_github_prs": "/api/work/github/prs?workspace=all", "work_github_reviews": "/api/work/github/reviews?workspace=all"} {
		check(name, c.get(path), work)
	}
	ticket := c.get("/api/work/jira?workspace=all")["items"].([]any)[0].(map[string]any)
	code, created := c.post("/api/jobs", map[string]any{"source": ticket["source"], "ref": ticket["key"], "workspace": ticket["workspace"]})
	if code != 200 {
		t.Fatalf("%d %v", code, created)
	}
	check("job_created", created, jobOpts)
	jid := created["id"].(string)
	c.waitStatus(jid, "awaiting_approval")
	check("job_awaiting", c.get("/api/jobs/"+jid), events)
	check("job_diff", c.get("/api/jobs/"+jid+"/diff"), contract.Options{})
	_, _, steps := c.call("GET", "/api/jobs/"+jid+"/steps", nil)
	check("job_steps", steps, contract.Options{Variants: map[string]string{"[]": "kind"}})
	_, message := c.post("/api/jobs/"+jid+"/message", map[string]any{"text": "also update the README"})
	check("job_message", message, jobOpts)
	c.waitStatus(jid, "awaiting_approval")
	_, approved := c.post("/api/jobs/"+jid+"/approve", nil)
	check("job_approved", approved, jobOpts)
	c.waitStatus(jid, "done")
	check("job_done", c.get("/api/jobs/"+jid), events)
	// the whole event stream, as the timeline gets it
	ts := httptest.NewServer(sv.Handler())
	defer ts.Close()
	req, _ := http.NewRequest("GET", ts.URL+"/api/jobs/"+jid+"/stream", nil)
	req.Host = "localhost"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var streamed []any
	for _, msg := range readSSE(t, bufio.NewScanner(resp.Body), func(m sse) bool { return m.event == "job" }) {
		if msg.event == "event" {
			var ev any
			json.Unmarshal([]byte(msg.data), &ev)
			streamed = append(streamed, ev)
		}
	}
	check("job_events", streamed, contract.Options{Variants: map[string]string{"[]": "type,data.kind,data.status"}})
	_, _, jobs := c.call("GET", "/api/jobs", nil)
	check("jobs", jobs, jobOpts)
	_, help := c.post("/api/command", map[string]any{"text": "help"})
	check("command_help", help, contract.Options{})
	check("work_jira_after", c.get("/api/work/jira?workspace=all&refresh=true"), work)

	// the other fixtures recorded from the same demo
	check("config", c.get("/api/config"), contract.Options{Extra: []string{"agent.provider"}, Variants: map[string]string{"steps[]": "kind"}})
	_, _, workspaces := c.call("GET", "/api/workspaces", nil)
	check("workspaces", workspaces, contract.Options{})
	_, _, stepList := c.call("GET", "/api/steps", nil)
	check("steps", stepList, contract.Options{Variants: map[string]string{"[]": "kind"}})
	if _, err := os.Stat(filepath.Join(root, "home", "worktrees")); err != nil {
		t.Error("the job worked under the demo's home")
	}
}
