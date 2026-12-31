package pipeline

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/jira"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/principal"
	"github.com/code-alchemica/alchemica/internal/pystr"
	"github.com/code-alchemica/alchemica/internal/steps"
	"github.com/code-alchemica/alchemica/internal/store"
)

func (m *Manager) who(by *principal.Principal) *principal.Principal {
	if by == nil {
		return m.local
	}
	return by
}

func actor(p *principal.Principal) *store.Actor {
	if p == nil {
		return nil
	}
	return &store.Actor{UserID: p.UserID, Email: p.Email, Name: p.Name}
}

func (m *Manager) audit(by *principal.Principal, action, workspace, target string, detail map[string]any) error {
	return m.Store.Audit(bg, actor(by), action, store.AuditEntry{Workspace: workspace, Target: target, Detail: detail})
}

func ids(list []*config.Workspace) string {
	out := make([]string, len(list))
	for i, w := range list {
		out[i] = w.ID
	}
	return strings.Join(out, ", ")
}

// ---- which company? ------------------------------------------------------------------------------

// Resolve works out the company for a spec and normalizes its refs. It uses the requester's own
// connections, and only companies they belong to.
func (m *Manager) Resolve(ctx context.Context, spec *models.JobSpec, by *principal.Principal) (*config.Workspace, error) {
	by = m.who(by)
	c := m.Conns.ForUser(by.UserID)
	var ws *config.Workspace
	var err error
	if spec.Source != models.SourceJira || spec.Workspace != nil && *spec.Workspace != "" {
		ws, err = m.pickWorkspace(spec, by)
	} else {
		ws, err = m.jiraWorkspace(ctx, spec.Ref, c, by)
	}
	if err != nil {
		return nil, err
	}
	if !by.MemberOf(ws.ID) {
		return nil, fail(Denied, "You aren't a member of %s.", ws.Name)
	}
	spec.Workspace = &ws.ID
	if spec.Repo != nil && *spec.Repo != "" {
		q := ws.Qualify(*spec.Repo)
		spec.Repo = &q
	}
	switch spec.Source {
	case models.SourceGitHub:
		repo, num, found := strings.Cut(spec.Ref, "#")
		if !found {
			return nil, fail(Bad, "Not a GitHub issue reference: %s (expected owner/repo#123)", pystr.Repr(spec.Ref))
		}
		spec.Ref = ws.Qualify(repo) + "#" + num
		if c.GitHub[ws.ID] == nil {
			return nil, fail(Bad, "GitHub isn't connected for %s (GITHUB_TOKEN_%s or GITHUB_TOKEN).", ws.Name, config.EnvSuffix(ws.ID))
		}
	case models.SourceJira:
		if c.Jira[ws.ID] == nil {
			return nil, fail(Bad, "Jira isn't connected for %s.", ws.Name)
		}
	case models.SourceAdhoc:
		if (spec.Repo == nil || *spec.Repo == "") && ws.DefaultRepo == "" {
			return nil, fail(Bad, "An ad-hoc task needs a repo, e.g. `task api: add a /health endpoint`.")
		}
	}
	return ws, nil
}

func (m *Manager) pickWorkspace(spec *models.JobSpec, by *principal.Principal) (*config.Workspace, error) {
	if spec.Workspace != nil && *spec.Workspace != "" {
		ws := m.S.FindWorkspace(*spec.Workspace)
		if ws == nil {
			return nil, fail(Bad, "No company/workspace %s. Known: %s", pystr.Repr(*spec.Workspace), ids(m.S.Workspaces))
		}
		return ws, nil
	}
	repo := ""
	if spec.Source == models.SourceGitHub {
		repo, _, _ = strings.Cut(spec.Ref, "#")
	} else if spec.Repo != nil {
		repo = *spec.Repo
	}
	asked := spec.Ref
	if asked == "" {
		asked = repo
	}
	if strings.Contains(repo, "/") { // owner/name: the owner tells us the company
		var owners []*config.Workspace
		for _, w := range m.S.WorkspacesForRepo(repo) {
			if by.MemberOf(w.ID) {
				owners = append(owners, w)
			}
		}
		switch {
		case len(owners) == 1:
			return owners[0], nil
		case len(owners) > 1:
			return nil, fail(Bad, "%s belongs to several workspaces (%s); prefix it, e.g. `%s:%s`.", repo, ids(owners), owners[0].ID, asked)
		}
		owner, _, _ := strings.Cut(repo, "/")
		return nil, fail(Bad, "No workspace has GitHub org %s.", pystr.Repr(owner))
	}
	mine := by.VisibleWorkspaces(m.S)
	var pool []*config.Workspace
	for _, w := range mine {
		if w.GitHubEnabled() || w.GitBaseURL != "" {
			pool = append(pool, w)
		}
	}
	if len(pool) == 0 {
		pool = mine
	}
	if len(pool) == 0 {
		return nil, fail(Denied, "You aren't a member of any company yet.")
	}
	if repo != "" { // a bare repo name: prefer the company that maps it
		var mapped []*config.Workspace
		for _, w := range pool {
			if w.RuleFor(w.Qualify(repo)) != nil {
				mapped = append(mapped, w)
			}
		}
		if len(mapped) == 1 {
			return mapped[0], nil
		}
	}
	if len(pool) == 1 {
		return pool[0], nil
	}
	return nil, fail(Bad, "Several companies could own %s (%s). Prefix it with one, e.g. `%s:%s`.", pystr.Repr(asked), ids(pool), pool[0].ID, asked)
}

func (m *Manager) jiraWorkspace(ctx context.Context, key string, c *conn.Connections, by *principal.Principal) (*config.Workspace, error) {
	var withJira []*config.Workspace
	for _, w := range by.VisibleWorkspaces(m.S) {
		if c.Jira[w.ID] != nil {
			withJira = append(withJira, w)
		}
	}
	if len(withJira) == 0 {
		return nil, fail(Bad, "No workspace has Jira configured (JIRA_BASE_URL / JIRA_API_TOKEN).")
	}
	project, _, _ := strings.Cut(key, "-")
	project = pystr.Upper(project)
	var hinted []*config.Workspace
	for _, w := range withJira {
		if slices.Contains(w.JiraProjects, project) {
			hinted = append(hinted, w)
		}
	}
	if len(hinted) == 1 {
		return hinted[0], nil
	}
	pool := hinted
	if len(pool) == 0 {
		pool = withJira
	}
	if len(pool) == 1 {
		return pool[0], nil
	}
	// ask each site, side by side: a 404 or an unreachable site both mean "not here"
	found, errs := make([]bool, len(pool)), make([]string, len(pool))
	var wg sync.WaitGroup
	for i, w := range pool {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Jira[w.ID].Issue(ctx, key)
			var je *jira.Error
			switch {
			case err == nil:
				found[i] = true
			case errors.As(err, &je):
				errs[i] = err.Error()
			default:
				errs[i] = w.Name + ": " + err.Error()
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var hits []*config.Workspace
	for i, w := range pool {
		if found[i] {
			hits = append(hits, w)
		}
	}
	switch {
	case len(hits) == 1:
		return hits[0], nil
	case len(hits) > 1:
		return nil, fail(Bad, "%s exists in several companies (%s). Prefix it, e.g. `%s:%s`.", key, ids(hits), hits[0].ID, key)
	}
	return nil, fail(Bad, "%s wasn't found in any Jira site: %s", key, strings.Join(errs, "; "))
}

// ---- what people ask for ----------------------------------------------------------------------------

func firstLine(text string) string {
	lines := pystr.SplitLines(pystr.Strip(text))
	if len(lines) == 0 {
		return ""
	}
	return lines[0]
}

// Submit starts a job.
func (m *Manager) Submit(ctx context.Context, spec models.JobSpec, by *principal.Principal) (*store.Job, error) {
	by = m.who(by)
	if spec.Source == models.SourceAdhoc && pystr.Strip(spec.Instructions) == "" {
		return nil, fail(Bad, "An ad-hoc task needs instructions.")
	}
	ws, err := m.Resolve(ctx, &spec, by)
	if err != nil {
		return nil, err
	}
	if u, err := m.Store.GetUser(bg, by.UserID); err != nil {
		return nil, err
	} else if u == nil {
		if _, err := m.Store.EnsureUser(bg, by.UserID, by.Email, by.Name, by.IsGroupAdmin); err != nil {
			return nil, err
		}
	}
	what := spec.Ref
	if what == "" {
		what = "an ad-hoc task"
	}
	if err := m.requireBudget(by.UserID, ws.ID, by.Email, by, what, ""); err != nil {
		return nil, err
	}
	title := spec.Ref
	if spec.Source == models.SourceAdhoc {
		title = pystr.Head(firstLine(spec.Instructions), 120)
	}
	job, err := m.Store.CreateJob(bg, spec.Source, spec.Ref, spec, title, ws.ID, by.UserID)
	if err != nil {
		return nil, err
	}
	var repo any
	if spec.Repo != nil {
		repo = *spec.Repo
	}
	m.audit(by, "job.submit", ws.ID, job.ID, map[string]any{"ref": spec.Ref, "source": spec.Source, "repo": repo})
	m.publish("*", Message{Kind: "job", Job: job})
	m.emit(job.ID, "status", map[string]any{"status": store.Queued, "note": ws.Name})
	// the answer is the job as it is now, queued, as the Python version answered: the run starts
	// on its own goroutine and may already be under way by the time anyone looks
	m.spawn(job.ID, m.runFull)
	return job, nil
}

// Cancel stops a job, or discards one that's waiting.
func (m *Manager) Cancel(ctx context.Context, jid string, by *principal.Principal) (*store.Job, error) {
	job, err := m.getFor(jid, by, "cancel")
	if err != nil {
		return nil, err
	}
	if job.Status == store.Done || job.Status == store.Cancelled {
		return nil, fail(Bad, "Job %s is already %s.", job.ID, job.Status)
	}
	m.audit(m.who(by), "job.cancel", job.Workspace, job.ID, m.auditDetail(job, by))
	m.mu.Lock()
	t := m.tasks[job.ID]
	m.mu.Unlock()
	if t != nil {
		m.interrupt(job.ID)
		t.cancel()
		select {
		case <-t.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		if _, err := m.update(job.ID, store.Fields{"status": store.Cancelled, "stage": nil}); err != nil {
			return nil, err
		}
		m.emit(job.ID, "status", map[string]any{"status": store.Cancelled})
	}
	return m.get(job.ID)
}

// Approve pushes the job's branch and opens its pull request.
func (m *Manager) Approve(ctx context.Context, jid string, by *principal.Principal) (*store.Job, error) {
	job, err := m.getFor(jid, by, "act")
	if err != nil {
		return nil, err
	}
	if job.Status != store.Awaiting {
		return nil, fail(Bad, "Job %s is %s, not awaiting approval.", job.ID, job.Status)
	}
	detail := m.auditDetail(job, by)
	detail["branch"] = nullable(job.Branch)
	m.audit(m.who(by), "job.approve", job.Workspace, job.ID, detail)
	m.emit(job.ID, "user.approve", map[string]any{})
	queued, err := m.update(job.ID, store.Fields{"status": store.Queued})
	if err != nil {
		return nil, err
	}
	m.spawn(job.ID, m.runPublish)
	return queued, nil
}

// FollowUp sends the agent more instructions in a job.
func (m *Manager) FollowUp(ctx context.Context, jid, message string, by *principal.Principal) (*store.Job, error) {
	job, err := m.getFor(jid, by, "act")
	if err != nil {
		return nil, err
	}
	if err := requireIdleWorkspace(job, "send a follow-up"); err != nil {
		return nil, err
	}
	if err := m.requireBudget(job.OwnerID, job.Workspace, "", m.who(by), "job "+job.ID, ""); err != nil {
		return nil, err
	}
	m.audit(m.who(by), "job.follow_up", job.Workspace, job.ID, m.auditDetail(job, by))
	m.emit(job.ID, "user.message", map[string]any{"text": message})
	queued, err := m.update(job.ID, store.Fields{"status": store.Queued, "error": nil})
	if err != nil {
		return nil, err
	}
	m.spawn(job.ID, func(ctx context.Context, jid string) error { return m.runFollowup(ctx, jid, message) })
	return queued, nil
}

// Retry runs a failed or cancelled job again: its publish if that's where it stopped, else its
// agent session where it left off, else the whole job.
func (m *Manager) Retry(ctx context.Context, jid string, by *principal.Principal) (*store.Job, error) {
	job, err := m.getFor(jid, by, "act")
	if err != nil {
		return nil, err
	}
	if job.Status != store.Failed && job.Status != store.Cancelled {
		return nil, fail(Bad, "Only failed or cancelled jobs can be retried (job is %s).", job.Status)
	}
	if err := m.requireBudget(job.OwnerID, job.Workspace, "", m.who(by), "job "+job.ID, ""); err != nil {
		return nil, err
	}
	m.audit(m.who(by), "job.retry", job.Workspace, job.ID, m.auditDetail(job, by))
	m.emit(job.ID, "user.retry", map[string]any{})
	queued, err := m.update(job.ID, store.Fields{"status": store.Queued, "error": nil})
	if err != nil {
		return nil, err
	}
	hasWorkspace := job.Worktree != "" && exists(job.Worktree)
	switch {
	case job.Stage == "publish" && hasWorkspace:
		m.spawn(job.ID, m.runPublish)
	case job.SessionID != "" && hasWorkspace:
		why := job.Error
		if why == "" {
			why = "cancelled"
		}
		note := "The previous run stopped early (" + why + "). Continue the work item from where you left off."
		m.spawn(job.ID, func(ctx context.Context, jid string) error { return m.runFollowup(ctx, jid, note) })
	default:
		m.spawn(job.ID, m.runFull)
	}
	return queued, nil
}

// RunStep runs one custom step on demand in a job's worktree.
func (m *Manager) RunStep(ctx context.Context, jid, name string, by *principal.Principal) (*store.Job, error) {
	job, err := m.getFor(jid, by, "act")
	if err != nil {
		return nil, err
	}
	step := m.S.Steps.Get(name)
	if step == nil {
		var names []string
		for _, s := range m.S.Steps.All() {
			names = append(names, s.Name)
		}
		defined := strings.Join(names, ", ")
		if defined == "" {
			defined = "none"
		}
		return nil, fail(Bad, "No step named %s. Defined: %s.", pystr.Repr(name), defined)
	}
	if err := requireIdleWorkspace(job, "run "+name); err != nil {
		return nil, err
	}
	if !step.Applies(job.Workspace, job.Repo) {
		return nil, fail(Bad, "Step %s doesn't apply to %s in %s.", pystr.Repr(name), orNone(job.Repo), job.Workspace)
	}
	if step.Kind == steps.KindLLM || step.OnFail == "fix" { // it may call the agent
		if err := m.requireBudget(job.OwnerID, job.Workspace, "", m.who(by), "job "+job.ID, ""); err != nil {
			return nil, err
		}
	}
	detail := m.auditDetail(job, by)
	detail["step"] = name
	m.audit(m.who(by), "job.step", job.Workspace, job.ID, detail)
	m.emit(job.ID, "user.step", map[string]any{"name": name})
	prev := job.Status
	queued, err := m.update(job.ID, store.Fields{"status": store.Queued, "error": nil})
	if err != nil {
		return nil, err
	}
	m.spawn(job.ID, func(ctx context.Context, jid string) error { return m.runManual(ctx, jid, step, prev) })
	return queued, nil
}

// Diff is everything the job changed: {"stat", "patch"} (empty without a worktree).
func (m *Manager) Diff(ctx context.Context, jid string, by *principal.Principal) (map[string]string, error) {
	job, err := m.getFor(jid, by, "see")
	if err != nil {
		return nil, err
	}
	if job.Worktree == "" || !exists(job.Worktree) {
		return map[string]string{"stat": "", "patch": ""}, nil
	}
	return m.Git.Diff(ctx, job.Worktree, job.BaseBranch)
}

// GetJobFor returns a job the caller may see. Someone else's job looks exactly like a missing one.
func (m *Manager) GetJobFor(jid string, by *principal.Principal) (*store.Job, error) {
	return m.getFor(jid, by, "see")
}

func (m *Manager) getFor(jid string, by *principal.Principal, need string) (*store.Job, error) {
	by = m.who(by)
	job, err := m.Store.GetJob(bg, jid)
	if err != nil {
		return nil, err
	}
	if job == nil || !by.CanSee(job.OwnerID, job.Workspace) {
		return nil, fail(NotFound, "No job %s.", pystr.Repr(jid))
	}
	allowed := need == "see" || need == "act" && by.CanAct(job.OwnerID) || need == "cancel" && by.CanCancel(job.OwnerID, job.Workspace)
	if !allowed {
		m.audit(by, "access.denied", job.Workspace, job.ID, map[string]any{"wanted": need, "owner": job.OwnerID})
		return nil, fail(Denied, "Only the job's owner can do that (job %s belongs to someone else).", job.ID)
	}
	return job, nil
}

func (m *Manager) auditDetail(job *store.Job, by *principal.Principal) map[string]any {
	ref := job.Ref
	if ref == "" {
		ref = job.Title
	}
	d := map[string]any{"ref": ref}
	if by != nil && job.OwnerID != by.UserID {
		d["owner"] = job.OwnerID // acting on someone else's job (an admin)
	}
	return d
}

// requireBudget refuses work once a monthly budget it counts against is used up.
func (m *Manager) requireBudget(ownerID, workspace, email string, by *principal.Principal, what, jobID string) error {
	if m.Budgets == nil {
		return nil
	}
	over, err := m.Budgets.Exceeded(bg, ownerID, workspace, email)
	if err != nil || over == nil {
		return err
	}
	target := jobID
	if target == "" {
		target = what
	}
	m.audit(by, "budget.refused", workspace, target, map[string]any{"scope": over.Scope, "limit_usd": over.LimitUSD,
		"spent_usd": round4(over.SpentUSD), "owner": ownerID})
	if m.Notifier != nil {
		m.Notifier.BudgetRefused(ownerID, workspace, over.Label, over.SpentUSD, over.LimitUSD, what)
	}
	return fail(OverBudget, "%s", over.Refusal)
}

func requireIdleWorkspace(job *store.Job, what string) error {
	if !slices.Contains(idle, job.Status) {
		return fail(Bad, "Job %s is %s; wait for it to stop (or cancel it) before you %s.", job.ID, job.Status, what)
	}
	if job.Worktree == "" || !exists(job.Worktree) {
		return fail(Bad, "Job %s has no workspace to work in. Retry it instead.", job.ID)
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// orNone is a value as Python printed it: None when unset.
func orNone(s string) string {
	if s == "" {
		return "None"
	}
	return s
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
