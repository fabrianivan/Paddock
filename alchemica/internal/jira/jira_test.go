package jira

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/code-alchemica/alchemica/internal/adf"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/creds"
	"github.com/code-alchemica/alchemica/internal/fakes"
)

func ws() *config.Workspace {
	w := config.NewWorkspace("acme")
	w.Name, w.Org, w.JiraBaseURL, w.JiraToken = "Acme", "acme-logistics", "https://acme.atlassian.test", "x"
	return w
}

// provider hands out "old" until asked to refresh, then "new", and records each call.
type provider struct {
	mu    sync.Mutex
	calls []bool
}

func (p *provider) token(_ context.Context, refresh bool) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, refresh)
	if refresh {
		return "new", nil
	}
	return "old", nil
}

type handlerFunc func(w http.ResponseWriter, r *http.Request)

func (f handlerFunc) ServeHTTP(w http.ResponseWriter, r *http.Request) { f(w, r) }

// test_jira_bearer_basic_and_refresh_on_401
func TestBearerBasicAndRefreshOn401(t *testing.T) {
	var seen []string
	var hosts []string
	h := handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		seen = append(seen, auth)
		hosts = append(hosts, r.URL.Host+r.URL.Path)
		if auth == "Bearer old" {
			w.WriteHeader(401)
			w.Write([]byte(`{"message": "expired"}`))
			return
		}
		w.Write([]byte(`{"displayName": "Alice", "accountId": "a"}`))
	})
	p := &provider{}
	c := New(ws(), &creds.JiraAuth{Token: p.token, CloudID: "c-1"}, fakes.RoundTripper(h))
	me, err := c.Myself(context.Background())
	if err != nil || me["name"] != "Alice" {
		t.Fatalf("%v %v", me, err)
	}
	if strings.Join(seen, ",") != "Bearer old,Bearer new" || len(p.calls) != 2 || p.calls[0] || !p.calls[1] {
		t.Errorf("exactly one refresh and retry: %v %v", seen, p.calls)
	}
	if hosts[0] != "api.atlassian.com/ex/jira/c-1/rest/api/3/myself" {
		t.Errorf("a cloud id goes through api.atlassian.com: %v", hosts)
	}

	basic := New(ws(), &creds.JiraAuth{Token: creds.Static("tok"), Email: "me@acme.test"}, fakes.RoundTripper(h))
	if _, err := basic.Myself(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("me@acme.test:tok")); seen[len(seen)-1] != want {
		t.Errorf("%q", seen[len(seen)-1])
	}
	if hosts[len(hosts)-1] != "acme.atlassian.test/rest/api/3/myself" {
		t.Errorf("without a cloud id, the site itself: %v", hosts)
	}
}

// A static token that's refused isn't tried again, and the refusal names the call.
func TestStaticTokenRefusal(t *testing.T) {
	calls := 0
	h := handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(401)
		w.Write([]byte(strings.Repeat("é", 400)))
	})
	c := New(ws(), &creds.JiraAuth{Token: creds.Static("dead")}, fakes.RoundTripper(h))
	_, err := c.Myself(context.Background())
	var je *Error
	if !errors.As(err, &je) || je.Status != 401 || calls != 1 {
		t.Fatalf("%v (%d calls)", err, calls)
	}
	if want := "Jira (Acme) GET /myself -> 401: " + strings.Repeat("é", 300); err.Error() != want {
		t.Errorf("%q", err.Error())
	}
}

func TestSearchIssueCommentTransition(t *testing.T) {
	site := fakes.NewJira([]map[string]any{fakes.Issue(), fakes.MakeIssue("WEB-2", "Second", "WEB")}, "Dev")
	w := ws()
	c := New(w, &creds.JiraAuth{Token: creds.Static("t")}, fakes.RoundTripper(site))
	ctx := context.Background()
	items, err := c.Search(ctx, "", 50)
	if err != nil || len(items) != 2 {
		t.Fatalf("%v %v", items, err)
	}
	it := items[0]
	if it.Key != "WEB-1" || it.Title != "Add a dark mode toggle" || it.Status != "To Do" || it.IssueType != "Story" || it.Priority != "High" ||
		it.Project != "WEB" || it.URL != "https://acme.atlassian.test/browse/WEB-1" || it.Workspace != "acme" || len(it.Comments) != 0 ||
		it.Labels[0] != "frontend" || it.Description != "Users want a **dark mode**.\n\n- toggle in the header\n- remember the choice" {
		t.Errorf("%+v", it)
	}
	one, err := c.Issue(ctx, "WEB-1")
	if err != nil || len(one.Comments) != 1 || one.Comments[0].Author != "PM" || one.Comments[0].Body != "Use the system default first." {
		t.Fatalf("%+v %v", one, err)
	}
	if _, err := c.Issue(ctx, "NOPE-1"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a missing ticket: %v", err)
	}
	if err := c.AddComment(ctx, "WEB-1", "PR: https://x.test/pull/1"); err != nil {
		t.Fatal(err)
	}
	if got := adf.ToText(site.Comments()[0]); got != "PR: https://x.test/pull/1" {
		t.Errorf("the comment went as rich text: %q", got)
	}
	moved, err := c.Transition(ctx, "WEB-1", "in review") // by the status it leads to, any case
	if err != nil || !moved || site.Transitions()[0] != "31" {
		t.Errorf("%v %v %v", moved, err, site.Transitions())
	}
	if moved, err := c.Transition(ctx, "WEB-1", "Shipped"); moved || err != nil {
		t.Errorf("no such transition: %v %v", moved, err)
	}

	// Jira Server (v2): /search, and comments as plain text
	w.JiraAPIVersion = 2
	v2 := New(w, &creds.JiraAuth{Token: creds.Static("t")}, fakes.RoundTripper(handlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/api/2/search" {
			rw.Write([]byte(`{"issues": []}`))
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path == "/rest/api/2/issue/WEB-1/comment" && body["body"] == "plain" {
			rw.WriteHeader(201)
			return
		}
		rw.WriteHeader(404)
	})))
	if items, err := v2.Search(ctx, "project = WEB", 5); err != nil || len(items) != 0 {
		t.Errorf("v2 search: %v %v", items, err)
	}
	if err := v2.AddComment(ctx, "WEB-1", "plain"); err != nil {
		t.Errorf("v2 comment: %v", err)
	}
}

// A ticket key stays one path segment: it can't reach another API.
func TestKeysStayInTheirSegment(t *testing.T) {
	var got string
	h := handlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.EscapedPath()
		w.WriteHeader(404)
	})
	c := New(ws(), &creds.JiraAuth{Token: creds.Static("t")}, fakes.RoundTripper(h))
	c.Issue(context.Background(), "../../../admin?x=1")
	if got != "/rest/api/3/issue/..%2F..%2F..%2Fadmin%3Fx=1" {
		t.Errorf("%s", got)
	}
}
