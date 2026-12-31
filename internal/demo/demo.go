// Package demo is `alchemica demo personal`: the dashboard with three made-up companies, Jira and
// GitHub answered in-process, git remotes on disk, and the dry-run agent. Nothing here talks to a
// real Jira, GitHub or model. The third company's sites are down, so the dashboard shows how a
// failing site looks.
package demo

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/fakes"
	"github.com/code-alchemica/alchemica/internal/steps"
)

// Port is where the demo listens unless told otherwise (the Python demo's port).
const Port = 21399

// Repos are the demo's repositories.
var Repos = []string{"code-alchemica/web-app", "code-alchemica/api", "acme-logistics/warehouse"}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type handlerFunc func(w http.ResponseWriter, r *http.Request)

func (f handlerFunc) ServeHTTP(w http.ResponseWriter, r *http.Request) { f(w, r) }

// down is a site that answers every call with a 503.
var down = handlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusServiceUnavailable)
	io.WriteString(w, "site down")
})

func issue(key, summary, status, priority, project string) map[string]any {
	return map[string]any{"key": key, "fields": map[string]any{
		"summary": summary, "status": map[string]any{"name": status}, "issuetype": map[string]any{"name": "Story"},
		"priority": map[string]any{"name": priority}, "project": map[string]any{"key": project}, "labels": []any{}, "components": []any{},
		"updated": "2026-11-14T08:00:00.000+0000",
		"description": map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{"type": "paragraph",
			"content": []any{map[string]any{"type": "text", "text": "As a user I want this."}}}}},
		"comment": map[string]any{"comments": []any{}},
	}}
}

type site struct {
	name   string
	issues []map[string]any
}

var sites = map[string]site{
	"alchemica": {"Sam Demo", []map[string]any{
		issue("WEB-142", "Add a dark mode toggle to the header", "To Do", "High", "WEB"),
		issue("API-87", "Expose /health and /ready endpoints", "To Do", "Medium", "API"),
	}},
	"acme": {"Sam Demo (Acme)", []map[string]any{
		issue("OPS-7", "Pallet scanner times out on slow Wi-Fi", "In Progress", "Highest", "OPS"),
		issue("WMS-31", "Show bin location on pick list", "To Do", "Medium", "WMS"),
		issue("WMS-29", "Export daily stock report as CSV", "To Do", "Low", "WMS"),
	}},
}

// Jira answers for a company's Jira site.
func Jira(wsID string) http.Handler {
	s, ok := sites[wsID]
	if !ok {
		return down
	}
	return handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/myself"):
			reply(w, 200, map[string]any{"displayName": s.name, "accountId": "1"})
			return
		case strings.HasSuffix(p, "/search/jql"):
			reply(w, 200, map[string]any{"issues": s.issues})
			return
		}
		for _, i := range s.issues {
			if strings.HasSuffix(p, "/issue/"+i["key"].(string)) {
				reply(w, 200, i)
				return
			}
		}
		switch {
		case strings.HasSuffix(p, "/comment"):
			reply(w, 201, map[string]any{})
		case strings.HasSuffix(p, "/transitions"):
			reply(w, 200, map[string]any{"transitions": []any{}})
		default:
			reply(w, 404, map[string]any{})
		}
	})
}

var orgs = map[string]string{"alchemica": "code-alchemica", "acme": "acme-logistics"}

// GitHub answers for a company's GitHub.
func GitHub(wsID string) http.Handler {
	org, ok := orgs[wsID]
	if !ok {
		return down
	}
	return handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, q := r.URL.Path, r.URL.Query().Get("q")
		switch {
		case p == "/user":
			reply(w, 200, map[string]any{"login": "sam-demo"})
		case p == "/search/issues" && strings.Contains(q, "is:issue"):
			items := []any{}
			if wsID == "alchemica" {
				items = append(items, map[string]any{"number": 31, "title": "Rate-limit the login endpoint", "html_url": "https://github.com/" + org + "/api/issues/31",
					"repository_url": "https://api.github.com/repos/" + org + "/api", "state": "open", "body": "", "labels": []any{}, "updated_at": "2026-11-13T09:00:00Z"})
			}
			reply(w, 200, map[string]any{"items": items})
		case p == "/search/issues" && strings.Contains(q, "review-requested"):
			items := []any{}
			if wsID == "acme" {
				items = append(items, map[string]any{"number": 12, "title": "WMS-20: Batch picking", "html_url": "https://github.com/" + org + "/warehouse/pull/12",
					"repository_url": "https://api.github.com/repos/" + org + "/warehouse", "draft": false, "user": map[string]any{"login": "dimas"}, "updated_at": "2026-11-14T01:00:00Z"})
			}
			reply(w, 200, map[string]any{"items": items})
		case p == "/search/issues":
			repo, title := "web-app", "Infinite scroll for the orders table"
			if wsID == "acme" {
				repo, title = "warehouse", "OPS-3: Retry scanner uploads"
			}
			reply(w, 200, map[string]any{"items": []any{map[string]any{"number": 58, "title": title, "html_url": "https://github.com/" + org + "/" + repo + "/pull/58",
				"repository_url": "https://api.github.com/repos/" + org + "/" + repo, "draft": false, "user": map[string]any{"login": "sam-demo"},
				"updated_at": "2026-11-14T03:00:00Z"}}})
		case strings.Contains(p, "/pulls/") && strings.Count(p, "/") == 5:
			reply(w, 200, map[string]any{"head": map[string]any{"ref": "x", "sha": "sha-" + wsID}})
		case strings.Contains(p, "/check-runs"):
			conclusion := "success"
			if strings.Contains(p, "acme") {
				conclusion = "failure"
			}
			reply(w, 200, map[string]any{"check_runs": []any{map[string]any{"name": "test", "status": "completed", "conclusion": conclusion}}})
		case strings.HasSuffix(p, "/pulls") && r.Method == "GET":
			reply(w, 200, []any{})
		case strings.HasSuffix(p, "/pulls"):
			reply(w, 201, map[string]any{"html_url": "https://github.com/" + org + "/x/pull/60", "number": 60, "draft": true})
		case strings.HasPrefix(p, "/repos/"):
			reply(w, 200, map[string]any{"default_branch": "main"})
		default:
			reply(w, 404, map[string]any{})
		}
	})
}

// Transports send each company's Jira and GitHub calls to the demo's answers.
func Transports() conn.Transports {
	return conn.Transports{
		Jira:   func(ws *config.Workspace) http.RoundTripper { return fakes.RoundTripper(Jira(ws.ID)) },
		GitHub: func(ws *config.Workspace) http.RoundTripper { return fakes.RoundTripper(GitHub(ws.ID)) },
	}
}

// Settings are the demo's: three companies whose repositories are cloned from remotes, data in home,
// the dry-run agent, and four custom steps.
func Settings(home, remotes string) (*config.Settings, error) {
	s := config.New()
	s.Title, s.Home = "Alchemica Group", home
	s.GitAuthorName, s.GitAuthorEmail = "alchemica demo", "demo@example.com"
	s.Agent.Backend = "dry-run"
	company := func(id, name, org, jiraURL string, rules ...*config.RepoRule) *config.Workspace {
		ws := config.NewWorkspace(id)
		ws.Name, ws.Org, ws.JiraBaseURL, ws.Repos = name, org, jiraURL, rules
		ws.JiraEmail, ws.JiraToken, ws.GitHubToken = "x", "x", "x"
		ws.GitBaseURL = "file://" + filepath.ToSlash(remotes)
		return ws
	}
	s.Workspaces = []*config.Workspace{
		company("alchemica", "Code Alchemica", "code-alchemica", "https://code-alchemica.atlassian.net",
			&config.RepoRule{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}, TestCommand: new("test -f ALCHEMICA_NOTES.md")},
			&config.RepoRule{Repo: "code-alchemica/api", Projects: []string{"API"}}),
		company("acme", "Acme Logistics", "acme-logistics", "https://acme-logistics.atlassian.net",
			&config.RepoRule{Repo: "acme-logistics/warehouse", Projects: []string{"OPS", "WMS"}}),
		company("globex", "Globex Retail", "globex-retail", "https://globex-retail.atlassian.net"),
	}
	for i, ws := range s.Workspaces {
		ws.Color = config.Palette[i%len(config.Palette)]
	}
	lint := &steps.Step{Name: "lint", Kind: steps.KindCmd, Cmd: "test -f ALCHEMICA_NOTES.md"}
	changelog := &steps.Step{Name: "changelog", Kind: steps.KindLLM, Message: "Add a CHANGELOG entry for {key}: {title}"}
	audit := &steps.Step{Name: "audit", Kind: steps.KindCmd, Cmd: "exit 2", OnFail: "warn", Workspaces: []string{"acme"}}
	e2e := &steps.Step{Name: "e2e", Kind: steps.KindCmd, Cmd: "echo running e2e for $ALCHEMICA_KEY && sleep 1 && echo 12 passed", Hook: "manual"}
	lint.Then(changelog)
	if err := s.Steps.Add(lint, changelog, audit, e2e); err != nil {
		return nil, err
	}
	return s, nil
}

// Prepare makes the demo's git remotes under root/remotes, starting over each time.
func Prepare(root string) (remotes string, err error) {
	for _, dir := range []string{"remotes", "seeds", "home"} {
		if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
			return "", err
		}
	}
	remotes = filepath.Join(root, "remotes")
	for _, repo := range Repos {
		if _, err := fakes.MakeRemote(remotes, repo); err != nil {
			return "", fmt.Errorf("making the demo's %s: %w", repo, err)
		}
	}
	return remotes, nil
}
