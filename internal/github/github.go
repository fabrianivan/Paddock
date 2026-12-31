// Package github is a client for one company's GitHub: your issues, pull requests and review
// requests in its org, CI checks, and opening pull requests.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/creds"
	"github.com/code-alchemica/alchemica/internal/jsonv"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

const maxBody = 32 << 20

// Error is an answer from GitHub that says no (a status of 400 or more).
type Error struct {
	Status int
	msg    string
}

func (e *Error) Error() string { return e.msg }

// Client talks to one company's GitHub.
type Client struct {
	WS   *config.Workspace
	http *http.Client

	mu    sync.Mutex
	login string
}

// New returns a client for ws's GitHub that signs in with token; transport nil is the network.
func New(ws *config.Workspace, token creds.Token, transport http.RoundTripper) *Client {
	return &Client{WS: ws, http: &http.Client{
		Transport:     &creds.Transport{Base: transport, Token: token},
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Client) req(ctx context.Context, method, path string, params url.Values, body any) (any, error) {
	target := strings.TrimRight(c.WS.GitHubAPIURL, "/") + path
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		text := pystr.Head(strings.ToValidUTF8(string(raw), "�"), 300)
		return nil, &Error{Status: resp.StatusCode, msg: fmt.Sprintf("GitHub (%s) %s %s -> %d: %s", c.WS.Name, method, path, resp.StatusCode, text)}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	v, err := jsonv.DecodeBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("GitHub (%s) %s %s: the answer isn't JSON: %v", c.WS.Name, method, path, err)
	}
	return v, nil
}

// ---- identity ------------------------------------------------------------------------------

// Viewer is who the token signs in as: {"login", "name"}.
func (c *Client) Viewer(ctx context.Context) (map[string]any, error) {
	v, err := c.req(ctx, "GET", "/user", nil, nil)
	if err != nil {
		return nil, err
	}
	u := jsonv.Obj(v)
	login, ok := u["login"].(string)
	if !ok {
		return nil, fmt.Errorf("GitHub (%s) GET /user: the answer has no login", c.WS.Name)
	}
	c.mu.Lock()
	c.login = login
	c.mu.Unlock()
	return map[string]any{"login": login, "name": u["name"]}, nil
}

// Login is the signed-in account's login (asked once).
func (c *Client) Login(ctx context.Context) (string, error) {
	c.mu.Lock()
	login := c.login
	c.mu.Unlock()
	if login != "" {
		return login, nil
	}
	if _, err := c.Viewer(ctx); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.login, nil
}

// ---- lists for the dashboard ------------------------------------------------------------------

func (c *Client) search(ctx context.Context, q string, limit int) ([]any, error) {
	if c.WS.Org != "" {
		q += " org:" + c.WS.Org
	}
	v, err := c.req(ctx, "GET", "/search/issues", url.Values{"q": {q}, "per_page": {strconv.Itoa(limit)}, "sort": {"updated"}}, nil)
	if err != nil {
		return nil, err
	}
	items, _ := jsonv.Obj(v)["items"].([]any)
	return items, nil
}

// AssignedIssues lists the open issues assigned to you in the company's org.
func (c *Client) AssignedIssues(ctx context.Context) ([]models.WorkItem, error) {
	me, err := c.Login(ctx)
	if err != nil {
		return nil, err
	}
	found, err := c.search(ctx, "is:issue is:open assignee:"+me, 30)
	if err != nil {
		return nil, err
	}
	items := make([]models.WorkItem, 0, len(found))
	for _, raw := range found {
		item, err := c.issueToItem(jsonv.Obj(raw))
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// MyPRs lists your open pull requests, the first 15 with their CI checks.
func (c *Client) MyPRs(ctx context.Context, withChecks bool) ([]map[string]any, error) {
	me, err := c.Login(ctx)
	if err != nil {
		return nil, err
	}
	prs, err := c.summaries(ctx, "is:pr is:open author:"+me)
	if err != nil || !withChecks {
		return prs, err
	}
	var wg sync.WaitGroup
	for _, pr := range prs[:min(len(prs), 15)] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.attachChecks(ctx, pr) // a PR whose checks can't be read is shown without them
		}()
	}
	wg.Wait()
	return prs, nil
}

// ReviewRequests lists the open pull requests waiting for your review.
func (c *Client) ReviewRequests(ctx context.Context) ([]map[string]any, error) {
	me, err := c.Login(ctx)
	if err != nil {
		return nil, err
	}
	return c.summaries(ctx, "is:pr is:open review-requested:"+me)
}

func (c *Client) summaries(ctx context.Context, q string) ([]map[string]any, error) {
	found, err := c.search(ctx, q, 30)
	if err != nil {
		return nil, err
	}
	prs := make([]map[string]any, 0, len(found))
	for _, raw := range found {
		pr, err := c.prSummary(jsonv.Obj(raw))
		if err != nil {
			return nil, err
		}
		prs = append(prs, pr)
	}
	return prs, nil
}

// ---- single items ------------------------------------------------------------------------------

// Issue loads one issue with its latest comments; number is in decimal digits.
func (c *Client) Issue(ctx context.Context, repo, number string) (models.WorkItem, error) {
	path := "/repos/" + repo + "/issues/" + number
	v, err := c.req(ctx, "GET", path, nil, nil)
	if err != nil {
		return models.WorkItem{}, err
	}
	cv, err := c.req(ctx, "GET", path+"/comments", url.Values{"per_page": {"30"}}, nil)
	if err != nil {
		return models.WorkItem{}, err
	}
	item, err := c.issueToItem(jsonv.Obj(v))
	if err != nil {
		return models.WorkItem{}, err
	}
	comments := jsonv.List(cv)
	if len(comments) > 15 {
		comments = comments[len(comments)-15:]
	}
	item.Comments = nil
	for _, raw := range comments {
		cm := jsonv.Obj(raw)
		body := ""
		if jsonv.Truthy(cm["body"]) {
			body = jsonv.Text(cm["body"], "")
		}
		item.Comments = append(item.Comments, models.Comment{
			Author: jsonv.Text(jsonv.Obj(cm["user"])["login"], "?"), Body: body, Created: jsonv.Text(cm["created_at"], ""),
		})
	}
	return item, nil
}

// DefaultBranch is a repository's default branch (the company's default when GitHub doesn't say).
func (c *Client) DefaultBranch(ctx context.Context, repo string) (string, error) {
	v, err := c.req(ctx, "GET", "/repos/"+repo, nil, nil)
	if err != nil {
		return "", err
	}
	if b, ok := jsonv.Obj(v)["default_branch"].(string); ok && b != "" {
		return b, nil
	}
	return c.WS.DefaultBaseBranch, nil
}

// FindOpenPR returns the open pull request from branch, or nil.
func (c *Client) FindOpenPR(ctx context.Context, repo, branch string) (map[string]any, error) {
	owner, _, _ := strings.Cut(repo, "/")
	v, err := c.req(ctx, "GET", "/repos/"+repo+"/pulls", url.Values{"head": {owner + ":" + branch}, "state": {"open"}}, nil)
	if err != nil {
		return nil, err
	}
	if prs := jsonv.List(v); len(prs) > 0 {
		return jsonv.Obj(prs[0]), nil
	}
	return nil, nil
}

// CreatePR opens a pull request.
func (c *Client) CreatePR(ctx context.Context, repo, head, base, title, body string, draft bool) (map[string]any, error) {
	v, err := c.req(ctx, "POST", "/repos/"+repo+"/pulls", nil, map[string]any{"title": title, "head": head, "base": base, "body": body, "draft": draft})
	if err != nil {
		return nil, err
	}
	return jsonv.Obj(v), nil
}

// Comment comments on an issue or pull request.
func (c *Client) Comment(ctx context.Context, repo string, number int, body string) error {
	_, err := c.req(ctx, "POST", fmt.Sprintf("/repos/%s/issues/%d/comments", repo, number), nil, map[string]any{"body": body})
	return err
}

// Checks sums up CI for a commit or branch: {state: success|failure|pending|none, total, failed, pending}.
func (c *Client) Checks(ctx context.Context, repo, ref string) (map[string]any, error) {
	v, err := c.req(ctx, "GET", "/repos/"+repo+"/commits/"+ref+"/check-runs", url.Values{"per_page": {"100"}}, nil)
	if err != nil {
		return nil, err
	}
	runs := jsonv.List(jsonv.Obj(v)["check_runs"])
	if len(runs) == 0 {
		return map[string]any{"state": "none", "total": 0, "failed": []any{}, "pending": 0}, nil
	}
	failed, pending := []any{}, 0
	for _, raw := range runs {
		r := jsonv.Obj(raw)
		switch r["conclusion"] {
		case "failure", "timed_out", "cancelled", "action_required":
			failed = append(failed, r["name"])
		}
		if r["status"] != "completed" {
			pending++
		}
	}
	state := "success"
	if len(failed) > 0 {
		state = "failure"
	} else if pending > 0 {
		state = "pending"
	}
	return map[string]any{"state": state, "total": len(runs), "failed": failed, "pending": pending}, nil
}

// ---- mapping --------------------------------------------------------------------------------------

// RepoFromURL turns https://api.github.com/repos/{owner}/{repo} into owner/repo.
func RepoFromURL(apiURL string) string {
	parts := strings.Split(strings.TrimRight(apiURL, "/"), "/")
	if len(parts) < 2 {
		return apiURL
	}
	return parts[len(parts)-2] + "/" + parts[len(parts)-1]
}

func (c *Client) issueToItem(i map[string]any) (models.WorkItem, error) {
	repoURL, ok := i["repository_url"].(string)
	number, isNum := i["number"]
	if !ok || !isNum {
		return models.WorkItem{}, fmt.Errorf("GitHub (%s) sent an issue without its repository or number", c.WS.Name)
	}
	repo := RepoFromURL(repoURL)
	item := models.WorkItem{
		Source: models.SourceGitHub, Key: repo + "#" + jsonv.Str(number), URL: jsonv.Text(i["html_url"], ""),
		Status: jsonv.Text(i["state"], ""), Project: repo, RepoHint: &repo, Updated: jsonv.Text(i["updated_at"], ""), Workspace: c.WS.ID,
	}
	if jsonv.Truthy(i["title"]) {
		item.Title = jsonv.Text(i["title"], "")
	}
	if jsonv.Truthy(i["body"]) {
		item.Description = jsonv.Text(i["body"], "")
	}
	for _, raw := range jsonv.List(i["labels"]) {
		if l, ok := raw.(map[string]any); ok {
			if name, ok := l["name"].(string); ok {
				item.Labels = append(item.Labels, name)
			}
		}
	}
	return item, nil
}

func orDefault(m map[string]any, key string, def any) any {
	if v, ok := m[key]; ok {
		return v
	}
	return def
}

func (c *Client) prSummary(i map[string]any) (map[string]any, error) {
	repoURL, ok := i["repository_url"].(string)
	number, isNum := i["number"]
	if !ok || !isNum {
		return nil, fmt.Errorf("GitHub (%s) sent a pull request without its repository or number", c.WS.Name)
	}
	return map[string]any{
		"repo": RepoFromURL(repoURL), "number": number, "title": i["title"], "url": i["html_url"],
		"draft": orDefault(i, "draft", false), "author": jsonv.Obj(i["user"])["login"], "updated": i["updated_at"],
		"comments": orDefault(i, "comments", 0), "workspace": c.WS.ID,
	}, nil
}

func (c *Client) attachChecks(ctx context.Context, pr map[string]any) {
	repo, _ := pr["repo"].(string)
	v, err := c.req(ctx, "GET", "/repos/"+repo+"/pulls/"+jsonv.Str(pr["number"]), nil, nil)
	if err != nil {
		return
	}
	head := jsonv.Obj(jsonv.Obj(v)["head"])
	ref, okRef := head["ref"]
	sha, okSHA := head["sha"].(string)
	if !okRef {
		return
	}
	pr["branch"] = ref
	if !okSHA {
		return
	}
	if checks, err := c.Checks(ctx, repo, sha); err == nil {
		pr["checks"] = checks
	}
}
