package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code-alchemica/alchemica/internal/adf"
	"github.com/code-alchemica/alchemica/internal/agent"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/creds"
	"github.com/code-alchemica/alchemica/internal/fakes"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/principal"
	"github.com/code-alchemica/alchemica/internal/steps"
	"github.com/code-alchemica/alchemica/internal/store"
)

var ctx = context.Background()

// world is a setup like the Python tests' conftest: companies whose Jira, GitHub and git remotes
// are fakes, and the dry-run agent.
type world struct {
	s       *config.Settings
	remotes string
	jiras   map[string]*fakes.Jira
	gh      *fakes.GitHub
}

func gitEnv(t *testing.T) {
	t.Helper()
	for k, v := range fakes.GitIdentity {
		t.Setenv(k, v)
	}
}

func remote(t *testing.T, remotes, repo string) string {
	t.Helper()
	bare, err := fakes.MakeRemote(remotes, repo)
	if err != nil {
		t.Fatal(err)
	}
	return bare
}

// oneCompany is conftest's `settings` fixture: Code Alchemica, whose WEB tickets are built in
// code-alchemica/web-app, and whose Jira moves tickets to In Review when the PR opens.
func oneCompany(t *testing.T) *world {
	t.Helper()
	gitEnv(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	remote(t, remotes, "code-alchemica/web-app")
	ws := fakes.Workspace("alchemica", "code-alchemica", remotes)
	ws.Name, ws.JiraTransitionOnPR = "Code Alchemica", "In Review"
	ws.Repos = []*config.RepoRule{{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}}}
	s := config.New()
	s.Workspaces, s.Home, s.ServerHost = []*config.Workspace{ws}, filepath.Join(root, "home"), "testserver"
	s.Agent.Backend, s.Agent.FixAttempts = "dry-run", 1
	return &world{s: s, remotes: remotes, jiras: map[string]*fakes.Jira{"alchemica": fakes.NewJira(nil, "")}, gh: fakes.NewGitHub()}
}

// twoCompanies is test_multi's `group` fixture: Code Alchemica and Acme Logistics, each with its
// own Jira site and repositories.
func twoCompanies(t *testing.T) *world {
	t.Helper()
	gitEnv(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	remote(t, remotes, "code-alchemica/web-app")
	remote(t, remotes, "acme-logistics/warehouse")
	alch := fakes.Workspace("alchemica", "code-alchemica", remotes)
	alch.Name = "Code Alchemica"
	alch.Repos = []*config.RepoRule{{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}}}
	acme := fakes.Workspace("acme", "acme-logistics", remotes)
	acme.Name, acme.JiraTransitionOnPR = "Acme Logistics", "In Review"
	acme.Repos = []*config.RepoRule{{Repo: "acme-logistics/warehouse", Projects: []string{"OPS", "WEB"}}}
	s := config.New()
	s.Workspaces, s.Home, s.ServerHost = []*config.Workspace{alch, acme}, filepath.Join(root, "home"), "testserver"
	s.Agent.Backend, s.Agent.FixAttempts = "dry-run", 1
	return &world{s: s, remotes: remotes, gh: fakes.NewGitHub(), jiras: map[string]*fakes.Jira{
		"alchemica": fakes.NewJira([]map[string]any{fakes.Issue()}, "Dev @ Alchemica"),
		"acme":      fakes.NewJira([]map[string]any{fakes.MakeIssue("OPS-7", "Pallet scanner times out", "OPS")}, "Dev @ Acme"),
	}}
}

type notFound struct{}

func (notFound) ServeHTTP(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }

func (w *world) transports() conn.Transports {
	return conn.Transports{
		Jira: func(ws *config.Workspace) http.RoundTripper {
			if j := w.jiras[ws.ID]; j != nil {
				return fakes.RoundTripper(j)
			}
			return fakes.RoundTripper(notFound{})
		},
		GitHub: func(*config.Workspace) http.RoundTripper { return fakes.RoundTripper(w.gh) },
	}
}

// manager is conftest's make_manager: the fakes, a fresh database, the dry-run agent without pauses.
func (w *world) manager(t *testing.T, c conn.Credentials) *Manager {
	t.Helper()
	st, err := store.Open(w.s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m, err := New(w.s, st, conn.NewFactory(w.s, c, w.transports()))
	if err != nil {
		t.Fatal(err)
	}
	m.NewBackend = func() agent.Backend { return agent.NewDryRun(0) }
	t.Cleanup(m.Shutdown)
	return m
}

func wait(t *testing.T, m *Manager, jid string) *store.Job {
	t.Helper()
	c, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := m.Wait(c, jid); err != nil {
		t.Fatalf("job %s didn't stop: %v", jid, err)
	}
	return get(t, m, jid)
}

func get(t *testing.T, m *Manager, jid string) *store.Job {
	t.Helper()
	job, err := m.Store.GetJob(ctx, jid)
	if err != nil || job == nil {
		t.Fatalf("job %s: %v", jid, err)
	}
	return job
}

func types(t *testing.T, m *Manager, jid string) []string {
	t.Helper()
	evs, err := m.Store.Events(ctx, jid, 0, 5000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

func events(t *testing.T, m *Manager, jid, typ string) []map[string]any {
	t.Helper()
	evs, _ := m.Store.Events(ctx, jid, 0, 5000)
	var out []map[string]any
	for _, e := range evs {
		if e.Type == typ {
			out = append(out, e.Data)
		}
	}
	return out
}

func submit(t *testing.T, m *Manager, spec models.JobSpec, by *principal.Principal) *store.Job {
	t.Helper()
	job, err := m.Submit(ctx, spec, by)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func jiraSpec(ref string) models.JobSpec { return models.JobSpec{Source: models.SourceJira, Ref: ref} }

func adhoc(repo, instructions string, auto *bool) models.JobSpec {
	return models.JobSpec{Source: models.SourceAdhoc, Repo: &repo, Instructions: instructions, AutoPublish: auto}
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func index(list []string, v string) int { return slices.Index(list, v) }

// ---- test_pipeline.py --------------------------------------------------------------------------

func TestJiraTicketEndToEnd(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	if job.Status != store.Awaiting {
		t.Fatalf("%s: %s", job.Status, job.Error)
	}
	if job.Repo != "code-alchemica/web-app" || job.BaseBranch != "main" || job.Branch != "alchemica/web-1-add-a-dark-mode-toggle" || job.Title != "Add a dark mode toggle" {
		t.Errorf("%+v", job)
	}
	notes := read(t, filepath.Join(job.Worktree, "ALCHEMICA_NOTES.md"))
	if !strings.Contains(notes, "Users want a **dark mode**") || !strings.Contains(notes, "Use the system default first.") {
		t.Errorf("the ticket's description and comments reached the agent:\n%s", notes)
	}
	ev := types(t, m, job.ID)
	if !(index(ev, "ticket") < index(ev, "agent.init") && index(ev, "agent.init") < index(ev, "agent.result") && index(ev, "agent.result") < index(ev, "diff")) {
		t.Errorf("event order: %v", ev)
	}
	if len(w.gh.PRs()) != 0 || len(w.jiras["alchemica"].Comments()) != 0 {
		t.Error("nothing outward-facing before approval")
	}
	d, err := m.Diff(ctx, job.ID, nil)
	if err != nil || !strings.Contains(d["stat"], "ALCHEMICA_NOTES.md") {
		t.Errorf("%v %v", d, err)
	}

	if _, err := m.Approve(ctx, job.ID, nil); err != nil {
		t.Fatal(err)
	}
	job = wait(t, m, job.ID)
	if job.Status != store.Done || job.PRURL != "https://github.com/code-alchemica/web-app/pull/7" {
		t.Fatalf("%s %q: %s", job.Status, job.PRURL, job.Error)
	}
	pr := w.gh.PRs()[0]
	if pr["head"] != job.Branch || pr["base"] != "main" || pr["draft"] != true || pr["title"] != "WEB-1: Add a dark mode toggle" ||
		!strings.Contains(pr["body"].(string), "Jira: [WEB-1]") {
		t.Errorf("%v", pr)
	}
	// the branch landed on the "GitHub" remote
	if branches, _ := fakes.Git(filepath.Join(w.remotes, "code-alchemica", "web-app.git"), "branch", "--list"); !strings.Contains(branches, job.Branch) {
		t.Errorf("%q", branches)
	}
	// Jira got the PR link and was moved to In Review
	if !strings.Contains(adf.ToText(w.jiras["alchemica"].Comments()[0]), "pull/7") || !slices.Equal(w.jiras["alchemica"].Transitions(), []string{"31"}) {
		t.Errorf("%v %v", w.jiras["alchemica"].Comments(), w.jiras["alchemica"].Transitions())
	}
}

func TestFailingChecksAreHandedBackToTheAgent(t *testing.T) {
	w := oneCompany(t)
	// passes only once the notes file has two sections, i.e. after one fix round
	w.s.Workspaces[0].Repos[0] = &config.RepoRule{Repo: "code-alchemica/web-app", Projects: []string{"WEB"},
		TestCommand: new(`test "$(grep -c "^## WEB-1$" ALCHEMICA_NOTES.md)" -ge 2`)}
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	var passed []bool
	for _, c := range events(t, m, job.ID, "checks") {
		passed = append(passed, c["passed"].(bool))
	}
	if !slices.Equal(passed, []bool{false, true}) || job.Checks == nil || !job.Checks.Passed || job.Status != store.Awaiting {
		t.Errorf("%v %+v %s %s", passed, job.Checks, job.Status, job.Error)
	}
	n := 0
	for _, e := range types(t, m, job.ID) {
		if e == "agent.init" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d agent runs", n)
	}
}

func TestFollowupAndAutoPublish(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, adhoc("code-alchemica/web-app", "Add a CHANGELOG", new(false)), nil).ID)
	if job.Status != store.Awaiting {
		t.Fatalf("%s %s", job.Status, job.Error)
	}
	if _, err := m.FollowUp(ctx, job.ID, "also mention the date", nil); err != nil {
		t.Fatal(err)
	}
	job = wait(t, m, job.ID)
	if job.Status != store.Awaiting || index(types(t, m, job.ID), "user.message") < 0 ||
		!strings.Contains(read(t, filepath.Join(job.Worktree, "ALCHEMICA_NOTES.md")), "also mention the date") {
		t.Errorf("%s %s", job.Status, job.Error)
	}
	job2 := wait(t, m, submit(t, m, adhoc("web-app", "Fix typo", new(true)), nil).ID)
	if job2.Status != store.Done || len(w.gh.PRs()) != 1 {
		t.Errorf("%s %s %d", job2.Status, job2.Error, len(w.gh.PRs()))
	}
}

// slow is an agent that waits until it's stopped.
type slow struct{ started chan struct{} }

func (s *slow) Run(c context.Context, _, _ string, _ agent.Context, _ agent.Emit, _ string) (agent.Outcome, error) {
	close(s.started)
	select {
	case <-c.Done():
		return agent.Outcome{}, c.Err()
	case <-time.After(60 * time.Second):
		return agent.Outcome{}, errors.New("not stopped")
	}
}

func (s *slow) Interrupt() {}

func TestCancelRunningJob(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, nil)
	a := &slow{started: make(chan struct{})}
	m.NewBackend = func() agent.Backend { return a }
	job := submit(t, m, jiraSpec("WEB-1"), nil)
	select {
	case <-a.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the agent never started")
	}
	got, err := m.Cancel(ctx, job.ID, nil)
	if err != nil || got.Status != store.Cancelled {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := os.Stat(got.Worktree); err != nil {
		t.Error("the worktree survives, so a retry can resume")
	}
	stages := events(t, m, job.ID, "stage")
	if last := stages[len(stages)-1]; last["stage"] != "agent" || last["status"] != "fail" || last["detail"] != "cancelled" {
		t.Errorf("%v", last)
	}
	if _, err := m.Cancel(ctx, job.ID, nil); err == nil || !strings.Contains(err.Error(), "already cancelled") {
		t.Errorf("%v", err)
	}
}

func TestUnmappedTicketFailsWithGuidance(t *testing.T) {
	w := oneCompany(t)
	w.s.Workspaces[0].Repos = nil
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	if job.Status != store.Failed || !strings.Contains(job.Error, "No repository mapped") {
		t.Errorf("%s %s", job.Status, job.Error)
	}
	if ev := events(t, m, job.ID, "error"); len(ev) != 1 || ev[0]["message"] != job.Error {
		t.Errorf("%v", ev)
	}
}

// Jobs on one repo fetch into, and add worktrees to, the same clone at the same moment.
func TestConcurrentJobsOnOneRepoShareItsCloneSafely(t *testing.T) {
	w := oneCompany(t)
	w.s.MaxConcurrentJobs = 3
	m := w.manager(t, nil)
	var jobs []*store.Job
	for i := range 3 {
		jobs = append(jobs, submit(t, m, adhoc("code-alchemica/web-app", fmt.Sprintf("task %d", i), nil), nil))
	}
	worktrees := map[string]bool{}
	for _, j := range jobs {
		j = wait(t, m, j.ID)
		if j.Status != store.Awaiting {
			t.Errorf("%s: %s", j.Status, j.Error)
		}
		worktrees[j.Worktree] = true
	}
	if len(worktrees) != 3 {
		t.Errorf("%v", worktrees)
	}
}

// ---- test_multi.py -------------------------------------------------------------------------------

func TestTicketIsRoutedToItsCompany(t *testing.T) {
	w := twoCompanies(t)
	m := w.manager(t, nil)
	job := submit(t, m, jiraSpec("OPS-7"), nil) // no prefix: found by asking each site
	if job.Workspace != "acme" {
		t.Fatalf("%s", job.Workspace)
	}
	job = wait(t, m, job.ID)
	if job.Status != store.Awaiting || job.Repo != "acme-logistics/warehouse" || !strings.Contains(job.Worktree, string(filepath.Separator)+"acme"+string(filepath.Separator)) {
		t.Fatalf("%s %s %s %s", job.Status, job.Error, job.Repo, job.Worktree)
	}
	m.Approve(ctx, job.ID, nil)
	job = wait(t, m, job.ID)
	if job.Status != store.Done {
		t.Fatalf("%s %s", job.Status, job.Error)
	}
	if pr := w.gh.PRs()[0]; pr["repo"] != "acme-logistics/warehouse" || pr["title"] != "OPS-7: Pallet scanner times out" {
		t.Errorf("%v", pr)
	}
	if b, _ := fakes.Git(filepath.Join(w.remotes, "acme-logistics", "warehouse.git"), "branch", "--list"); !strings.Contains(b, job.Branch) {
		t.Errorf("%q", b)
	}
	// the comment and the transition went to Acme's Jira, not Alchemica's
	acme, alch := w.jiras["acme"], w.jiras["alchemica"]
	if !slices.Equal(acme.Commented(), []string{"OPS-7"}) || len(alch.Commented()) != 0 || !strings.Contains(adf.ToText(acme.Comments()[0]), "pull/7") ||
		!slices.Equal(acme.Transitions(), []string{"31"}) || len(alch.Transitions()) != 0 {
		t.Errorf("%v %v %v %v", acme.Commented(), alch.Commented(), acme.Transitions(), alch.Transitions())
	}
}

func TestSameKeyInTwoCompaniesNeedsAPrefix(t *testing.T) {
	w := twoCompanies(t)
	w.jiras["acme"].Put(fakes.MakeIssue("WEB-1", "Acme's own WEB-1", "WEB"))
	m := w.manager(t, nil)
	if _, err := m.Submit(ctx, jiraSpec("WEB-1"), nil); err == nil || !strings.Contains(err.Error(), "several companies") {
		t.Errorf("%v", err)
	}
	acme := "acme"
	job := wait(t, m, submit(t, m, models.JobSpec{Source: models.SourceJira, Ref: "WEB-1", Workspace: &acme}, nil).ID)
	if job.Title != "Acme's own WEB-1" {
		t.Errorf("%q", job.Title)
	}
}

func TestProjectHintsSkipTheProbe(t *testing.T) {
	w := twoCompanies(t)
	w.s.FindWorkspace("acme").JiraProjects = []string{"OPS"}
	m := w.manager(t, nil)
	job := submit(t, m, jiraSpec("OPS-7"), nil)
	wait(t, m, job.ID)
	if job.Workspace != "acme" || len(w.jiras["alchemica"].Lookups()) != 0 {
		t.Errorf("%s %v: the other company's Jira was asked", job.Workspace, w.jiras["alchemica"].Lookups())
	}
}

func TestUnknownKeyAndRepoOwner(t *testing.T) {
	w := twoCompanies(t)
	m := w.manager(t, nil)
	if _, err := m.Submit(ctx, jiraSpec("NOPE-1"), nil); err == nil || !strings.Contains(err.Error(), "wasn't found in any Jira site") {
		t.Errorf("%v", err)
	}
	job := submit(t, m, adhoc("acme-logistics/warehouse", "Add a README badge", nil), nil)
	if job.Workspace != "acme" {
		t.Errorf("%s", job.Workspace)
	}
	job2 := submit(t, m, adhoc("web-app", "Fix typo", nil), nil) // mapped in one company only
	if job2.Workspace != "alchemica" || *job2.Spec.Repo != "code-alchemica/web-app" {
		t.Errorf("%s %v", job2.Workspace, *job2.Spec.Repo)
	}
	if _, err := m.Submit(ctx, adhoc("globex/thing", "x", nil), nil); err == nil || !strings.Contains(err.Error(), "No workspace has GitHub org") {
		t.Errorf("%v", err)
	}
	wait(t, m, job.ID)
	wait(t, m, job2.ID)
}

// ---- test_steps.py --------------------------------------------------------------------------------

func addSteps(t *testing.T, s *config.Settings, list ...*steps.Step) {
	t.Helper()
	if err := s.Steps.Add(list...); err != nil {
		t.Fatal(err)
	}
}

func statuses(t *testing.T, m *Manager, jid string) map[string]string {
	out := map[string]string{}
	for _, r := range get(t, m, jid).Steps {
		out[r.Name] = r.Status
	}
	return out
}

func TestStepsRunAtHooksWithFixWarnAndDependencies(t *testing.T) {
	w := oneCompany(t)
	lint := &steps.Step{Name: "lint", Kind: steps.KindCmd, Cmd: `grep -q "lint-ok" ALCHEMICA_NOTES.md`, OnFail: "fix"} // fails until the agent "fixes" it
	changelog := &steps.Step{Name: "changelog", Kind: steps.KindLLM, Message: "Write a changelog line for {key} in {company}"}
	flaky := &steps.Step{Name: "flaky-audit", Kind: steps.KindCmd, Cmd: "exit 3", OnFail: "warn"}
	never := &steps.Step{Name: "after-flaky", Kind: steps.KindCmd, Cmd: "true"}
	env := &steps.Step{Name: "env", Kind: steps.KindCmd, Cmd: `echo "$ALCHEMICA_KEY|$ALCHEMICA_WORKSPACE|$ALCHEMICA_REPO" > step-env.txt`, Hook: "after_workspace"}
	lint.Then(changelog)
	flaky.Then(never)
	addSteps(t, w.s, lint, changelog, flaky, never, env)
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	if job.Status != store.Awaiting {
		t.Fatalf("%s %s", job.Status, job.Error)
	}
	want := map[string]string{"env": "done", "lint": "done", "changelog": "done", "flaky-audit": "warn", "after-flaky": "done"}
	if got := statuses(t, m, job.ID); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%v", got)
	}
	if got := strings.TrimSpace(read(t, filepath.Join(job.Worktree, "step-env.txt"))); got != "WEB-1|alchemica|code-alchemica/web-app" {
		t.Errorf("%q", got)
	}
	if !strings.Contains(read(t, filepath.Join(job.Worktree, "ALCHEMICA_NOTES.md")), "Write a changelog line for WEB-1 in Code Alchemica") {
		t.Error("the LLM step ran in the agent's session")
	}
	var started []string
	for _, e := range events(t, m, job.ID, "step") {
		if e["status"] == "start" {
			started = append(started, e["name"].(string))
		}
	}
	if !slices.Equal(started, []string{"env", "lint", "changelog", "flaky-audit", "after-flaky"}) {
		t.Errorf("%v", started)
	}
}

func TestFailingStepStopsTheJobAndSkipsDependents(t *testing.T) {
	w := oneCompany(t)
	gate := &steps.Step{Name: "gate", Kind: steps.KindCmd, Cmd: "exit 1"}
	after := &steps.Step{Name: "after-gate", Kind: steps.KindCmd, Cmd: "true"}
	gate.Then(after)
	addSteps(t, w.s, gate, after)
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	if job.Status != store.Failed || !strings.Contains(job.Error, "Step 'gate' failed") {
		t.Errorf("%s %s", job.Status, job.Error)
	}
	if got := statuses(t, m, job.ID); fmt.Sprint(got) != fmt.Sprint(map[string]string{"gate": "fail"}) {
		t.Errorf("%v", got)
	}
}

func TestBeforePublishFailureAndRetry(t *testing.T) {
	w := oneCompany(t)
	marker := filepath.Join(w.s.Home, "allow-publish")
	addSteps(t, w.s, &steps.Step{Name: "release-gate", Kind: steps.KindCmd, Cmd: `test -f "` + marker + `"`, Hook: "before_publish"})
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	m.Approve(ctx, job.ID, nil)
	job = wait(t, m, job.ID)
	if job.Status != store.Failed || job.Stage != "publish" || len(w.gh.PRs()) != 0 {
		t.Fatalf("%s %s %s: nothing is pushed", job.Status, job.Stage, job.Error)
	}
	os.WriteFile(marker, []byte("ok"), 0o644)
	if _, err := m.Retry(ctx, job.ID, nil); err != nil { // retries the publish, not the whole job
		t.Fatal(err)
	}
	job = wait(t, m, job.ID)
	if job.Status != store.Done || job.PRURL == "" || len(w.gh.PRs()) != 1 || !strings.Contains(w.gh.PRs()[0]["body"].(string), "release-gate ✅") {
		t.Errorf("%s %s %v", job.Status, job.Error, w.gh.PRs())
	}
	if n := len(events(t, m, job.ID, "ticket")); n != 1 {
		t.Errorf("the ticket was loaded %d times", n)
	}
}

// recorder notes what people would have been told.
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) JobEvent(event string, _ *store.Job) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *recorder) BudgetRefused(string, string, string, float64, float64, string) {}

func (r *recorder) got() []string { r.mu.Lock(); defer r.mu.Unlock(); return slices.Clone(r.events) }

func TestManualStepOnDemand(t *testing.T) {
	w := oneCompany(t)
	addSteps(t, w.s, &steps.Step{Name: "e2e", Kind: steps.KindCmd, Cmd: "echo ran > e2e.txt", Hook: "manual"})
	m := w.manager(t, nil)
	told := &recorder{}
	m.Notifier = told
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	if !slices.Equal(told.got(), []string{"awaiting_approval"}) {
		t.Errorf("%v", told.got())
	}
	if _, err := m.RunStep(ctx, job.ID, "e2e", nil); err != nil {
		t.Fatal(err)
	}
	job = wait(t, m, job.ID)
	if _, err := os.Stat(filepath.Join(job.Worktree, "e2e.txt")); job.Status != store.Awaiting || err != nil {
		t.Errorf("%s %v", job.Status, err)
	}
	if !slices.Equal(told.got(), []string{"awaiting_approval"}) {
		t.Errorf("still waiting for review: no second ready-for-review message: %v", told.got())
	}
	if got := statuses(t, m, job.ID); fmt.Sprint(got) != fmt.Sprint(map[string]string{"e2e": "done"}) {
		t.Errorf("%v", got)
	}
	if index(types(t, m, job.ID), "user.step") < 0 {
		t.Error("user.step")
	}
	if _, err := m.RunStep(ctx, job.ID, "nope", nil); err == nil || !strings.Contains(err.Error(), "No step named 'nope'. Defined: e2e.") {
		t.Errorf("%v", err)
	}
}

// ---- test_access.py --------------------------------------------------------------------------------

func people() (alice, bob, acmeAdmin, groupAdmin *principal.Principal) {
	alice = principal.New("alice", "alice@alchemica.test", "Alice", false, principal.Membership{Workspace: "alchemica", Role: "member"}, principal.Membership{Workspace: "acme", Role: "member"})
	bob = principal.New("bob", "bob@alchemica.test", "Bob", false, principal.Membership{Workspace: "alchemica", Role: "member"})
	acmeAdmin = principal.New("carol", "carol@acme.test", "Carol", false, principal.Membership{Workspace: "acme", Role: "admin"})
	groupAdmin = principal.New("gina", "gina@alchemica.test", "Gina", true)
	return
}

// test_access's two_companies: every company maps its own projects, and a manual step exists.
func accessWorld(t *testing.T) *world {
	w := twoCompanies(t)
	w.s.FindWorkspace("acme").Repos = []*config.RepoRule{{Repo: "acme-logistics/warehouse", Projects: []string{"OPS"}}}
	w.s.Agent.FixAttempts = 1
	addSteps(t, w.s, &steps.Step{Name: "e2e", Kind: steps.KindCmd, Cmd: "true", Hook: "manual"})
	return w
}

func ready(t *testing.T, m *Manager, spec models.JobSpec, by *principal.Principal) *store.Job {
	t.Helper()
	job := wait(t, m, submit(t, m, spec, by).ID)
	if job.Status != store.Awaiting {
		t.Fatalf("%s: %s", job.Status, job.Error)
	}
	return job
}

func kind(err error) Kind {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Kind
	}
	return -1
}

func TestOwnerAdminsAndOutsiders(t *testing.T) {
	w := accessWorld(t)
	m := w.manager(t, nil)
	alice, bob, acmeAdmin, groupAdmin := people()
	acme := "acme"
	ops := models.JobSpec{Source: models.SourceJira, Ref: "OPS-7", Workspace: &acme}
	job := ready(t, m, ops, alice)
	if job.OwnerID != "alice" || job.Workspace != "acme" {
		t.Fatalf("%+v", job)
	}
	// Bob isn't in Acme: to him the job doesn't exist
	attempts := map[string]func() error{
		"approve":   func() error { _, err := m.Approve(ctx, job.ID, bob); return err },
		"cancel":    func() error { _, err := m.Cancel(ctx, job.ID, bob); return err },
		"follow up": func() error { _, err := m.FollowUp(ctx, job.ID, "hi", bob); return err },
		"retry":     func() error { _, err := m.Retry(ctx, job.ID, bob); return err },
		"step":      func() error { _, err := m.RunStep(ctx, job.ID, "e2e", bob); return err },
		"diff":      func() error { _, err := m.Diff(ctx, job.ID, bob); return err },
		"see":       func() error { _, err := m.GetJobFor(job.ID, bob); return err },
	}
	for what, attempt := range attempts {
		if err := attempt(); kind(err) != NotFound {
			t.Errorf("%s: %v", what, err)
		}
	}
	// Acme's admin can see it and stop it, but not push it as Alice
	if seen, err := m.GetJobFor(job.ID, acmeAdmin); err != nil || seen.ID != job.ID {
		t.Errorf("%v", err)
	}
	if _, err := m.Approve(ctx, job.ID, acmeAdmin); kind(err) != Denied {
		t.Errorf("%v", err)
	}
	if _, err := m.FollowUp(ctx, job.ID, "change it", acmeAdmin); kind(err) != Denied {
		t.Errorf("%v", err)
	}
	// a group admin can do anything
	if _, err := m.Approve(ctx, job.ID, groupAdmin); err != nil {
		t.Fatal(err)
	}
	if job = wait(t, m, job.ID); job.Status != store.Done {
		t.Errorf("%s %s", job.Status, job.Error)
	}
	job2 := ready(t, m, ops, alice)
	if got, err := m.Cancel(ctx, job2.ID, acmeAdmin); err != nil || got.Status != store.Cancelled {
		t.Errorf("%v %v", got, err)
	}
	var denied int
	m.Store.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE action = 'access.denied'").Scan(&denied)
	if denied != 2 {
		t.Errorf("%d refusals recorded", denied)
	}
}

func TestYouCanOnlyStartJobsInYourCompanies(t *testing.T) {
	w := accessWorld(t)
	m := w.manager(t, nil)
	_, bob, _, _ := people()
	acme := "acme"
	if _, err := m.Submit(ctx, models.JobSpec{Source: models.SourceJira, Ref: "OPS-7", Workspace: &acme}, bob); kind(err) != Denied || !strings.Contains(err.Error(), "aren't a member of Acme") {
		t.Errorf("%v", err)
	}
	// without a prefix, Bob's only company is tried; Acme's Jira is never asked about it
	stray := wait(t, m, submit(t, m, jiraSpec("OPS-7"), bob).ID)
	if stray.Workspace != "alchemica" || stray.Status != store.Failed || !strings.Contains(stray.Error, "404") {
		t.Errorf("%s %s %s", stray.Workspace, stray.Status, stray.Error)
	}
	if len(w.jiras["acme"].Requests()) != 0 {
		t.Errorf("%v", w.jiras["acme"].Requests())
	}
	if _, err := m.Submit(ctx, adhoc("acme-logistics/warehouse", "x", nil), bob); err == nil {
		t.Error("an ad-hoc task in someone else's company")
	}
	job := submit(t, m, jiraSpec("WEB-1"), bob)
	wait(t, m, job.ID)
	if u, _ := m.Store.GetUser(ctx, "bob"); job.OwnerID != "bob" || u == nil || u.Email != "bob@alchemica.test" {
		t.Errorf("%s %v", job.OwnerID, u)
	}
}

// ---- test_credentials.py ------------------------------------------------------------------------

// perUser gives each person their own tokens: jira-<user> / gh-<user>.
type perUser struct{}

func (perUser) Jira(user string, _ *config.Workspace) *creds.JiraAuth {
	return &creds.JiraAuth{Token: creds.Static("jira-" + user)}
}

func (perUser) GitHub(user string, _ *config.Workspace) creds.Token {
	return creds.Static("gh-" + user)
}

func TestAJobAlwaysActsAsItsOwner(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, perUser{})
	alice, _, _, groupAdmin := people()
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), alice).ID)
	if _, err := m.Approve(ctx, job.ID, groupAdmin); err != nil { // someone else presses Approve…
		t.Fatal(err)
	}
	if job = wait(t, m, job.ID); job.Status != store.Done {
		t.Fatalf("%s %s", job.Status, job.Error)
	}
	// …but every Jira and GitHub call was made with Alice's tokens
	auths := map[string]bool{}
	comment := false
	for _, r := range w.jiras["alchemica"].Requests() {
		auths[r.Auth] = true
		comment = comment || r.Method == "POST" && strings.HasSuffix(r.Path, "/comment")
	}
	pulls := false
	for _, r := range w.gh.Requests() {
		auths[r.Auth] = true
		pulls = pulls || r.Method == "POST" && strings.HasSuffix(r.Path, "/pulls")
	}
	if fmt.Sprint(auths) != fmt.Sprint(map[string]bool{"Bearer jira-alice": true, "Bearer gh-alice": true}) || !comment || !pulls {
		t.Errorf("%v %v %v", auths, comment, pulls)
	}
}

// ---- test_units.py ------------------------------------------------------------------------------------

func TestAgentFailuresSayWhy(t *testing.T) {
	out := func(subtype, result string) agent.Outcome {
		return agent.Outcome{Result: result, Turns: 1, IsError: true, Subtype: subtype}
	}
	// what the real Claude Code CLI returned in a container when the proxy's group key was bad
	msg := AgentFailure(out("success", "Invalid API key · Fix external API key"), true)
	if !strings.Contains(msg, "(Invalid API key · Fix external API key)") || !strings.Contains(msg, "group admin") || !strings.Contains(msg, "ANTHROPIC_API_KEY") {
		t.Error(msg)
	}
	if strings.Contains(AgentFailure(out("success", "Invalid API key"), false), "group admin") {
		t.Error("personal mode: your own key")
	}
	if got := AgentFailure(out("error_max_turns", ""), false); got != "The agent stopped before finishing: it used all its turns." {
		t.Error(got)
	}
	budget := AgentFailure(out("error_during_execution", "API Error: 403 alchemica: this job reached its spending limit ($3.00)."), true)
	if !strings.Contains(budget, "spending limit ($3.00)") || strings.Contains(budget, "group admin") {
		t.Error(budget)
	}
	if n := len(AgentFailure(out("success", strings.Repeat("x", 5000)), true)); n >= 400 {
		t.Errorf("%d", n)
	}
}

// ---- beyond the Python tests ------------------------------------------------------------------------

// A GitHub issue is built in its own repo, and its PR closes it.
func TestGitHubIssueJob(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, nil)
	job := submit(t, m, models.JobSpec{Source: models.SourceGitHub, Ref: "web-app#12", AutoPublish: new(true)}, nil)
	if job.Ref != "code-alchemica/web-app#12" {
		t.Errorf("the ref is qualified with the company's org: %s", job.Ref)
	}
	job = wait(t, m, job.ID)
	if job.Status != store.Done || job.Title != "Issue 12" || job.Repo != "code-alchemica/web-app" {
		t.Fatalf("%s %s %s %s", job.Status, job.Error, job.Title, job.Repo)
	}
	if body := w.gh.PRs()[0]["body"].(string); !strings.HasPrefix(body, "Closes #12\n") {
		t.Errorf("%q", body)
	}
	if _, err := m.Submit(ctx, models.JobSpec{Source: models.SourceGitHub, Ref: "no-number"}, nil); kind(err) != Bad {
		t.Errorf("%v", err)
	}
}

// After a restart, queued jobs run again and jobs that were under way fail, ready to be retried.
func TestStartRecoversAfterARestart(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, nil)
	queued, _ := m.Store.CreateJob(ctx, "jira", "WEB-1", jiraSpec("WEB-1"), "WEB-1", "alchemica", "")
	running, _ := m.Store.CreateJob(ctx, "jira", "WEB-1", jiraSpec("WEB-1"), "WEB-1", "alchemica", "")
	m.Store.UpdateJob(ctx, running.ID, store.Fields{"status": store.Running})
	told := &recorder{}
	m.Notifier = told
	if err := m.Start(); err != nil {
		t.Fatal(err)
	}
	if job := get(t, m, running.ID); job.Status != store.Failed || job.Error != "Interrupted by a server restart. Retry to resume." {
		t.Errorf("%s %s", job.Status, job.Error)
	}
	if job := wait(t, m, queued.ID); job.Status != store.Awaiting {
		t.Errorf("%s %s", job.Status, job.Error)
	}
	if got := told.got(); !slices.Equal(got, []string{"failed", "awaiting_approval"}) {
		t.Errorf("%v", got)
	}
}

// Stopping alchemica stops its jobs; they fail with a message that says to retry.
func TestShutdownStopsRunningJobs(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, nil)
	a := &slow{started: make(chan struct{})}
	m.NewBackend = func() agent.Backend { return a }
	job := submit(t, m, jiraSpec("WEB-1"), nil)
	<-a.started
	m.Shutdown()
	if job = get(t, m, job.ID); job.Status != store.Failed || job.Error != WorkerStopped {
		t.Errorf("%s %s", job.Status, job.Error)
	}
}

// A retry with an agent session left resumes it with a note; the ticket isn't loaded again.
func TestRetryResumesTheSession(t *testing.T) {
	w := oneCompany(t)
	addSteps(t, w.s, &steps.Step{Name: "gate", Kind: steps.KindCmd, Cmd: `test -f "` + filepath.Join(w.s.Home, "ok") + `"`})
	m := w.manager(t, nil)
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	if job.Status != store.Failed || job.SessionID == "" {
		t.Fatalf("%s %s", job.Status, job.SessionID)
	}
	os.WriteFile(filepath.Join(w.s.Home, "ok"), nil, 0o644)
	m.Retry(ctx, job.ID, nil)
	job = wait(t, m, job.ID)
	notes := read(t, filepath.Join(job.Worktree, "ALCHEMICA_NOTES.md"))
	if job.Status != store.Awaiting || !strings.Contains(notes, "The previous run stopped early (Step 'gate' failed.).") {
		t.Errorf("%s %s\n%s", job.Status, job.Error, notes)
	}
	if n := len(events(t, m, job.ID, "ticket")); n != 1 {
		t.Errorf("the ticket was loaded %d times", n)
	}
	if _, err := m.Retry(ctx, job.ID, nil); err == nil || !strings.Contains(err.Error(), "Only failed or cancelled jobs can be retried") {
		t.Errorf("%v", err)
	}
}

// Live updates: a job's subscribers get its events in order, and everyone's get its state.
func TestSubscriptions(t *testing.T) {
	w := oneCompany(t)
	m := w.manager(t, nil)
	all := m.Subscribe("*")
	defer m.Unsubscribe(all)
	job := submit(t, m, jiraSpec("WEB-1"), nil)
	mine := m.Subscribe(job.ID)
	defer m.Unsubscribe(mine)
	wait(t, m, job.ID)
	var last int64
	sawStatus := false
	for len(mine.C) > 0 {
		msg := <-mine.C
		if msg.Kind == "event" {
			if msg.Event.ID <= last {
				t.Errorf("event %d after %d", msg.Event.ID, last)
			}
			last = msg.Event.ID
		}
		sawStatus = sawStatus || msg.Kind == "job" && msg.Job.Status == store.Awaiting
	}
	if last == 0 || !sawStatus {
		t.Errorf("%d %v", last, sawStatus)
	}
	n := 0
	for len(all.C) > 0 {
		if msg := <-all.C; msg.Kind != "job" {
			t.Errorf("everyone's stream carries only job states: %v", msg.Kind)
		}
		n++
	}
	if n == 0 {
		t.Error("nothing on the shared stream")
	}
}

// The real agent arrives in phase P2: until then a job that needs it fails saying so.
func TestTheRealAgentIsntHereYet(t *testing.T) {
	w := oneCompany(t)
	w.s.Agent.Backend = "agent"
	m := w.manager(t, nil)
	m.NewBackend = func() agent.Backend { return agent.New(&w.s.Agent) }
	job := wait(t, m, submit(t, m, jiraSpec("WEB-1"), nil).ID)
	if job.Status != store.Failed || !strings.Contains(job.Error, "phase P2") {
		t.Errorf("%s %s", job.Status, job.Error)
	}
}

// A [sandbox] mode this build doesn't have is refused, never quietly replaced by running jobs on
// this machine.
func TestDockerSandboxIsRefusedForNow(t *testing.T) {
	w := oneCompany(t)
	st, _ := store.Open(w.s.DBPath())
	defer st.Close()
	for _, mode := range []string{"docker", "dokcer"} {
		w.s.Sandbox.Mode = mode
		if _, err := New(w.s, st, nil); err == nil || !strings.Contains(err.Error(), "[sandbox] mode") {
			t.Errorf("%s: %v", mode, err)
		}
	}
}

// Starting, approving, following up, retrying and running a step answer with the job queued, as the
// Python version did, even when its run is already under way by the time the answer is written.
func TestActionsAnswerQueued(t *testing.T) {
	w := oneCompany(t)
	addSteps(t, w.s, &steps.Step{Name: "e2e", Kind: steps.KindCmd, Cmd: "true", Hook: "manual"})
	m := w.manager(t, nil)
	check := func(what string, job *store.Job, err error) {
		t.Helper()
		if err != nil || job.Status != store.Queued {
			t.Fatalf("%s: %v %v", what, job, err)
		}
		wait(t, m, job.ID)
	}
	job, err := m.Submit(ctx, jiraSpec("WEB-1"), nil)
	check("submit", job, err)
	job, err = m.RunStep(ctx, job.ID, "e2e", nil)
	check("step", job, err)
	job, err = m.FollowUp(ctx, job.ID, "more", nil)
	check("follow up", job, err)
	job, err = m.Approve(ctx, job.ID, nil)
	check("approve", job, err)
	if job = get(t, m, job.ID); job.Status != store.Done {
		t.Fatalf("%s %s", job.Status, job.Error)
	}
	job, err = m.Submit(ctx, adhoc("web-app", "x", nil), nil)
	check("submit", job, err)
	m.Cancel(ctx, job.ID, nil)
	job, err = m.Retry(ctx, job.ID, nil)
	check("retry", job, err)
}
