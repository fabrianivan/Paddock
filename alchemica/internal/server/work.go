package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/github"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/principal"
	"github.com/code-alchemica/alchemica/internal/store"
)

const (
	workTTL = time.Minute     // each person's lists, per company; ?refresh=1 asks again
	meTTL   = 5 * time.Minute // who you are on each site
)

// cache keeps what each person's Jira and GitHub said, per company, for a while.
type cache struct {
	mu      sync.Mutex
	entries map[[3]string]cached
}

type cached struct {
	at    time.Time
	value any
}

func (c *cache) get(ctx context.Context, user, kind, ws string, refresh bool, ttl time.Duration, fetch func(context.Context) (any, error)) (any, error) {
	key := [3]string{user, kind, ws}
	c.mu.Lock()
	hit, ok := c.entries[key]
	c.mu.Unlock()
	if ok && !refresh && time.Since(hit.at) < ttl {
		return hit.value, nil
	}
	v, err := fetch(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[[3]string]cached{}
	}
	c.entries[key] = cached{time.Now(), v}
	c.mu.Unlock()
	return v, nil
}

// forget drops a person's cached lists (after they connect or disconnect an account).
func (c *cache) forget(user string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.entries {
		if k[0] == user {
			delete(c.entries, k)
		}
	}
}

// ---- query parameters, as FastAPI read them -------------------------------------------------------

// boolParam reads a yes/no query parameter: 1, true, on, yes or 0, false, off, no (any case).
// Anything else is refused (422), as it was.
func boolParam(w http.ResponseWriter, r *http.Request, name string, def bool) (bool, bool) {
	raw, ok := r.URL.Query()[name]
	if !ok {
		return def, true
	}
	switch strings.ToLower(raw[len(raw)-1]) {
	case "1", "true", "on", "yes", "t", "y":
		return true, true
	case "0", "false", "off", "no", "f", "n":
		return false, true
	}
	fail(w, http.StatusUnprocessableEntity, fmt.Sprintf("%s should be true or false", name))
	return false, false
}

func intParam(w http.ResponseWriter, r *http.Request, name string, def int) (int, bool) {
	raw, ok := r.URL.Query()[name]
	if !ok {
		return def, true
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw[len(raw)-1]))
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, fmt.Sprintf("%s should be a whole number", name))
		return 0, false
	}
	return n, true
}

// ---- your work, across companies ---------------------------------------------------------------------

// scope is the companies a list covers: all of the person's, or one of them ("" or "all": all).
func (sv *Server) scope(p *principal.Principal, workspace string) ([]*config.Workspace, error) {
	mine := p.VisibleWorkspaces(sv.S)
	if workspace == "" || workspace == "all" {
		return mine, nil
	}
	ws := sv.S.FindWorkspace(workspace)
	for _, m := range mine {
		if m == ws {
			return []*config.Workspace{ws}, nil
		}
	}
	return nil, errNoWorkspace(workspace)
}

type errNoWorkspace string

func (e errNoWorkspace) Error() string { return "No workspace " + string(e) }

type fetchFunc func(ctx context.Context, ws *config.Workspace) ([]map[string]any, error)

// fanOut runs fetch with the person's clients for every company in scope, side by side. One site
// failing doesn't hide the others: its error goes into "errors".
func (sv *Server) fanOut(w http.ResponseWriter, r *http.Request, p *principal.Principal, kind, which string, fetch fetchFunc) (map[string]any, []map[string]any, bool) {
	refresh, ok := boolParam(w, r, "refresh", false)
	if !ok {
		return nil, nil, false
	}
	workspace := r.URL.Query().Get("workspace")
	targets, err := sv.scope(p, workspace)
	if err != nil {
		fail(w, http.StatusNotFound, err.Error())
		return nil, nil, false
	}
	c := sv.Conns.ForUser(p.UserID)
	has := func(ws *config.Workspace) bool {
		if which == "jira" {
			return c.Jira[ws.ID] != nil
		}
		return c.GitHub[ws.ID] != nil
	}
	results := make([][]map[string]any, len(targets))
	errs := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, ws := range targets {
		if !has(ws) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := sv.cache.get(r.Context(), p.UserID, kind, ws.ID, refresh, workTTL, func(ctx context.Context) (any, error) { return fetch(ctx, ws) })
			if err != nil {
				mu.Lock()
				errs[ws.ID] = err.Error()
				mu.Unlock()
				return
			}
			results[i] = v.([]map[string]any)
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	items := []map[string]any{}
	for i, ws := range targets { // config order; companies that share a GitHub org list an item once
		for _, item := range results[i] {
			key, _ := item["url"].(string)
			if key == "" {
				key = fmt.Sprintf("%s:%v", ws.ID, item["key"])
			}
			if !seen[key] {
				seen[key] = true
				items = append(items, item)
			}
		}
	}
	enabled := []string{}
	for _, ws := range targets {
		if has(ws) {
			enabled = append(enabled, ws.ID)
		}
	}
	return map[string]any{"enabled": len(enabled) > 0, "workspaces": enabled, "errors": errs}, items, true
}

func visibility(p *principal.Principal) *store.Visibility {
	if p.IsGroupAdmin {
		return nil
	}
	return &store.Visibility{UserID: p.UserID, AdminOf: p.AdminWorkspaces()}
}

// latestJobs is each ticket's newest job the person may see: {"<workspace>:<ref>": {id, status, pr_url}}.
func (sv *Server) latestJobs(ctx context.Context, p *principal.Principal) (map[string]any, error) {
	jobs, err := sv.Store.ListJobs(ctx, 500, visibility(p))
	if err != nil {
		return nil, err
	}
	latest := map[string]any{}
	for _, j := range jobs { // newest first
		key := j.Workspace + ":" + j.Ref
		if _, ok := latest[key]; j.Ref != "" && !ok {
			latest[key] = map[string]any{"id": j.ID, "status": j.Status, "pr_url": nullable(j.PRURL)}
		}
	}
	return latest, nil
}

// itemMap is a work item as the API shows it, with the repo it would be built in.
func itemMap(item models.WorkItem, repo string) map[string]any {
	raw, _ := json.Marshal(item)
	var m map[string]any
	json.Unmarshal(raw, &m)
	m["repo"] = nullable(repo)
	return m
}

// withJobs adds each item's latest job (null when none), on copies: the cached items stay as
// they are.
func (sv *Server) withJobs(w http.ResponseWriter, r *http.Request, p *principal.Principal, data map[string]any, items []map[string]any) {
	latest, err := sv.latestJobs(r.Context(), p)
	if err != nil {
		serverError(w, err)
		return
	}
	out := make([]map[string]any, len(items))
	for i, item := range items {
		cp := make(map[string]any, len(item)+1)
		for k, v := range item {
			cp[k] = v
		}
		cp["job"] = latest[fmt.Sprintf("%v:%v", item["workspace"], item["key"])]
		out[i] = cp
	}
	data["items"] = out
	writeJSON(w, http.StatusOK, data)
}

func (sv *Server) workJira(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	c := sv.Conns.ForUser(p.UserID)
	data, items, ok := sv.fanOut(w, r, p, "jira", "jira", func(ctx context.Context, ws *config.Workspace) ([]map[string]any, error) {
		found, err := c.Jira[ws.ID].Search(ctx, "", 50)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(found))
		for _, item := range found {
			out = append(out, itemMap(item, ws.ResolveRepo(&item)))
		}
		return out, nil
	})
	if ok {
		sv.withJobs(w, r, p, data, items)
	}
}

func (sv *Server) workIssues(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	c := sv.Conns.ForUser(p.UserID)
	data, items, ok := sv.fanOut(w, r, p, "issues", "gh", func(ctx context.Context, ws *config.Workspace) ([]map[string]any, error) {
		found, err := c.GitHub[ws.ID].AssignedIssues(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, 0, len(found))
		for _, item := range found {
			repo := ""
			if item.RepoHint != nil {
				repo = *item.RepoHint
			}
			out = append(out, itemMap(item, repo))
		}
		return out, nil
	})
	if ok {
		sv.withJobs(w, r, p, data, items)
	}
}

func (sv *Server) prList(w http.ResponseWriter, r *http.Request, p *principal.Principal, kind string, list func(*github.Client, context.Context) ([]map[string]any, error)) {
	c := sv.Conns.ForUser(p.UserID)
	data, items, ok := sv.fanOut(w, r, p, kind, "gh", func(ctx context.Context, ws *config.Workspace) ([]map[string]any, error) {
		return list(c.GitHub[ws.ID], ctx)
	})
	if ok {
		data["items"] = items
		writeJSON(w, http.StatusOK, data)
	}
}

func (sv *Server) workPRs(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	sv.prList(w, r, p, "prs", func(c *github.Client, ctx context.Context) ([]map[string]any, error) { return c.MyPRs(ctx, true) })
}

func (sv *Server) workReviews(w http.ResponseWriter, r *http.Request, p *principal.Principal) {
	sv.prList(w, r, p, "reviews", func(c *github.Client, ctx context.Context) ([]map[string]any, error) { return c.ReviewRequests(ctx) })
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
