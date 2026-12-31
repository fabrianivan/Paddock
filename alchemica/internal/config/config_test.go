package config

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/code-alchemica/alchemica/internal/models"
)

// isolate gives the test an empty working directory, its own home folder, and an environment
// without the variables the loader reads, so a developer's own config, .env or tokens never leak
// into a test. Variables are truly unset (an empty one still counts as set for .env), and come
// back when the test ends. It returns the working directory, with symlinks resolved.
func isolate(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("HOME", filepath.Join(dir, "user"))
	t.Setenv("USERPROFILE", filepath.Join(dir, "user"))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		for _, prefix := range []string{"ALCHEMICA_", "JIRA_", "GITHUB_TOKEN", "GH_TOKEN", "SLACK_", "TEAMS_"} {
			if strings.HasPrefix(name, prefix) {
				t.Setenv(name, "") // restores the original afterwards
				os.Unsetenv(name)
			}
		}
	}
	t.Setenv("ALCHEMICA_HOME", filepath.Join(dir, "home"))
	return dir
}

func write(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const twoCompanies = `
[general]
name = "Alchemica Group"

[jira]
transition_on_pr = "In Review"

[[workspaces]]
id = "alchemica"
name = "Code Alchemica"
github_org = "code-alchemica"
default_repo = "mono"
email_domains = ["@Alchemica.co"]
admins = ["Lead@alchemica.co"]

[workspaces.jira]
base_url = "https://code-alchemica.atlassian.net/"
projects = ["web", "API"]

[[workspaces.repos]]
repo = "web-app"
projects = ["WEB"]
setup_command = "npm ci"
test_command = "npm test"

[[workspaces]]
id = "acme-corp"
github_org = "acme-logistics"

[workspaces.jira]
base_url = "https://acme.atlassian.net"
transition_on_pr = "Code Review"

[workspaces.auto]
on = "Label"

[agent]
max_budget_usd = 3
extra_blocked_commands = ["\\bmake deploy\\b"]

[budgets]
person_monthly_usd = 40
companies = { ACME-CORP = 800 }

[[tasks]]
name = "lint"
cmd = "npm run lint"
on_fail = "fix"

[[tasks]]
name = "changelog"
message = "Add a CHANGELOG entry for {key}: {title}."
needs = ["lint"]
`

func TestLoadSeveralCompanies(t *testing.T) {
	dir := isolate(t)
	path := write(t, filepath.Join(dir, "alchemica.toml"), twoCompanies)
	write(t, filepath.Join(dir, ".env"), "JIRA_EMAIL=me@alchemica.co\nexport JIRA_API_TOKEN='shared-token'\nJIRA_API_TOKEN_ACME_CORP=\"acme-token\"\n# a comment\nGITHUB_TOKEN=gh\n")
	t.Setenv("GITHUB_TOKEN", "from-the-environment") // the environment wins over .env

	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Title != "Alchemica Group" || len(s.Workspaces) != 2 || s.ConfigPath != path {
		t.Fatalf("title %q, %d workspaces, path %q", s.Title, len(s.Workspaces), s.ConfigPath)
	}
	alch, acme := s.FindWorkspace("ALCHEMICA"), s.FindWorkspace("acme-corp")
	if alch.JiraBaseURL != "https://code-alchemica.atlassian.net" || strings.Join(alch.JiraProjects, ",") != "WEB,API" {
		t.Errorf("jira: %q %v", alch.JiraBaseURL, alch.JiraProjects)
	}
	if alch.JiraToken != "shared-token" || acme.JiraToken != "acme-token" || alch.JiraEmail != "me@alchemica.co" {
		t.Errorf("jira secrets: %q %q %q", alch.JiraToken, acme.JiraToken, alch.JiraEmail)
	}
	if alch.GitHubToken != "from-the-environment" {
		t.Errorf("github token: %q", alch.GitHubToken)
	}
	// shared [jira] defaults, overridden per company
	if alch.JiraTransitionOnPR != "In Review" || acme.JiraTransitionOnPR != "Code Review" {
		t.Errorf("transition_on_pr: %q %q", alch.JiraTransitionOnPR, acme.JiraTransitionOnPR)
	}
	if r := alch.Repos[0]; alch.DefaultRepo != "code-alchemica/mono" || r.Repo != "code-alchemica/web-app" || *r.TestCommand != "npm test" || r.BaseBranch != nil {
		t.Errorf("repos: %q %+v", alch.DefaultRepo, alch.Repos[0])
	}
	if alch.RoleFor("LEAD@alchemica.co") != "admin" || alch.RoleFor("dev@alchemica.co") != "member" || alch.RoleFor("x@other.com") != "" {
		t.Error("roles")
	}
	if alch.Color != Palette[0] || acme.Color != Palette[1] || acme.Name != "acme-corp" || acme.AutoOn != "label" {
		t.Errorf("colors/names: %q %q %q %q", alch.Color, acme.Color, acme.Name, acme.AutoOn)
	}
	if s.Agent.MaxBudgetUSD != 3 || s.Agent.Backend != "agent" || s.Agent.Provider != "anthropic" || s.Agent.DryRun() {
		t.Errorf("agent: %+v", s.Agent)
	}
	if n := len(s.Agent.BlockedCommands); n != len(DefaultBlockedCommands)+1 {
		t.Errorf("blocked commands: %d", n)
	}
	if limit, _ := s.Budgets.DefaultFor("company:acme-corp", ""); limit != 800 {
		t.Errorf("company budget: %v", limit)
	}
	if limit, _ := s.Budgets.DefaultFor("person:u1", "me@alchemica.co"); limit != 40 {
		t.Errorf("person budget: %v", limit)
	}
	if _, err := s.Budgets.DefaultFor("team:x", ""); err == nil {
		t.Error("an unknown scope should be an error")
	}
	got := s.Steps.Describe()
	if len(got) != 2 || got[0]["kind"] != "cmd" || got[1]["kind"] != "llm" || got[1]["message"] == "" {
		t.Errorf("steps: %v", got)
	}
	if s.Home != filepath.Join(dir, "home") || s.DBURL() != filepath.Join(dir, "home", "alchemica.db") {
		t.Errorf("home %q db %q", s.Home, s.DBURL())
	}
}

func TestLoadWithoutAConfigFile(t *testing.T) {
	isolate(t)
	t.Setenv("ALCHEMICA_ORG", "my-org")
	t.Setenv("JIRA_BASE_URL", "https://solo.atlassian.net")
	t.Setenv("ALCHEMICA_AGENT_BACKEND", "dry-run")
	t.Setenv("ALCHEMICA_PORT", "9000")
	s, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	ws := s.Default()
	if len(s.Workspaces) != 1 || ws.ID != "code-alchemica" || ws.Org != "my-org" || ws.JiraBaseURL != "https://solo.atlassian.net" {
		t.Errorf("legacy workspace: %+v", ws)
	}
	if !s.Agent.DryRun() || s.ServerPort != 9000 || s.ServerHost != "127.0.0.1" || s.Group.Enabled {
		t.Errorf("settings: backend %q port %d host %q", s.Agent.Backend, s.ServerPort, s.ServerHost)
	}
}

func TestLoadRefusesMistakes(t *testing.T) {
	dir := isolate(t)
	for name, c := range map[string]struct{ content, says string }{
		"duplicate ids":   {"[[workspaces]]\nid = \"a\"\n[[workspaces]]\nid = \"A\"\n", `"A" appears twice`},
		"bad auto rule":   {"[[workspaces]]\nid = \"a\"\n[workspaces.auto]\non = \"sometimes\"\n", `[[workspaces]] a: [auto] on = "sometimes"`},
		"task without":    {"[[tasks]]\nname = \"x\"\n", "needs either `cmd` or `message`"},
		"unknown need":    {"[[tasks]]\nname = \"x\"\ncmd = \"true\"\nneeds = [\"nope\"]\n", "unknown task(s)"},
		"bad hook":        {"[[tasks]]\nname = \"x\"\ncmd = \"true\"\nhook = \"whenever\"\n", "hook must be one of"},
		"bad provider":    {"[agent]\nprovider = \"skynet\"\n", `provider = "skynet"`},
		"bad backend":     {"[agent]\nbackend = \"dryrun\"\n", `backend = "dryrun"`},
		"bad pattern":     {"[agent]\nextra_blocked_commands = [\"(unclosed\"]\n", `blocked command "(unclosed" isn't a valid pattern`},
		"not toml at all": {"[general]\nname = \"x\"\nbase_url = https://acme.atlassian.net\n", "bad.toml:3:12:"},
		// a typo must not quietly become a default nobody chose
		"budget not a number":         {"[budgets]\ngroup_monthly_usd = \"1,000\"\n", `[budgets] group_monthly_usd = "1,000" isn't a number`},
		"company budget not a number": {"[budgets.companies]\nacme = \"800usd\"\n", `[budgets.companies] acme = "800usd" isn't a number`},
		"run budget not a number":     {"[agent]\nmax_budget_usd = \"$5\"\n", `[agent] max_budget_usd = "$5" isn't a number`},
		"budget NaN":                  {"[agent]\nmax_budget_usd = nan\n", "isn't a number"},
		"port not a number":           {"[server]\nport = \"2147x\"\n", `[server] port = "2147x" isn't a whole number`},
		"api version":                 {"[jira]\napi_version = \"v2\"\n", `[jira] api_version = "v2" isn't a whole number`},
		"retry minutes":               {"[notifications]\nretry_minutes = [1, \"soon\"]\n", "retry_minutes should be a list of whole numbers"},
		// a list written as one string must not become an empty list (empty means "anyone"/"nothing blocked")
		"allowed_domains a string":  {"[group]\nallowed_domains = \"alchemica.co\"\n", `[group] allowed_domains should be a list, like ["alchemica.co"]`},
		"blocked_commands a string": {"[agent]\nblocked_commands = '\\bgit\\s+push\\b'\n", "[agent] blocked_commands should be a list"},
		"admins a string":           {"[[workspaces]]\nid = \"a\"\nadmins = \"lead@a.co\"\n", `[[workspaces]] a: admins should be a list, like ["lead@a.co"]`},
		// tables written in the wrong shape must not be skipped
		"workspaces as tables": {"[workspaces.acme]\ngithub_org = \"acme\"\n", "workspaces: write each entry as [[workspaces]] (found a table)"},
		"tasks as tables":      {"[tasks.lint]\ncmd = \"npm run lint\"\n", "tasks: write each entry as [[tasks]] (found a table)"},
		"legacy repos table":   {"[repos.web]\nrepo = \"web-app\"\n", "repos: write each entry as [[repos]] (found a table)"},
		"jira a string":        {"[[workspaces]]\nid = \"a\"\njira = \"https://a.atlassian.net\"\n", `[[workspaces]] a: jira should be a table, not "https://a.atlassian.net"`},
		"auto a string":        {"[[workspaces]]\nid = \"a\"\nauto = \"label\"\n", `[[workspaces]] a: auto should be a table, not "label"`},
		"text not text":        {"[agent]\nmodel = true\n", "[agent] model should be text in quotes, not true"},
		"repo rule without":    {"[[workspaces]]\nid = \"a\"\ngithub_org = \"a\"\n[[workspaces.repos]]\nprojects = [\"OPS\"]\n", `[[workspaces.repos]] #1 (a) needs a repo`},
		"tasks a list of text": {"tasks = [\"lint\"]\n", "tasks: write each entry as [[tasks]]"},
		"workspace without id": {"[[workspaces]]\ngithub_org = \"a\"\n", "[[workspaces]] #1 needs an id"},
	} {
		_, err := Load(write(t, filepath.Join(dir, "bad.toml"), c.content))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: want an error saying %q, got %v", name, c.says, err)
		}
	}
	// every mistake is named at once
	_, err := Load(write(t, filepath.Join(dir, "bad.toml"), "[budgets]\ngroup_monthly_usd = \"x\"\n[server]\nport = \"y\"\n"))
	if err == nil || !strings.Contains(err.Error(), "has 2 mistakes") {
		t.Errorf("two mistakes: %v", err)
	}
	t.Setenv("ALCHEMICA_PORT", "80o")
	if _, err := Load(write(t, filepath.Join(dir, "ok.toml"), "")); err == nil || !strings.Contains(err.Error(), `ALCHEMICA_PORT = "80o" isn't a whole number`) {
		t.Errorf("a bad ALCHEMICA_PORT: %v", err)
	}
}

// Values Python's int() and float() took are taken the same way.
func TestLoadNumbersLikePython(t *testing.T) {
	dir := isolate(t)
	s, err := Load(write(t, filepath.Join(dir, "alchemica.toml"), `
[server]
port = " 8080 "
[pipeline]
max_concurrent_jobs = 3.9
[agent]
max_budget_usd = " 2.5 "
[budgets]
person_monthly_usd = inf
[notifications]
retry_minutes = [0.5, 5, "30"]
[[workspaces]]
id = "a"
[[workspaces.repos]]
repo = "web-app"
base_branch = ""
`))
	if err != nil {
		t.Fatal(err)
	}
	if s.ServerPort != 8080 || s.MaxConcurrentJobs != 3 || s.Agent.MaxBudgetUSD != 2.5 || !math.IsInf(s.Budgets.PersonMonthlyUSD, 1) {
		t.Errorf("numbers: port %d jobs %d budget %v person %v", s.ServerPort, s.MaxConcurrentJobs, s.Agent.MaxBudgetUSD, s.Budgets.PersonMonthlyUSD)
	}
	if fmt.Sprint(s.Notifications.RetryMinutes) != "[0 5 30]" {
		t.Errorf("retry minutes: %v", s.Notifications.RetryMinutes)
	}
	// "" written out stays "", as Python's rule did; a key left out is null
	public := s.Workspaces[0].Public()["repos"].([]map[string]any)[0]
	if b, ok := public["base_branch"].(*string); !ok || *b != "" || public["test_command"].(*string) != nil {
		t.Errorf("repo rule: %v", public)
	}
	// an empty [[workspaces]] list is the single-company format, as before
	s, err = Load(write(t, filepath.Join(dir, "alchemica.toml"), "workspaces = []\n[general]\norg = \"solo\"\n"))
	if err != nil || len(s.Workspaces) != 1 || s.Workspaces[0].Org != "solo" {
		t.Errorf("workspaces = []: %v %v", s, err)
	}
}

// The config may be a link: the .env read is the one beside the real file, as with Python's
// Path.resolve().
func TestLoadThroughASymlink(t *testing.T) {
	dir := isolate(t)
	real := filepath.Join(dir, "dotfiles")
	os.Mkdir(real, 0o700)
	write(t, filepath.Join(real, "alchemica.toml"), "[[workspaces]]\nid = \"a\"\n[workspaces.jira]\nbase_url = \"https://a.atlassian.net\"\n")
	write(t, filepath.Join(real, ".env"), "JIRA_API_TOKEN=from-dotfiles\n")
	link := filepath.Join(dir, "alchemica.toml")
	if err := os.Symlink(filepath.Join(real, "alchemica.toml"), link); err != nil {
		t.Skip(err)
	}
	for _, how := range []string{"explicit", "found"} {
		os.Unsetenv("JIRA_API_TOKEN")
		path := link
		if how == "found" {
			path = ""
		}
		s, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if s.ConfigPath != filepath.Join(real, "alchemica.toml") || s.Workspaces[0].JiraToken != "from-dotfiles" {
			t.Errorf("%s: path %q token %q", how, s.ConfigPath, s.Workspaces[0].JiraToken)
		}
	}
}

// A config in the documented ~/.alchemica/config.toml is found, and "~" means the home folder.
func TestLoadFromTheHomeFolder(t *testing.T) {
	dir := isolate(t)
	t.Setenv("ALCHEMICA_HOME", "")
	os.Unsetenv("ALCHEMICA_HOME")
	home := filepath.Join(dir, "user")
	os.MkdirAll(filepath.Join(home, ".alchemica"), 0o700)
	write(t, filepath.Join(home, ".alchemica", "config.toml"), "[general]\nname = \"From home\"\n")
	s, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if s.Title != "From home" || s.Home != filepath.Join(home, ".alchemica") {
		t.Errorf("title %q home %q", s.Title, s.Home)
	}
	t.Setenv("ALCHEMICA_HOME", "~/data")
	if s, _ := Load(""); s.Home != filepath.Join(home, "data") {
		t.Errorf("~/data: %q", s.Home)
	}
}

func TestEnvSuffix(t *testing.T) {
	for in, want := range map[string]string{"acme": "ACME", "acme-corp": "ACME_CORP", "-a.b c-": "A_B_C"} {
		if got := EnvSuffix(in); got != want {
			t.Errorf("EnvSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveRepoPrecedence(t *testing.T) {
	ws := NewWorkspace("alchemica")
	ws.Org, ws.DefaultRepo = "code-alchemica", "code-alchemica/mono"
	ws.Repos = []*RepoRule{
		{Repo: "code-alchemica/web-app", Projects: []string{"WEB"}},
		{Repo: "code-alchemica/api", Components: []string{"Backend"}},
	}
	item := &models.WorkItem{Source: "jira", Key: "WEB-1", Title: "t", Project: "WEB"}
	check := func(want string) {
		t.Helper()
		if got := ws.ResolveRepo(item); got != want {
			t.Errorf("got %q, want %q (labels %v)", got, want, item.Labels)
		}
	}
	check("code-alchemica/web-app")
	item.Labels = []string{"repo:payments"}
	check("code-alchemica/payments")
	// a `repo:` label can't point outside the company: anyone who edits the ticket sets labels
	item.Labels = []string{"repo:acme-logistics/secret-plans"}
	check("code-alchemica/web-app")
	item.Labels = []string{"Repo:code-alchemica/tools"}
	check("code-alchemica/tools")
	// dot segments and extra parts can't climb out of the org into another company's repository
	for _, label := range []string{"repo:code-alchemica/../acme-logistics/secret-plans", "repo:code-alchemica/a/../../acme-logistics/x",
		"repo:code-alchemica/..", "repo:code-alchemica/web app", "repo:../acme-logistics"} {
		item.Labels = []string{label}
		check("code-alchemica/web-app")
	}
	hint := "docs"
	item.RepoHint = &hint
	check("code-alchemica/docs")

	if got := ws.ResolveRepo(&models.WorkItem{Project: "X", Components: []string{"Backend"}}); got != "code-alchemica/api" {
		t.Errorf("component rule: %q", got)
	}
	if got := ws.ResolveRepo(&models.WorkItem{Project: "X"}); got != "code-alchemica/mono" {
		t.Errorf("default: %q", got)
	}
	if !ws.MayUseRepo("code-alchemica/mono") || ws.MayUseRepo("acme-logistics/mono") {
		t.Error("MayUseRepo")
	}
	other := NewWorkspace("x") // no org: only what's mapped
	other.DefaultRepo = "someone/mono"
	if !other.MayUseRepo("someone/mono") || other.MayUseRepo("someone/else") {
		t.Error("MayUseRepo without an org")
	}
}

func TestValidRepo(t *testing.T) {
	for repo, want := range map[string]bool{
		"a/b": true, "Org-1/repo.name_x": true, "acme/.github": true,
		"": false, "a": false, "a/b/c": false, "a/..": false, "../b": false, "a/.": false, "a/b c": false, "a/": false, "/b": false,
		"a/../b": false, "a\\b/c": false,
	} {
		if got := ValidRepo(repo); got != want {
			t.Errorf("ValidRepo(%q) = %v", repo, got)
		}
	}
}

func TestNotifyHostsAndGroupProblems(t *testing.T) {
	s := New()
	for host, want := range map[string]bool{
		"hooks.slack.com": true, "prod-1.westus.logic.azure.com": true, "x.environment.api.powerplatform.com": true,
		"hooks.slack.com.evil.com": false, "logic.azure.com": false, "evil.example": false, "HOOKS.SLACK.COM.": true,
	} {
		if got := s.Notifications.HostAllowed(host); got != want {
			t.Errorf("HostAllowed(%q) = %v", host, got)
		}
	}
	if n := len(s.Group.Problems("web")); n != 8 {
		t.Errorf("an empty group config has %d problems for the web role: %v", n, s.Group.Problems("web"))
	}
	if n := len(s.Group.Problems("worker")); n != 4 {
		t.Errorf("... and %d for a worker: %v", n, s.Group.Problems("worker"))
	}
	s.Group.AllowedDomains = []string{"alchemica.co"}
	if !s.Group.Allows("A@Alchemica.co") || s.Group.Allows("a@gmail.com") {
		t.Error("allowed domains")
	}
}

func TestAutoRuleText(t *testing.T) {
	ws := NewWorkspace("a")
	if ws.AutoRuleText() != "" {
		t.Error("off: no text")
	}
	ws.AutoOn = "status"
	ws.AutoStatuses = []string{"Ready", "Selected"}
	if got := ws.AutoRuleText(); got != "when a ticket assigned to you moves to “Ready” or “Selected”" {
		t.Error(got)
	}
}

// Mistakes the second review found: each is refused once, named where it was written.
func TestLoadRefusesMoreMistakes(t *testing.T) {
	dir := isolate(t)
	for name, c := range map[string]struct{ content, says string }{
		"switch not a switch":     {"[pipeline]\ndraft_pr = \"flase\"\n", `[pipeline] draft_pr should be true or false, not "flase"`},
		"switch a number":         {"[agent]\nos_sandbox = 1.0\n", "[agent] os_sandbox should be true or false, not 1"},
		"group a string":          {"[group]\nenabled = \"y\"\n", "[group] enabled should be true or false"},
		"same env vars":           {"[[workspaces]]\nid = \"acme-corp\"\n[[workspaces]]\nid = \"acme.corp\"\n", `workspaces "acme-corp" and "acme.corp" would share the env vars`},
		"id without letters":      {"[[workspaces]]\nid = \"--\"\n", `workspace id "--" needs a letter or a digit`},
		"budget twice":            {"[budgets.companies]\nacme = 500\nACME = 800\n", `[budgets.companies] has "acme" twice`},
		"top-level repos ignored": {"[[workspaces]]\nid = \"a\"\n[[repos]]\nrepo = \"web\"\n", "repos at the top level is only read when there are no [[workspaces]]"},
		"repo rule shape":         {"[[workspaces]]\nid = \"a\"\n[workspaces.repos]\nrepo = \"web\"\n", "[[workspaces]] a: repos: write each entry as [[workspaces.repos]] (found a table)"},
		"legacy repos shape":      {"[general]\norg = \"acme\"\n[repos.web]\nrepo = \"web-app\"\n", "repos: write each entry as [[repos]]"},
	} {
		_, err := Load(write(t, filepath.Join(dir, "bad.toml"), c.content))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: want an error saying %q, got %v", name, c.says, err)
		}
		if err != nil && strings.Contains(err.Error(), "mistakes:") && name != "same env vars" {
			t.Errorf("%s: one mistake reported as several: %v", name, err)
		}
	}
	// a home folder of a user that doesn't exist is refused, not created under the working folder
	os.Unsetenv("ALCHEMICA_HOME")
	if _, err := Load(write(t, filepath.Join(dir, "bad.toml"), "[general]\nhome = \"~no-such-user-x9/data\"\n")); err == nil ||
		!strings.Contains(err.Error(), `[general] home: ~no-such-user-x9/data: there's no user "no-such-user-x9"`) {
		t.Errorf("home of nobody: %v", err)
	}
	t.Setenv("ALCHEMICA_HOME", filepath.Join(dir, "home"))
	// a wrongly typed value is named once, not also as missing
	if _, err := Load(write(t, filepath.Join(dir, "bad.toml"), "[[workspaces]]\nid = \"a\"\n[[workspaces.repos]]\nrepo = true\n")); err == nil || strings.Contains(err.Error(), "needs a repo") {
		t.Errorf("repo = true: %v", err)
	}
	// a mistake in the shared [jira] is named there, once, however many companies inherit it
	_, err := Load(write(t, filepath.Join(dir, "bad.toml"), "[jira]\napi_version = \"v2\"\n[[workspaces]]\nid = \"a\"\n[[workspaces]]\nid = \"b\"\n"))
	if err == nil || err.Error() != filepath.Join(dir, "bad.toml")+`: [jira] api_version = "v2" isn't a whole number` {
		t.Errorf("a shared mistake: %v", err)
	}
	// a multi-line agent message with a mistake is one mistake
	_, err = Load(write(t, filepath.Join(dir, "bad.toml"), "[[tasks]]\nname = \"notes\"\nmessage = \"\"\"\nWrite JSON like {\n  \"title\": \"...\"\n}\n\"\"\"\n"))
	if err == nil || strings.Contains(err.Error(), "mistakes") {
		t.Errorf("a multi-line message: %v", err)
	}
	// values from the environment are named as such
	t.Setenv("ALCHEMICA_AGENT_BACKEND", "dry-run  # a comment kept by .env")
	if _, err := Load(write(t, filepath.Join(dir, "ok.toml"), "")); err == nil || !strings.Contains(err.Error(), `ALCHEMICA_AGENT_BACKEND = "dry-run  # a comment kept by .env"`) {
		t.Errorf("a bad ALCHEMICA_AGENT_BACKEND: %v", err)
	}
	os.Unsetenv("ALCHEMICA_AGENT_BACKEND")
	t.Setenv("ALCHEMICA_GROUP", "ture")
	if _, err := Load(write(t, filepath.Join(dir, "ok.toml"), "")); err == nil || !strings.Contains(err.Error(), `ALCHEMICA_GROUP = "ture" should be true or false`) {
		t.Errorf("a bad ALCHEMICA_GROUP: %v", err)
	}
	os.Unsetenv("ALCHEMICA_GROUP")
	t.Setenv("ALCHEMICA_CONFIG", "~no-such-user-x9/alchemica.toml")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "ALCHEMICA_CONFIG") {
		t.Errorf("ALCHEMICA_CONFIG with an unknown user: %v", err)
	}
}

// A .env that is there but can't be read stops the start, as it did for the Python version;
// home = "" is the default home.
func TestLoadDotenvAndEmptyHome(t *testing.T) {
	dir := isolate(t)
	s, err := Load(write(t, filepath.Join(dir, "alchemica.toml"), "[general]\nhome = \"\"\n"))
	if err != nil || s.Home != filepath.Join(dir, "home") {
		t.Errorf("home = \"\": %q %v", s.Home, err) // ALCHEMICA_HOME from isolate
	}
	os.Unsetenv("ALCHEMICA_HOME")
	if s, err := Load(filepath.Join(dir, "alchemica.toml")); err != nil || s.Home != filepath.Join(dir, "user", ".alchemica") {
		t.Errorf("home = \"\" without ALCHEMICA_HOME: %q %v", s.Home, err)
	}
	env := write(t, filepath.Join(dir, ".env"), "JIRA_API_TOKEN=secret\n")
	if err := os.Chmod(env, 0); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.Chmod(env, 0o600) })
	if _, err := os.ReadFile(env); err == nil {
		t.Skip("running as a user who can read anything")
	}
	if _, err := Load(filepath.Join(dir, "alchemica.toml")); err == nil || !strings.Contains(err.Error(), ".env") {
		t.Errorf("an unreadable .env: %v", err)
	}
}

// A .env is read as Python read it: lines end at \r too, a UTF-8 BOM isn't part of the first name,
// and a file that isn't UTF-8 (PowerShell writes UTF-16) or a line without a name stops the start.
func TestDotenvLikePython(t *testing.T) {
	dir := isolate(t)
	cfg := write(t, filepath.Join(dir, "alchemica.toml"), "[[workspaces]]\nid = \"a\"\n[workspaces.jira]\nbase_url = \"https://a.atlassian.net\"\n")
	write(t, filepath.Join(dir, ".env"), "\ufeffJIRA_EMAIL=me@example.com\rJIRA_API_TOKEN=tok-jira\r\nGITHUB_TOKEN=tok-gh\x1c")
	s, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ws := s.Workspaces[0]; ws.JiraEmail != "me@example.com" || ws.JiraToken != "tok-jira" || ws.GitHubToken != "tok-gh" {
		t.Errorf("email %q jira %q github %q", ws.JiraEmail, ws.JiraToken, ws.GitHubToken)
	}
	for name, content := range map[string]string{
		"UTF-16":       "\xff\xfeJ\x00I\x00R\x00A\x00=\x00x\x00",
		"Latin-1":      "JIRA_EMAIL=caf\xe9@example.com\n",
		"no name":      "=value\n",
		"a NUL inside": "JIRA_EMAIL=me\x00@example.com\n",
	} {
		os.Unsetenv("JIRA_EMAIL")
		write(t, filepath.Join(dir, ".env"), content)
		if _, err := Load(cfg); err == nil || !strings.Contains(err.Error(), ".env") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Ids and keys are lowered as Python (and the web app) lowered them: "İ" is "i\u0307", not "i".
func TestFullCaseMapping(t *testing.T) {
	dir := isolate(t)
	t.Setenv("JIRA_API_TOKEN_I_ZMIR_LOJISTIK", "izmir-token")
	s, err := Load(write(t, filepath.Join(dir, "alchemica.toml"), `
[[workspaces]]
name = "İzmir Lojistik"
[workspaces.jira]
base_url = "https://izmir.atlassian.net"
[[workspaces]]
name = "ACME TÜRKİYE A.Ş."
[[workspaces]]
id = "İstanbul"
admins = ["Ayşe@İst.example"]
[budgets.companies]
"İstanbul" = 50
`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Workspaces[0].ID != "i-zmir-lojistik" || s.Workspaces[0].JiraToken != "izmir-token" || s.Workspaces[1].ID != "acme-t-rki-ye-a" {
		t.Errorf("ids %q %q, token %q", s.Workspaces[0].ID, s.Workspaces[1].ID, s.Workspaces[0].JiraToken)
	}
	if ws := s.FindWorkspace("i\u0307stanbul"); ws == nil || ws.ID != "İstanbul" {
		t.Errorf("FindWorkspace: %v", ws)
	}
	if limit, _ := s.Budgets.DefaultFor("company:i\u0307stanbul", ""); limit != 50 {
		t.Errorf("budget: %v", limit)
	}
	if s.Workspaces[2].RoleFor("AYŞE@İST.EXAMPLE") != "admin" {
		t.Error("role")
	}
}
