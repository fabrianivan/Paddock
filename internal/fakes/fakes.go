// Package fakes stands in for Jira, GitHub and the remote git server, for tests and the demo:
// Jira and GitHub answer in-process (http.Handler), and remotes are bare repositories on disk.
package fakes

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/code-alchemica/alchemica/internal/config"
)

// RoundTripper answers requests with h, in-process: no sockets, no ports.
func RoundTripper(h http.Handler) http.RoundTripper { return roundTripper{h} }

type roundTripper struct{ h http.Handler }

func (rt roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	in := req.Clone(req.Context()) // as a server sees it: a body that's never nil, the path as sent
	if in.Body == nil {
		in.Body = http.NoBody
	}
	w := httptest.NewRecorder()
	rt.h.ServeHTTP(w, in)
	resp := w.Result()
	resp.Request = req
	return resp, nil
}

// Request is one request a fake received.
type Request struct{ Method, Path, Auth string }

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func clone(v map[string]any) map[string]any {
	raw, _ := json.Marshal(v)
	var out map[string]any
	json.Unmarshal(raw, &out)
	return out
}

// Issue is the Jira ticket most tests build: WEB-1, a dark mode toggle, with a rich-text
// description (a paragraph with bold text, a bullet list) and one comment.
func Issue() map[string]any {
	return map[string]any{
		"key": "WEB-1",
		"fields": map[string]any{
			"summary": "Add a dark mode toggle", "status": map[string]any{"name": "To Do"}, "issuetype": map[string]any{"name": "Story"},
			"priority": map[string]any{"name": "High"}, "project": map[string]any{"key": "WEB"}, "labels": []any{"frontend"},
			"components": []any{}, "updated": "2026-11-14T08:00:00.000+0000",
			"description": map[string]any{"type": "doc", "version": 1, "content": []any{
				map[string]any{"type": "paragraph", "content": []any{
					map[string]any{"type": "text", "text": "Users want a "},
					map[string]any{"type": "text", "text": "dark mode", "marks": []any{map[string]any{"type": "strong"}}},
					map[string]any{"type": "text", "text": "."}}},
				map[string]any{"type": "bulletList", "content": []any{
					map[string]any{"type": "listItem", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "toggle in the header"}}}}},
					map[string]any{"type": "listItem", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "remember the choice"}}}}}}},
			}},
			"comment": map[string]any{"comments": []any{map[string]any{
				"author": map[string]any{"displayName": "PM"}, "created": "2026-11-13T10:00:00.000+0000",
				"body": map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{"type": "paragraph", "content": []any{
					map[string]any{"type": "text", "text": "Use the system default first."}}}}},
			}}},
		},
	}
}

// MakeIssue is Issue with another key, summary and project.
func MakeIssue(key, summary, project string) map[string]any {
	issue := clone(Issue())
	issue["key"] = key
	f := issue["fields"].(map[string]any)
	f["summary"] = summary
	f["project"] = map[string]any{"key": project}
	return issue
}

// Jira is one fake Jira site.
type Jira struct {
	mu          sync.Mutex
	order       []string
	issues      map[string]map[string]any
	name        string
	comments    []any
	commented   []string
	transitions []string
	lookups     []string
	requests    []Request
	failSearch  bool
}

// NewJira is a site holding issues (nil: just WEB-1) whose user is called name.
func NewJira(issues []map[string]any, name string) *Jira {
	if issues == nil {
		issues = []map[string]any{Issue()}
	}
	if name == "" {
		name = "Dev Eloper"
	}
	j := &Jira{issues: map[string]map[string]any{}, name: name}
	for _, i := range issues {
		j.Put(i)
	}
	return j
}

// Put adds (or replaces) an issue.
func (j *Jira) Put(issue map[string]any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := issue["key"].(string)
	if _, ok := j.issues[key]; !ok {
		j.order = append(j.order, key)
	}
	j.issues[key] = issue
}

// FailSearch makes the ticket list fail (the site is down).
func (j *Jira) FailSearch(fail bool) { j.mu.Lock(); j.failSearch = fail; j.mu.Unlock() }

// Comments are the bodies of the comments posted, in order.
func (j *Jira) Comments() []any { j.mu.Lock(); defer j.mu.Unlock(); return slices.Clone(j.comments) }

// Commented are the keys of the tickets commented on.
func (j *Jira) Commented() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.commented)
}

// Transitions are the ids of the transitions made.
func (j *Jira) Transitions() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.transitions)
}

// Lookups are the keys of the tickets loaded one by one.
func (j *Jira) Lookups() []string { j.mu.Lock(); defer j.mu.Unlock(); return slices.Clone(j.lookups) }

// Requests are every request received.
func (j *Jira) Requests() []Request {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.requests)
}

func (j *Jira) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	p := r.URL.Path
	j.requests = append(j.requests, Request{r.Method, p, r.Header.Get("Authorization")})
	switch {
	case strings.HasSuffix(p, "/myself"):
		reply(w, 200, map[string]any{"displayName": j.name, "accountId": "abc"})
		return
	case strings.HasSuffix(p, "/search/jql"):
		if j.failSearch {
			w.WriteHeader(503)
			io.WriteString(w, "site down")
			return
		}
		issues := make([]any, 0, len(j.order))
		for _, k := range j.order {
			issues = append(issues, j.issues[k])
		}
		reply(w, 200, map[string]any{"issues": issues})
		return
	}
	parts := strings.Split(p, "/")
	key := ""
	if i := slices.Index(parts, "issue"); i >= 0 && i+1 < len(parts) {
		key = parts[i+1]
		if _, ok := j.issues[key]; !ok {
			reply(w, 404, map[string]any{"errorMessages": []any{"Issue does not exist"}})
			return
		}
		if strings.HasSuffix(p, "/issue/"+key) {
			j.lookups = append(j.lookups, key)
			reply(w, 200, j.issues[key])
			return
		}
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	switch {
	case strings.HasSuffix(p, "/comment"):
		j.commented = append(j.commented, key)
		j.comments = append(j.comments, body["body"])
		reply(w, 201, map[string]any{})
	case strings.HasSuffix(p, "/transitions") && r.Method == "GET":
		reply(w, 200, map[string]any{"transitions": []any{
			map[string]any{"id": "21", "name": "Start", "to": map[string]any{"name": "In Progress"}},
			map[string]any{"id": "31", "name": "Review", "to": map[string]any{"name": "In Review"}},
		}})
	case strings.HasSuffix(p, "/transitions"):
		t, _ := body["transition"].(map[string]any)
		id, _ := t["id"].(string)
		j.transitions = append(j.transitions, id)
		w.WriteHeader(204)
	default:
		reply(w, 404, map[string]any{"errorMessages": []any{p}})
	}
}

// GitHub is a fake GitHub: it opens pull requests and serves issues.
type GitHub struct {
	mu       sync.Mutex
	prs      []map[string]any
	requests []Request
}

// NewGitHub is an empty fake GitHub.
func NewGitHub() *GitHub { return &GitHub{} }

// PRs are the pull requests opened (their request bodies, with "repo").
func (g *GitHub) PRs() []map[string]any { g.mu.Lock(); defer g.mu.Unlock(); return slices.Clone(g.prs) }

// Requests are every request received.
func (g *GitHub) Requests() []Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.requests)
}

func (g *GitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := r.URL.Path
	g.requests = append(g.requests, Request{r.Method, p, r.Header.Get("Authorization")})
	repos := strings.HasPrefix(p, "/repos/")
	switch {
	case p == "/user":
		reply(w, 200, map[string]any{"login": "dev", "name": "Dev"})
		return
	case repos && strings.HasSuffix(p, "/pulls") && r.Method == "GET":
		reply(w, 200, []any{})
		return
	case repos && strings.HasSuffix(p, "/pulls"):
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		repo := strings.TrimSuffix(strings.TrimPrefix(p, "/repos/"), "/pulls")
		pr := clone(body)
		pr["repo"] = repo
		g.prs = append(g.prs, pr)
		reply(w, 201, map[string]any{"html_url": "https://github.com/" + repo + "/pull/7", "number": 7, "draft": body["draft"]})
		return
	case repos && strings.Count(p, "/") == 3:
		reply(w, 200, map[string]any{"default_branch": "main"})
		return
	case p == "/search/issues":
		reply(w, 200, map[string]any{"items": []any{}})
		return
	}
	parts := strings.Split(p, "/") // /repos/<owner>/<repo>/issues/<n>[/comments]
	if repos && len(parts) >= 6 && parts[4] == "issues" {
		if n, err := strconv.Atoi(parts[5]); err == nil && n >= 0 {
			repo := parts[2] + "/" + parts[3]
			if len(parts) == 7 && parts[6] == "comments" {
				reply(w, 200, []any{})
				return
			}
			reply(w, 200, map[string]any{"number": n, "title": fmt.Sprintf("Issue %d", n), "html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repo, n),
				"repository_url": "https://api.github.com/repos/" + repo, "state": "open", "body": "Please do the thing.",
				"labels": []any{map[string]any{"name": "alchemica"}}})
			return
		}
	}
	reply(w, 404, map[string]any{"message": p})
}

// ---- remotes ------------------------------------------------------------------------------------

// Git runs git in dir and returns its output.
func Git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// MakeRemote creates the "GitHub" repository owner/name under remotes as a bare repository with
// one commit (a README) on main, and returns its path.
func MakeRemote(remotes, repo string) (string, error) {
	bare := filepath.Join(remotes, filepath.FromSlash(repo)+".git")
	seed := filepath.Join(filepath.Dir(remotes), "seeds", filepath.FromSlash(repo))
	for _, dir := range []string{bare, seed} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	steps := [][]string{{"init", "--bare", "-b", "main"}}
	for _, s := range steps {
		if _, err := Git(bare, s...); err != nil {
			return "", err
		}
	}
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# "+repo+"\n"), 0o644); err != nil {
		return "", err
	}
	for _, s := range [][]string{{"init", "-b", "main"}, {"add", "."},
		{"-c", "user.name=alchemica", "-c", "user.email=alchemica@example.com", "commit", "-m", "init"}, {"push", bare, "main"}} {
		if _, err := Git(seed, s...); err != nil {
			return "", err
		}
	}
	return bare, nil
}

// GitIdentity is the environment that keeps the developer's own git settings out of tests: a fixed
// author and committer, and no global config.
var GitIdentity = map[string]string{
	"GIT_AUTHOR_NAME": "Test", "GIT_AUTHOR_EMAIL": "test@example.com",
	"GIT_COMMITTER_NAME": "Test", "GIT_COMMITTER_EMAIL": "test@example.com",
	"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
}

// Workspace is a company whose Jira, GitHub and git remotes are fakes: its Jira site is
// https://<id>.atlassian.test, its tokens are made up, and its repositories are cloned from
// remotes (see MakeRemote).
func Workspace(id, org, remotes string) *config.Workspace {
	ws := config.NewWorkspace(id)
	ws.Name = strings.ToUpper(id[:1]) + id[1:]
	ws.Org, ws.JiraBaseURL, ws.JiraEmail, ws.JiraToken, ws.GitHubToken = org, "https://"+id+".atlassian.test", "dev@example.com", "t", "g"
	ws.GitBaseURL = "file://" + filepath.ToSlash(remotes)
	return ws
}
