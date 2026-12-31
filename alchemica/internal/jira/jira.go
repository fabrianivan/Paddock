// Package jira is a client for one Jira site: Jira Cloud's v3 API by default, or v2 for Jira
// Server / Data Center ([jira] api_version = 2).
package jira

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
	"time"

	"github.com/code-alchemica/alchemica/internal/adf"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/creds"
	"github.com/code-alchemica/alchemica/internal/jsonv"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Fields are the issue fields alchemica reads.
var Fields = []string{"summary", "status", "issuetype", "priority", "project", "labels", "components", "assignee", "updated", "description"}

// maxBody bounds how much of an answer is read: a ticket list is kilobytes, not gigabytes.
const maxBody = 32 << 20

// Error is an answer from Jira that says no (a status of 400 or more).
type Error struct {
	Status int
	msg    string
}

func (e *Error) Error() string { return e.msg }

// Client talks to one company's Jira site.
type Client struct {
	WS   *config.Workspace
	v    int
	base string
	http *http.Client
}

// New returns a client for ws's Jira that signs in with auth; transport nil is the network.
func New(ws *config.Workspace, auth *creds.JiraAuth, transport http.RoundTripper) *Client {
	base := ws.JiraBaseURL
	if auth.CloudID != "" {
		base = "https://api.atlassian.com/ex/jira/" + auth.CloudID
	}
	return &Client{
		WS: ws, v: ws.JiraAPIVersion, base: strings.TrimRight(base, "/"),
		http: &http.Client{
			Transport: &creds.Transport{Base: transport, Token: auth.Token, Email: auth.Email},
			Timeout:   30 * time.Second,
			// as before, a redirect is an answer, not something to follow (and carry the token to)
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (c *Client) req(ctx context.Context, method, path string, params url.Values, body any) (any, error) {
	target := c.base + "/rest/api/" + strconv.Itoa(c.v) + path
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
	req.Header.Set("Accept", "application/json")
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
		return nil, &Error{Status: resp.StatusCode, msg: fmt.Sprintf("Jira (%s) %s %s -> %d: %s", c.WS.Name, method, path, resp.StatusCode, text)}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	v, err := jsonv.DecodeBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("Jira (%s) %s %s: the answer isn't JSON: %v", c.WS.Name, method, path, err)
	}
	return v, nil
}

// Myself is who the token signs in as: {"name", "account_id"}.
func (c *Client) Myself(ctx context.Context) (map[string]any, error) {
	v, err := c.req(ctx, "GET", "/myself", nil, nil)
	if err != nil {
		return nil, err
	}
	me := jsonv.Obj(v)
	account := me["accountId"]
	if !jsonv.Truthy(account) {
		account = me["name"]
	}
	return map[string]any{"name": me["displayName"], "account_id": account}, nil
}

// Search lists the issues a JQL query finds (jql "" is the company's own query).
func (c *Client) Search(ctx context.Context, jql string, limit int) ([]models.WorkItem, error) {
	if jql == "" {
		jql = c.WS.JiraJQL
	}
	path := "/search"
	if c.v >= 3 {
		path = "/search/jql"
	}
	v, err := c.req(ctx, "POST", path, nil, map[string]any{"jql": jql, "fields": Fields, "maxResults": limit})
	if err != nil {
		return nil, err
	}
	data, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("Jira (%s) POST %s: the answer isn't a list of issues", c.WS.Name, path)
	}
	issues, _ := data["issues"].([]any)
	items := make([]models.WorkItem, 0, len(issues))
	for _, raw := range issues {
		item, err := c.toItem(jsonv.Obj(raw), false)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// Issue loads one ticket with its latest comments.
func (c *Client) Issue(ctx context.Context, key string) (models.WorkItem, error) {
	fields := strings.Join(append(append([]string{}, Fields...), "comment"), ",")
	v, err := c.req(ctx, "GET", "/issue/"+url.PathEscape(key), url.Values{"fields": {fields}}, nil)
	if err != nil {
		return models.WorkItem{}, err
	}
	return c.toItem(jsonv.Obj(v), true)
}

// AddComment comments on a ticket (as rich text on Jira Cloud).
func (c *Client) AddComment(ctx context.Context, key, body string) error {
	var content any = body
	if c.v >= 3 {
		content = adf.FromText(body)
	}
	_, err := c.req(ctx, "POST", "/issue/"+url.PathEscape(key)+"/comment", nil, map[string]any{"body": content})
	return err
}

// Transition moves a ticket to a status, by the transition's name or the status it leads to. It
// reports false when no such transition is open from where the ticket is.
func (c *Client) Transition(ctx context.Context, key, to string) (bool, error) {
	path := "/issue/" + url.PathEscape(key) + "/transitions"
	v, err := c.req(ctx, "GET", path, nil, nil)
	if err != nil {
		return false, err
	}
	want := pystr.Lower(to)
	transitions, _ := jsonv.Obj(v)["transitions"].([]any)
	for _, raw := range transitions {
		t := jsonv.Obj(raw)
		if pystr.Lower(jsonv.Text(t["name"], "")) == want || pystr.Lower(jsonv.Text(jsonv.Obj(t["to"])["name"], "")) == want {
			_, err := c.req(ctx, "POST", path, nil, map[string]any{"transition": map[string]any{"id": t["id"]}})
			return err == nil, err
		}
	}
	return false, nil
}

func (c *Client) toItem(issue map[string]any, withComments bool) (models.WorkItem, error) {
	key, ok := issue["key"].(string)
	if !ok {
		return models.WorkItem{}, fmt.Errorf("Jira (%s) sent an issue without a key", c.WS.Name)
	}
	f := jsonv.Obj(issue["fields"])
	item := models.WorkItem{
		Source: models.SourceJira, Key: key, URL: c.WS.JiraBaseURL + "/browse/" + key,
		Status: jsonv.Text(jsonv.Obj(f["status"])["name"], ""), Description: adf.ToText(f["description"]),
		IssueType: jsonv.Text(jsonv.Obj(f["issuetype"])["name"], ""), Priority: jsonv.Text(jsonv.Obj(f["priority"])["name"], ""),
		Project: jsonv.Text(jsonv.Obj(f["project"])["key"], ""), Updated: jsonv.Text(f["updated"], ""), Workspace: c.WS.ID,
	}
	if jsonv.Truthy(f["summary"]) {
		item.Title = jsonv.Text(f["summary"], "")
	}
	labels, _ := f["labels"].([]any)
	for _, l := range labels {
		if s, ok := l.(string); ok {
			item.Labels = append(item.Labels, s)
		}
	}
	components, _ := f["components"].([]any)
	for _, comp := range components {
		item.Components = append(item.Components, jsonv.Text(jsonv.Obj(comp)["name"], ""))
	}
	if withComments {
		comments, _ := jsonv.Obj(f["comment"])["comments"].([]any)
		if len(comments) > 15 {
			comments = comments[len(comments)-15:]
		}
		for _, raw := range comments {
			cm := jsonv.Obj(raw)
			item.Comments = append(item.Comments, models.Comment{
				Author: jsonv.Text(jsonv.Obj(cm["author"])["displayName"], "?"), Body: adf.ToText(cm["body"]), Created: jsonv.Text(cm["created"], ""),
			})
		}
	}
	return item, nil
}
