package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/code-alchemica/alchemica/internal/agent"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/github"
	"github.com/code-alchemica/alchemica/internal/jira"
	"github.com/code-alchemica/alchemica/internal/jsonv"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pystr"
	"github.com/code-alchemica/alchemica/internal/steps"
	"github.com/code-alchemica/alchemica/internal/store"
)

func (m *Manager) ws(job *store.Job) *config.Workspace {
	if ws := m.S.FindWorkspace(job.Workspace); ws != nil {
		return ws
	}
	return m.S.Default()
}

// ownerConn: a job always talks to Jira, GitHub and git as its owner, whoever pressed the button.
func (m *Manager) ownerConn(job *store.Job) *conn.Connections {
	owner := job.OwnerID
	if owner == "" {
		owner = m.local.UserID
	}
	return m.Conns.ForUser(owner)
}

func (m *Manager) clients(job *store.Job, ws *config.Workspace) (*jira.Client, *github.Client) {
	c := m.ownerConn(job)
	return c.Jira[ws.ID], c.GitHub[ws.ID]
}

func (m *Manager) agentContext(job *store.Job) agent.Context {
	key := job.Ref
	if key == "" {
		key = job.ID
	}
	return agent.Context{Org: m.ws(job).Name, Repo: job.Repo, Branch: job.Branch, Base: job.BaseBranch, Key: key}
}

// ---- the runs ---------------------------------------------------------------------------------------

func (m *Manager) runFull(ctx context.Context, jid string) error {
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	spec := job.Spec
	ws := m.ws(job)
	jc, gh := m.clients(job, ws)

	// 1. ticket
	if err := m.stage(jid, "ticket", "start", ws.Name); err != nil {
		return err
	}
	item, err := m.loadItem(ctx, spec, ws, job)
	if err != nil {
		return err
	}
	if _, err := m.update(jid, store.Fields{"title": item.Title, "url": item.URL}); err != nil {
		return err
	}
	m.emit(jid, "ticket", ticketEvent(item))
	if spec.Source == models.SourceJira && jc != nil && ws.JiraTransitionOnStart != "" {
		moved, err := jc.Transition(ctx, item.Key, ws.JiraTransitionOnStart)
		if err != nil {
			return err
		}
		outcome := "not available"
		if moved {
			outcome = "done"
		}
		m.emit(jid, "log", map[string]any{"stream": "jira", "line": fmt.Sprintf("transition to %s: %s", pystr.Repr(ws.JiraTransitionOnStart), outcome)})
	}
	if err := m.stage(jid, "ticket", "done", item.Key); err != nil {
		return err
	}

	// 2. workspace
	if err := m.stage(jid, "workspace", "start", ""); err != nil {
		return err
	}
	repo := ""
	if spec.Repo != nil && *spec.Repo != "" {
		repo = ws.Qualify(*spec.Repo)
	} else {
		repo = ws.ResolveRepo(&item)
	}
	if repo == "" {
		return fail(Bad, "No repository mapped for %s in %s. Add a [[workspaces.repos]] rule, a `repo:<name>` label on the ticket, "+
			"or pass a repo explicitly (`build KEY in owner/repo`).", item.Key, ws.Name)
	}
	if (spec.Repo == nil || *spec.Repo == "") && (item.RepoHint == nil || *item.RepoHint == "") && !ws.MayUseRepo(repo) { // chosen from ticket data
		return fail(Bad, "%s isn't one of %s's repositories, so this ticket can't be built there.", repo, ws.Name)
	}
	rule := ws.RuleFor(repo)
	base := ""
	if spec.BaseBranch != nil {
		base = *spec.BaseBranch
	}
	if base == "" && rule != nil && rule.BaseBranch != nil {
		base = *rule.BaseBranch
	}
	if base == "" {
		if gh != nil {
			if base, err = gh.DefaultBranch(ctx, repo); err != nil {
				return err
			}
		} else {
			base = ws.DefaultBaseBranch
		}
	}
	branch := job.Branch
	if branch == "" {
		branch = m.S.BranchPrefix + models.Slugify(item.Key, 30) + "-" + models.Slugify(item.Title, 32)
	}
	token, err := m.ownerConn(job).GitHubToken(ctx, ws)
	if err != nil {
		return err
	}
	if m.Sandbox.IsolatedCheckout() {
		return fail(Bad, "this build of alchemica has no isolated per-job checkouts yet (the Docker sandbox arrives with phase P5)")
	}
	wt, err := m.Git.PrepareWorktree(ctx, ws, repo, branch, base, m.logger(jid, "git"), token)
	if err != nil {
		return err
	}
	if _, err := m.update(jid, store.Fields{"repo": repo, "base_branch": base, "branch": branch, "worktree": wt}); err != nil {
		return err
	}
	if rule != nil && rule.SetupCommand != nil && *rule.SetupCommand != "" {
		box, err := m.box(ctx, jid)
		if err != nil {
			return err
		}
		code, _, err := m.Sandbox.Exec(ctx, box, *rule.SetupCommand, m.logger(jid, "setup"), nil, 30*time.Minute)
		if err != nil {
			return err
		}
		if code != 0 {
			m.emit(jid, "log", map[string]any{"stream": "setup", "line": fmt.Sprintf("setup command exited %d; continuing", code)})
		}
	}
	if err := m.stage(jid, "workspace", "done", repo+" @ "+branch); err != nil {
		return err
	}
	if err := m.runHook(ctx, jid, "after_workspace", true); err != nil {
		return err
	}

	// 3. agent
	if job, err = m.get(jid); err != nil {
		return err
	}
	outcome, err := m.agent(ctx, jid, BuildPrompt(item, spec, repo, base), m.agentContext(job), "", "")
	if err != nil {
		return err
	}
	if outcome.IsError {
		return fail(Bad, "%s", AgentFailure(outcome, m.Sandbox.Metered()))
	}
	if err := m.runHook(ctx, jid, "after_agent", true); err != nil {
		return err
	}

	// 4. checks (and let the agent fix what it broke), then the after_checks steps
	if err := m.checksLoop(ctx, jid, rule); err != nil {
		return err
	}
	if err := m.runHook(ctx, jid, "after_checks", true); err != nil {
		return err
	}

	// 5. review / publish
	return m.finish(ctx, jid, spec)
}

func (m *Manager) runFollowup(ctx context.Context, jid, message string) error {
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	outcome, err := m.agent(ctx, jid, message, m.agentContext(job), job.SessionID, "")
	if err != nil {
		return err
	}
	if outcome.IsError {
		return fail(Bad, "%s", AgentFailure(outcome, m.Sandbox.Metered()))
	}
	if err := m.checksLoop(ctx, jid, m.ws(job).RuleFor(job.Repo)); err != nil {
		return err
	}
	if err := m.runHook(ctx, jid, "after_checks", true); err != nil {
		return err
	}
	return m.finish(ctx, jid, job.Spec)
}

func (m *Manager) runPublish(ctx context.Context, jid string) error {
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	if job.Stage != "publish" {
		if err := m.stage(jid, "review", "done", "approved"); err != nil {
			return err
		}
	}
	if _, err := m.update(jid, store.Fields{"status": store.Publishing}); err != nil {
		return err
	}
	m.emit(jid, "status", map[string]any{"status": store.Publishing})
	return m.doPublish(ctx, jid)
}

func (m *Manager) runManual(ctx context.Context, jid string, step *steps.Step, prev string) error {
	status, err := m.runStep(ctx, jid, step)
	if err != nil {
		return err
	}
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	changed, err := m.Git.IsDirty(ctx, job.Worktree)
	if err != nil {
		return err
	}
	now := prev
	if (prev == store.Done || prev == store.Awaiting) && (changed || step.Kind == steps.KindLLM) {
		now = store.Awaiting // there may be new work to push
	}
	var stage any
	if now == store.Awaiting {
		stage = "review"
	}
	if _, err := m.update(jid, store.Fields{"status": now, "stage": stage}); err != nil {
		return err
	}
	// back where it was: tell the timeline, but don't announce the old status as news
	data := map[string]any{"status": now, "note": "step " + step.Name + ": " + status}
	if now == prev {
		data["unchanged"] = true
	}
	m.emit(jid, "status", data)
	return nil
}

// ---- stage helpers ------------------------------------------------------------------------------

func ticketEvent(item models.WorkItem) map[string]any {
	raw, _ := json.Marshal(item)
	var data map[string]any
	json.Unmarshal(raw, &data)
	data["comments"] = len(item.Comments)
	return data
}

func (m *Manager) loadItem(ctx context.Context, spec models.JobSpec, ws *config.Workspace, job *store.Job) (models.WorkItem, error) {
	jc, gh := m.clients(job, ws)
	switch spec.Source {
	case models.SourceJira:
		if jc == nil {
			return models.WorkItem{}, fail(Bad, "The job's owner has no Jira connection for %s. Reconnect Jira, then retry.", ws.Name)
		}
		return jc.Issue(ctx, spec.Ref)
	case models.SourceGitHub:
		if gh == nil {
			return models.WorkItem{}, fail(Bad, "The job's owner has no GitHub connection for %s. Reconnect GitHub, then retry.", ws.Name)
		}
		repo, number, ok := models.ParseGitHubIssue(spec.Ref)
		if !ok {
			return models.WorkItem{}, fail(Bad, "Not a GitHub issue reference: %s (expected owner/repo#123)", pystr.Repr(spec.Ref))
		}
		return gh.Issue(ctx, repo, number)
	}
	return models.WorkItem{Source: models.SourceAdhoc, Key: "task-" + job.ID, Title: pystr.Head(firstLine(spec.Instructions), 120),
		Description: spec.Instructions, Workspace: ws.ID}, nil
}

// agent runs the agent once, in the job's sandbox, and adds what it cost and how many turns it
// took to the job.
func (m *Manager) agent(ctx context.Context, jid, prompt string, actx agent.Context, resume, label string) (agent.Outcome, error) {
	job, err := m.get(jid)
	if err != nil {
		return agent.Outcome{}, err
	}
	// a job queued before a limit was reached stops here
	if err := m.requireBudget(job.OwnerID, job.Workspace, "", nil, "job "+jid, jid); err != nil {
		return agent.Outcome{}, err
	}
	if label == "" && resume != "" {
		label = "resuming session"
	}
	if err := m.stage(jid, "agent", "start", label); err != nil {
		return agent.Outcome{}, err
	}
	box, err := m.box(ctx, jid)
	if err != nil {
		return agent.Outcome{}, err
	}
	emit := func(typ string, data map[string]any) {
		m.emit(jid, typ, data)
		if typ == "agent.init" && jsonv.Truthy(data["session_id"]) {
			m.update(jid, store.Fields{"session_id": jsonv.Str(data["session_id"])})
		}
	}
	outcome, err := m.Sandbox.Agent(ctx, box, prompt, actx, emit, resume)
	if err != nil {
		return agent.Outcome{}, err
	}
	if job, err = m.get(jid); err != nil {
		return agent.Outcome{}, err
	}
	cost := job.CostUSD + outcome.CostUSD
	if m.Sandbox.Metered() { // the metered calls are the bill
		if cost, err = m.Store.JobSpent(bg, jid); err != nil {
			return agent.Outcome{}, err
		}
	} else if err := m.Store.RecordLocalUsage(bg, jid, job.OwnerID, job.Workspace, m.S.Agent.Model, outcome.CostUSD); err != nil {
		return agent.Outcome{}, err
	}
	session, summary := outcome.SessionID, outcome.Result
	if session == "" {
		session = job.SessionID
	}
	if summary == "" {
		summary = job.Summary
	}
	if _, err := m.update(jid, store.Fields{"session_id": session, "cost_usd": round4(cost), "turns": job.Turns + outcome.Turns, "summary": summary}); err != nil {
		return agent.Outcome{}, err
	}
	status := "done"
	if outcome.IsError {
		status = "fail"
	}
	return outcome, m.stage(jid, "agent", status, outcome.Subtype)
}

func (m *Manager) checks(ctx context.Context, jid string, rule *config.RepoRule) (*store.Checks, error) {
	if rule == nil || rule.TestCommand == nil || *rule.TestCommand == "" {
		return nil, m.stage(jid, "checks", "skip", "no test_command configured for this repo")
	}
	command := *rule.TestCommand
	if err := m.stage(jid, "checks", "start", command); err != nil {
		return nil, err
	}
	box, err := m.box(ctx, jid)
	if err != nil {
		return nil, err
	}
	code, out, err := m.Sandbox.Exec(ctx, box, command, m.logger(jid, "checks"), nil, time.Hour)
	if err != nil {
		return nil, err
	}
	result := &store.Checks{Command: command, Passed: code == 0, ExitCode: code, Tail: pystr.Tail(out, 4000)}
	if _, err := m.update(jid, store.Fields{"checks": result}); err != nil {
		return nil, err
	}
	m.emit(jid, "checks", map[string]any{"command": result.Command, "passed": result.Passed, "exit_code": result.ExitCode, "tail": result.Tail})
	status := "done"
	if code != 0 {
		status = "fail"
	}
	return result, m.stage(jid, "checks", status, fmt.Sprintf("exit %d", code))
}

// checksLoop runs the tests and hands failures back to the agent ([agent] fix_attempts times).
// Tests that still fail don't stop the job: the result goes into the review and the PR.
func (m *Manager) checksLoop(ctx context.Context, jid string, rule *config.RepoRule) error {
	result, err := m.checks(ctx, jid, rule)
	if err != nil {
		return err
	}
	for attempts := m.S.Agent.FixAttempts; result != nil && !result.Passed && attempts > 0; attempts-- {
		job, err := m.get(jid)
		if err != nil {
			return err
		}
		prompt := FixPrompt("The project's check command", result.Command, result.ExitCode, result.Tail)
		outcome, err := m.agent(ctx, jid, prompt, m.agentContext(job), job.SessionID, "fixing tests")
		if err != nil {
			return err
		}
		if outcome.IsError {
			break
		}
		if result, err = m.checks(ctx, jid, rule); err != nil {
			return err
		}
	}
	return nil
}

// ---- custom steps --------------------------------------------------------------------------------

func (m *Manager) stepEnv(job *store.Job) map[string]string {
	ws := m.ws(job)
	key := job.Ref
	if key == "" {
		key = job.ID
	}
	return map[string]string{
		"ALCHEMICA_KEY": key, "ALCHEMICA_TITLE": job.Title, "ALCHEMICA_URL": job.URL, "ALCHEMICA_REPO": job.Repo,
		"ALCHEMICA_BRANCH": job.Branch, "ALCHEMICA_BASE": job.BaseBranch, "ALCHEMICA_WORKSPACE": ws.ID, "ALCHEMICA_COMPANY": ws.Name,
		"ALCHEMICA_JOB": job.ID, "ALCHEMICA_PR_URL": job.PRURL,
	}
}

// runHook runs the steps for a hook, dependencies first. A step whose dependency failed or was
// skipped is skipped; a failing step fails the job when canFail.
func (m *Manager) runHook(ctx context.Context, jid, hook string, canFail bool) error {
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	list, err := m.S.Steps.ForHook(hook, job.Workspace, job.Repo)
	if err != nil {
		return fail(Bad, "%v", err)
	}
	notOK := map[string]bool{}
	for _, step := range list {
		current, err := m.get(jid)
		if err != nil {
			return err
		}
		var blocked []string
		for _, d := range step.Needs {
			r := current.Steps.Get(d)
			if notOK[d] || r != nil && (r.Status == "fail" || r.Status == "skip") {
				blocked = append(blocked, d)
			}
		}
		if len(blocked) > 0 {
			if err := m.recordStep(jid, step, map[string]any{"status": "skip", "detail": "needs " + strings.Join(blocked, ", ")}); err != nil {
				return err
			}
			notOK[step.Name] = true
			continue
		}
		status, err := m.runStep(ctx, jid, step)
		if err != nil {
			return err
		}
		if status == "fail" || status == "skip" {
			notOK[step.Name] = true
		}
		if status == "fail" && canFail {
			return fail(Bad, "Step %s failed.", pystr.Repr(step.Name))
		}
	}
	return nil
}

// runStep runs one step and records how it went: done, warn (it failed, and may) or fail.
func (m *Manager) runStep(ctx context.Context, jid string, step *steps.Step) (string, error) {
	job, err := m.get(jid)
	if err != nil {
		return "", err
	}
	detail := ""
	if step.Kind == steps.KindCmd {
		detail = step.Cmd
	}
	m.emit(jid, "step", map[string]any{"name": step.Name, "kind": step.Kind, "hook": step.Hook, "status": "start", "detail": detail})
	result := map[string]any{}
	ok := false
	switch step.Kind {
	case steps.KindCmd:
		env := m.stepEnv(job)
		timeout := time.Duration(step.Timeout) * time.Second
		exec := func() (int, string, error) {
			box, err := m.box(ctx, jid)
			if err != nil {
				return 0, "", err
			}
			return m.Sandbox.Exec(ctx, box, step.Cmd, m.logger(jid, step.Name), env, timeout)
		}
		code, out, err := exec()
		if err != nil {
			return "", err
		}
		attempts := 0
		if step.OnFail == "fix" {
			attempts = m.S.Agent.FixAttempts
		}
		for ; code != 0 && attempts > 0; attempts-- {
			current, err := m.get(jid)
			if err != nil {
				return "", err
			}
			prompt := FixPrompt("The `"+step.Name+"` step", step.Cmd, code, out)
			outcome, err := m.agent(ctx, jid, prompt, m.agentContext(current), current.SessionID, "fixing "+step.Name)
			if err != nil {
				return "", err
			}
			if outcome.IsError {
				break
			}
			if code, out, err = exec(); err != nil {
				return "", err
			}
		}
		ok = code == 0
		result["exit_code"], result["tail"] = code, pystr.Tail(out, 3000)
	case steps.KindLLM:
		fields := map[string]string{}
		for k, v := range m.stepEnv(job) {
			fields[pystr.Lower(strings.TrimPrefix(k, "ALCHEMICA_"))] = v
		}
		outcome, err := m.agent(ctx, jid, step.Render(fields), m.agentContext(job), job.SessionID, step.Name)
		if err != nil {
			return "", err
		}
		ok = !outcome.IsError
		if ok {
			result["detail"] = outcome.Subtype
		} else {
			result["detail"] = AgentFailure(outcome, m.Sandbox.Metered())
		}
	default:
		return "", fail(Bad, "Step %s has no cmd or message.", pystr.Repr(step.Name))
	}
	status := "done"
	if !ok {
		status = "fail"
		if step.OnFail == "warn" {
			status = "warn"
		}
	}
	result["status"] = status
	return status, m.recordStep(jid, step, result)
}

func (m *Manager) recordStep(jid string, step *steps.Step, result map[string]any) error {
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	r := store.StepResult{Name: step.Name, Status: result["status"].(string), Hook: step.Hook, Kind: step.Kind}
	if code, ok := result["exit_code"].(int); ok {
		r.ExitCode = &code
	}
	if _, err := m.update(jid, store.Fields{"steps": job.Steps.With(r)}); err != nil {
		return err
	}
	data := map[string]any{"name": step.Name, "kind": step.Kind, "hook": step.Hook}
	for k, v := range result {
		data[k] = v
	}
	m.emit(jid, "step", data)
	return nil
}

// ---- review and publish ----------------------------------------------------------------------------

// finish ends a run: done when the agent changed nothing, otherwise published (auto-publish) or
// waiting for the owner's approval.
func (m *Manager) finish(ctx context.Context, jid string, spec models.JobSpec) error {
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	ahead, err := m.Git.CommitsAhead(ctx, job.Worktree, job.BaseBranch)
	if err != nil {
		return err
	}
	dirty, err := m.Git.IsDirty(ctx, job.Worktree)
	if err != nil {
		return err
	}
	if ahead == 0 && !dirty {
		if err := m.stage(jid, "review", "skip", "the agent made no changes"); err != nil {
			return err
		}
		if _, err := m.update(jid, store.Fields{"status": store.Done, "stage": nil}); err != nil {
			return err
		}
		m.emit(jid, "status", map[string]any{"status": store.Done, "note": "no changes"})
		return nil
	}
	d, err := m.Git.Diff(ctx, job.Worktree, job.BaseBranch)
	if err != nil {
		return err
	}
	m.emit(jid, "diff", map[string]any{"stat": d["stat"], "commits": ahead, "uncommitted": dirty})
	auto := m.S.AutoPublish
	if spec.AutoPublish != nil {
		auto = *spec.AutoPublish
	}
	if auto {
		if err := m.stage(jid, "review", "skip", "auto-publish is on"); err != nil {
			return err
		}
		if _, err := m.update(jid, store.Fields{"status": store.Publishing}); err != nil {
			return err
		}
		m.emit(jid, "status", map[string]any{"status": store.Publishing})
		return m.doPublish(ctx, jid)
	}
	if err := m.stage(jid, "review", "start", "waiting for your approval to push and open a PR"); err != nil {
		return err
	}
	if _, err := m.update(jid, store.Fields{"status": store.Awaiting}); err != nil {
		return err
	}
	m.emit(jid, "status", map[string]any{"status": store.Awaiting})
	return nil
}

// doPublish commits what's left, pushes, opens (or updates) the pull request, and tells Jira.
func (m *Manager) doPublish(ctx context.Context, jid string) error {
	if err := m.stage(jid, "publish", "start", ""); err != nil {
		return err
	}
	if err := m.runHook(ctx, jid, "before_publish", true); err != nil {
		return err
	}
	job, err := m.get(jid)
	if err != nil {
		return err
	}
	ws := m.ws(job)
	jc, gh := m.clients(job, ws)
	glog := m.logger(jid, "git")
	title := PRTitle(job)
	var author *[2]string
	if job.OwnerID != "" {
		owner, err := m.Store.GetUser(bg, job.OwnerID)
		if err != nil {
			return err
		}
		if owner != nil && owner.Email != "" {
			name := owner.Name
			if name == "" {
				name = owner.Email
			}
			author = &[2]string{name, owner.Email}
		}
	}
	if _, err := m.Git.CommitAll(ctx, job.Worktree, title+"\n\nRemaining changes from the alchemica agent.", glog, author); err != nil {
		return err
	}
	token, err := m.ownerConn(job).GitHubToken(ctx, ws)
	if err != nil {
		return err
	}
	if err := m.Git.Push(ctx, ws, job.Worktree, job.Branch, glog, token); err != nil {
		return err
	}
	prURL := job.PRURL
	if gh != nil {
		pr, err := gh.FindOpenPR(ctx, job.Repo, job.Branch)
		if err != nil {
			return err
		}
		if pr != nil {
			m.emit(jid, "log", map[string]any{"stream": "github", "line": "updated existing PR #" + jsonv.Str(pr["number"])})
		} else if pr, err = gh.CreatePR(ctx, job.Repo, job.Branch, job.BaseBranch, title, PRBody(job, m.S), m.S.DraftPR); err != nil {
			return err
		}
		url, ok := pr["html_url"].(string)
		if !ok {
			return fail(Bad, "GitHub didn't say where the pull request is")
		}
		prURL = url
		if _, err := m.update(jid, store.Fields{"pr_url": prURL}); err != nil {
			return err
		}
		m.emit(jid, "pr", map[string]any{"url": prURL, "number": pr["number"], "draft": pr["draft"]})
	}
	if job.Source == models.SourceJira && jc != nil && prURL != "" && job.PRURL == "" {
		if ws.JiraCommentOnPR {
			text := "alchemica opened a pull request for this ticket: " + prURL + "\n\n" + pystr.Head(job.Summary, 1500)
			if err := jc.AddComment(ctx, job.Ref, text); err != nil {
				return err
			}
		}
		if ws.JiraTransitionOnPR != "" {
			if _, err := jc.Transition(ctx, job.Ref, ws.JiraTransitionOnPR); err != nil {
				return err
			}
		}
	}
	done := prURL
	if done == "" {
		done = "pushed"
	}
	if err := m.stage(jid, "publish", "done", done); err != nil {
		return err
	}
	published, err := m.get(jid)
	if err != nil {
		return err
	}
	m.Store.Audit(bg, nil, "job.published", store.AuditEntry{Workspace: published.Workspace, Target: jid, Detail: map[string]any{
		"owner": published.OwnerID, "repo": nullable(published.Repo), "branch": nullable(published.Branch), "pr_url": nullable(prURL)}})
	if err := m.runHook(ctx, jid, "after_publish", false); err != nil {
		return err
	}
	if _, err := m.update(jid, store.Fields{"status": store.Done, "stage": nil}); err != nil {
		return err
	}
	m.emit(jid, "status", map[string]any{"status": store.Done})
	return nil
}
