package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/creds"
	"github.com/code-alchemica/alchemica/internal/fakes"
)

func ws() *config.Workspace {
	w := config.NewWorkspace("acme")
	w.Name, w.Org, w.GitHubToken = "Acme", "acme-logistics", "x"
	return w
}

type handlerFunc func(w http.ResponseWriter, r *http.Request)

func (f handlerFunc) ServeHTTP(w http.ResponseWriter, r *http.Request) { f(w, r) }

func send(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// test_static_token_401_is_not_retried
func TestStaticToken401IsNotRetried(t *testing.T) {
	calls := 0
	c := New(ws(), creds.Static("dead"), fakes.RoundTripper(handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		send(w, 401, map[string]any{})
	})))
	if _, err := c.Viewer(context.Background()); err == nil || !strings.Contains(err.Error(), "401") || calls != 1 {
		t.Errorf("%v, %d calls", err, calls)
	}
}

// test_github_asks_provider_per_request
func TestAsksProviderPerRequest(t *testing.T) {
	var mu sync.Mutex
	var calls []bool
	token := func(_ context.Context, refresh bool) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, refresh)
		return "old", nil
	}
	c := New(ws(), token, fakes.RoundTripper(handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer old" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			send(w, 400, nil)
			return
		}
		send(w, 200, map[string]any{"login": "alice"})
	})))
	for range 2 {
		if _, err := c.Viewer(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(calls) != 2 || calls[0] || calls[1] {
		t.Errorf("%v", calls)
	}
}

// The dashboard's lists: searches within the company's org, with CI checks for the first 15 PRs.
func TestWorkLists(t *testing.T) {
	var queries []string
	var mu sync.Mutex
	c := New(ws(), creds.Static("t"), fakes.RoundTripper(handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := r.URL.Path
		switch {
		case p == "/user":
			send(w, 200, map[string]any{"login": "sam", "name": nil})
		case p == "/search/issues":
			q := r.URL.Query().Get("q")
			queries = append(queries, q+" per_page="+r.URL.Query().Get("per_page")+" sort="+r.URL.Query().Get("sort"))
			var items []any
			n := 1
			if strings.Contains(q, "author:") {
				n = 17
			}
			for i := 1; i <= n; i++ {
				items = append(items, map[string]any{"number": i, "title": fmt.Sprintf("Item %d", i), "html_url": fmt.Sprintf("https://github.com/acme-logistics/api/pull/%d", i),
					"repository_url": "https://api.github.com/repos/acme-logistics/api", "state": "open", "body": nil,
					"labels": []any{map[string]any{"name": "bug"}, "loose"}, "user": map[string]any{"login": "sam"}, "updated_at": "2026-11-14T03:00:00Z"})
			}
			send(w, 200, map[string]any{"items": items})
		case strings.HasPrefix(p, "/repos/acme-logistics/api/pulls/"):
			n := strings.TrimPrefix(p, "/repos/acme-logistics/api/pulls/")
			if n == "2" {
				send(w, 500, nil) // one PR's details fail: it's shown without checks
				return
			}
			send(w, 200, map[string]any{"head": map[string]any{"ref": "feature-" + n, "sha": "sha" + n}})
		case strings.HasSuffix(p, "/check-runs"):
			runs := []any{map[string]any{"name": "test", "status": "completed", "conclusion": "success"}}
			switch {
			case strings.Contains(p, "sha1/"):
				runs = append(runs, map[string]any{"name": "lint", "status": "completed", "conclusion": "timed_out"})
			case strings.Contains(p, "sha3/"):
				runs = append(runs, map[string]any{"name": "e2e", "status": "in_progress"})
			case strings.Contains(p, "sha4/"):
				runs = nil
			}
			send(w, 200, map[string]any{"check_runs": runs})
		default:
			send(w, 404, nil)
		}
	})))
	ctx := context.Background()
	issues, err := c.AssignedIssues(ctx)
	if err != nil || len(issues) != 1 {
		t.Fatalf("%v %v", issues, err)
	}
	if i := issues[0]; i.Key != "acme-logistics/api#1" || *i.RepoHint != "acme-logistics/api" || i.Project != "acme-logistics/api" ||
		i.Description != "" || len(i.Labels) != 1 || i.Labels[0] != "bug" || i.Workspace != "acme" {
		t.Errorf("%+v", i)
	}
	prs, err := c.MyPRs(ctx, true)
	if err != nil || len(prs) != 17 {
		t.Fatalf("%d %v", len(prs), err)
	}
	if prs[0]["branch"] != "feature-1" || prs[0]["checks"].(map[string]any)["state"] != "failure" {
		t.Errorf("%v", prs[0])
	}
	if failed := prs[0]["checks"].(map[string]any)["failed"].([]any); len(failed) != 1 || failed[0] != "lint" {
		t.Errorf("%v", failed)
	}
	if _, ok := prs[1]["checks"]; ok {
		t.Errorf("a PR whose details failed has no checks: %v", prs[1])
	}
	if prs[2]["checks"].(map[string]any)["state"] != "pending" || prs[3]["checks"].(map[string]any)["state"] != "none" || prs[4]["checks"].(map[string]any)["state"] != "success" {
		t.Errorf("states: %v %v %v", prs[2]["checks"], prs[3]["checks"], prs[4]["checks"])
	}
	if _, ok := prs[15]["checks"]; ok {
		t.Errorf("only the first 15 get checks")
	}
	raw, _ := json.Marshal(prs[0])
	if !strings.Contains(string(raw), `"number":1,`) || !strings.Contains(string(raw), `"draft":false`) || !strings.Contains(string(raw), `"comments":0`) {
		t.Errorf("%s", raw)
	}
	if _, err := c.ReviewRequests(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"is:issue is:open assignee:sam org:acme-logistics per_page=30 sort=updated",
		"is:pr is:open author:sam org:acme-logistics per_page=30 sort=updated",
		"is:pr is:open review-requested:sam org:acme-logistics per_page=30 sort=updated",
	}
	if strings.Join(queries, "\n") != strings.Join(want, "\n") {
		t.Errorf("%q", queries)
	}
}

func TestSingleItems(t *testing.T) {
	gh := fakes.NewGitHub()
	w := ws()
	c := New(w, creds.Static("t"), fakes.RoundTripper(gh))
	ctx := context.Background()
	item, err := c.Issue(ctx, "acme-logistics/api", "42")
	if err != nil || item.Key != "acme-logistics/api#42" || item.Title != "Issue 42" || item.Description != "Please do the thing." || item.Labels[0] != "alchemica" {
		t.Fatalf("%+v %v", item, err)
	}
	if b, err := c.DefaultBranch(ctx, "acme-logistics/api"); b != "main" || err != nil {
		t.Errorf("%q %v", b, err)
	}
	pr, err := c.CreatePR(ctx, "acme-logistics/api", "alchemica/x", "main", "T", "B", true)
	if err != nil || pr["html_url"] != "https://github.com/acme-logistics/api/pull/7" || gh.PRs()[0]["draft"] != true {
		t.Errorf("%v %v", pr, err)
	}
	if found, err := c.FindOpenPR(ctx, "acme-logistics/api", "alchemica/x"); found != nil || err != nil {
		t.Errorf("%v %v", found, err)
	}

	// the newest 15 comments, oldest first; GitHub's default branch, or the company's
	var comments []any
	for i := 1; i <= 20; i++ {
		comments = append(comments, map[string]any{"user": map[string]any{"login": fmt.Sprint("u", i)}, "body": fmt.Sprint("c", i), "created_at": "2026"})
	}
	c = New(w, creds.Static("t"), fakes.RoundTripper(handlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/comments"):
			if r.URL.Query().Get("per_page") != "30" {
				send(rw, 400, nil)
				return
			}
			send(rw, 200, comments)
		case strings.HasSuffix(r.URL.Path, "/issues/5"):
			send(rw, 200, map[string]any{"number": 5, "repository_url": "https://api.github.com/repos/o/r"})
		case r.URL.Path == "/repos/o/r/pulls":
			if r.URL.Query().Get("head") != "o:feature" || r.URL.Query().Get("state") != "open" {
				send(rw, 400, nil)
				return
			}
			send(rw, 200, []any{map[string]any{"number": 3}})
		default:
			send(rw, 200, map[string]any{"default_branch": nil})
		}
	})))
	w.DefaultBaseBranch = "develop"
	item, err = c.Issue(ctx, "o/r", "5")
	if err != nil || len(item.Comments) != 15 || item.Comments[0].Author != "u6" || item.Comments[14].Body != "c20" {
		t.Errorf("%+v %v", item.Comments, err)
	}
	if b, _ := c.DefaultBranch(ctx, "o/r"); b != "develop" {
		t.Errorf("%q", b)
	}
	if found, _ := c.FindOpenPR(ctx, "o/r", "feature"); fmt.Sprint(found["number"]) != "3" {
		t.Errorf("%v", found)
	}
}

func TestRepoFromURL(t *testing.T) {
	for in, want := range map[string]string{"https://api.github.com/repos/o/r": "o/r", "https://ghe.test/api/v3/repos/o/r/": "o/r"} {
		if got := RepoFromURL(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}
