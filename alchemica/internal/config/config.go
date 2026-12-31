// Package config reads alchemica's configuration: alchemica.toml for structure, the environment
// (and .env) for secrets.
//
// One alchemica can serve several companies. Each company is a workspace: its own Jira site and
// credentials, its own GitHub org (and token, if needed), and its own repo mapping. The top-level
// [jira] and [github] tables hold defaults every workspace inherits.
//
// Lookup order for the TOML file: $ALCHEMICA_CONFIG, ./alchemica.toml, ~/.alchemica/config.toml.
package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pystr"
	"github.com/code-alchemica/alchemica/internal/steps"
)

// DefaultJQL lists the signed-in person's open tickets.
const DefaultJQL = "assignee = currentUser() AND statusCategory != Done ORDER BY priority DESC, updated DESC"

// Palette gives each company a color when it has none.
var Palette = []string{"#6d4aff", "#0f9d8a", "#e0702e", "#2f7de1", "#c2417a", "#7a8b1f", "#8a5a2b", "#d14b4b"}

// DefaultBlockedCommands are shell commands the agent may never run.
var DefaultBlockedCommands = []string{
	`\bgit\s+push\b`, // alchemica pushes after you approve; the agent never does
	`\bgh\s+(pr|release|repo|api)\b`,
	`\bsudo\b`,
	`\brm\s+-[a-zA-Z]*r[a-zA-Z]*f?\s+(/|~|\$HOME)(\s|$)`,
	`\bcurl\b[^|]*\|\s*(ba|z)?sh\b`,
	`\bwget\b[^|]*\|\s*(ba|z)?sh\b`,
	`\bgit\s+(remote\s+(add|set-url)|config\s+--global)\b`,
	`\b(npm|pnpm|yarn)\s+publish\b`,
	`\b(twine|poetry)\s+publish\b`,
	`\bdocker\s+push\b`,
	`\bkubectl\b`,
	`\bterraform\s+(apply|destroy)\b`,
}

// DefaultNotifyHosts are the only hosts notifications are ever posted to.
var DefaultNotifyHosts = []string{
	"hooks.slack.com",     // Slack incoming webhooks
	"*.logic.azure.com",   // Teams Workflows (Power Automate) webhooks
	"*.powerplatform.com", // ... and their newer environment URLs
}

// DefaultEgressAllow are the hosts job containers may reach through the egress proxy.
var DefaultEgressAllow = []string{
	// package registries the agent may need for installs, builds and tests
	"registry.npmjs.org", "registry.yarnpkg.com", "pypi.org", "files.pythonhosted.org",
	"proxy.golang.org", "sum.golang.org", "repo.maven.apache.org", "repo1.maven.org",
	"crates.io", "static.crates.io", "index.crates.io", "rubygems.org", "packagist.org",
	// reading public code and docs (git push/pull happen outside the sandbox)
	"github.com", "codeload.github.com", "objects.githubusercontent.com", "raw.githubusercontent.com",
}

// RepoRule maps work items to a GitHub repo. A rule matches if ANY listed selector matches.
// The optional settings are nil when the config leaves them out.
type RepoRule struct {
	Repo         string
	Projects     []string
	Components   []string
	Labels       []string
	BaseBranch   *string
	SetupCommand *string
	TestCommand  *string
}

// Matches reports whether the rule picks this work item.
func (r *RepoRule) Matches(item *models.WorkItem) bool {
	if item.Project != "" && slices.Contains(r.Projects, item.Project) {
		return true
	}
	return intersects(item.Components, r.Components) || intersects(item.Labels, r.Labels)
}

func (r *RepoRule) public() map[string]any {
	return map[string]any{
		"repo": r.Repo, "projects": orEmpty(r.Projects), "components": orEmpty(r.Components), "labels": orEmpty(r.Labels),
		"base_branch": r.BaseBranch, "setup_command": r.SetupCommand, "test_command": r.TestCommand,
	}
}

// Workspace is one company: a Jira site, a GitHub org, and how tickets map to repos.
type Workspace struct {
	ID    string
	Name  string
	Org   string // GitHub organization
	Color string

	// Jira
	JiraBaseURL           string // https://acme.atlassian.net (links, and API calls unless JiraCloudID is set)
	JiraCloudID           string // set for scoped API tokens / OAuth: calls go through api.atlassian.com
	JiraEmail             string
	JiraToken             string
	JiraAPIVersion        int // 3 = Jira Cloud, 2 = Jira Server / Data Center
	JiraJQL               string
	JiraProjects          []string // project keys owned here (resolves "build WEB-1")
	JiraTransitionOnStart string
	JiraTransitionOnPR    string
	JiraCommentOnPR       bool

	// GitHub
	GitHubToken  string
	GitHubAPIURL string
	GitHubWebURL string
	GitProtocol  string
	GitBaseURL   string // override the clone URL base (a local mirror; used by tests and demos)

	// Repo mapping
	Repos             []*RepoRule
	DefaultRepo       string
	DefaultBaseBranch string

	// Who belongs (group mode): anyone with an email at these domains is a member; Admins and
	// Members list individual emails.
	EmailDomains []string
	Admins       []string
	Members      []string

	// Notifications to the company's channels. The webhook URLs are secrets:
	// SLACK_WEBHOOK_URL_<ID>, TEAMS_WEBHOOK_URL_<ID> in .env.
	SlackWebhookURL string
	TeamsWebhookURL string
	// A bot token is tied to one Slack workspace. Companies with their own Slack set
	// SLACK_BOT_TOKEN_<ID>; the others use the group's SLACK_BOT_TOKEN.
	SlackBotToken string
	NotifyEvents  []string

	// Jobs that start by themselves, from Jira / GitHub webhooks (group mode). Off unless set;
	// each person must also opt in on their Settings page.
	AutoOn            string   // "" (off) | "label" | "assigned" | "status"
	AutoLabel         string   // AutoOn = "label": adding this label to a ticket starts its job
	AutoStatuses      []string // AutoOn = "status": moving a ticket here starts it
	JiraWebhookSecret string   // JIRA_WEBHOOK_SECRET_<ID>: signs this company's Jira webhook deliveries
}

// NewWorkspace returns a workspace with the defaults every company starts from.
func NewWorkspace(id string) *Workspace {
	return &Workspace{
		ID: id, Name: id, JiraAPIVersion: 3, JiraJQL: DefaultJQL, JiraCommentOnPR: true,
		GitHubAPIURL: "https://api.github.com", GitHubWebURL: "https://github.com", GitProtocol: "https",
		DefaultBaseBranch: "main", NotifyEvents: []string{"awaiting_approval", "done", "failed"}, AutoLabel: "alchemica",
	}
}

// RoleFor returns "admin", "member" or "" for a signed-in person's email.
func (w *Workspace) RoleFor(email string) string {
	email = pystr.Lower(email)
	if slices.Contains(w.Admins, email) {
		return "admin"
	}
	domain := email[strings.LastIndex(email, "@")+1:]
	if slices.Contains(w.Members, email) || slices.Contains(w.EmailDomains, domain) {
		return "member"
	}
	return ""
}

// JiraEnabled reports whether this company has a Jira site and token configured.
func (w *Workspace) JiraEnabled() bool { return w.JiraBaseURL != "" && w.JiraToken != "" }

// GitHubEnabled reports whether this company has a GitHub token configured.
func (w *Workspace) GitHubEnabled() bool { return w.GitHubToken != "" }

// JiraAPIBase is where Jira API calls go.
func (w *Workspace) JiraAPIBase() string {
	if w.JiraCloudID != "" {
		return "https://api.atlassian.com/ex/jira/" + w.JiraCloudID
	}
	return w.JiraBaseURL
}

// Qualify adds the company's GitHub org to a bare repo name.
func (w *Workspace) Qualify(repo string) string {
	repo = strings.TrimSpace(repo)
	if strings.Contains(repo, "/") || w.Org == "" {
		return repo
	}
	return w.Org + "/" + repo
}

// OwnsRepo reports whether owner/name is in this company's GitHub org.
func (w *Workspace) OwnsRepo(repo string) bool {
	owner, _, _ := strings.Cut(repo, "/")
	return ValidRepo(repo) && w.Org != "" && pystr.EqualLower(owner, w.Org)
}

var repoPart = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidRepo reports whether repo is exactly owner/name. Ticket text such as a `repo:` label
// reaches clone URLs and folder names, where "acme/../other-co/x" would mean another company's
// repository.
func ValidRepo(repo string) bool {
	owner, name, found := strings.Cut(repo, "/")
	for _, part := range []string{owner, name} {
		if !repoPart.MatchString(part) || part == "." || part == ".." {
			return false
		}
	}
	return found
}

// MayUseRepo reports whether this company's tickets may be built in a repository: it is in the
// company's GitHub org, mapped by one of its rules, or its default. Ticket text (a `repo:` label)
// can't reach beyond these.
func (w *Workspace) MayUseRepo(repo string) bool {
	return w.OwnsRepo(repo) || w.RuleFor(repo) != nil || (w.DefaultRepo != "" && pystr.EqualLower(repo, w.DefaultRepo))
}

// RuleFor returns the mapping rule for a repository, or nil.
func (w *Workspace) RuleFor(repo string) *RepoRule {
	for _, r := range w.Repos {
		if pystr.EqualLower(r.Repo, repo) {
			return r
		}
	}
	return nil
}

// ResolveRepo picks the repo for a work item: explicit hint > `repo:` label > mapping rules >
// default. It returns "" when nothing matches.
func (w *Workspace) ResolveRepo(item *models.WorkItem) string {
	if item.RepoHint != nil && *item.RepoHint != "" {
		return w.Qualify(*item.RepoHint)
	}
	for _, label := range item.Labels { // anyone who can edit the ticket sets labels: stay inside the company
		if len(label) > 5 && strings.EqualFold(label[:5], "repo:") {
			if repo := w.Qualify(label[5:]); w.MayUseRepo(repo) {
				return repo
			}
		}
	}
	for _, rule := range w.Repos {
		if rule.Matches(item) {
			return rule.Repo
		}
	}
	return w.DefaultRepo
}

// Public is the company as the API shows it: no secrets.
func (w *Workspace) Public() map[string]any {
	repos := make([]map[string]any, 0, len(w.Repos))
	for _, r := range w.Repos {
		repos = append(repos, r.public())
	}
	return map[string]any{
		"id": w.ID, "name": w.Name, "color": w.Color, "org": w.Org,
		"jira":         map[string]any{"enabled": w.JiraEnabled(), "base_url": w.JiraBaseURL, "projects": orEmpty(w.JiraProjects)},
		"github":       map[string]any{"enabled": w.GitHubEnabled(), "web_url": w.GitHubWebURL},
		"repos":        repos,
		"default_repo": nullable(w.DefaultRepo),
		"notify":       map[string]any{"slack": w.SlackWebhookURL != "", "teams": w.TeamsWebhookURL != "", "events": orEmpty(w.NotifyEvents)},
		"auto":         map[string]any{"on": w.AutoOn, "label": w.AutoLabel, "statuses": orEmpty(w.AutoStatuses)},
	}
}

// AutoRuleText is the company's auto-start rule in words (Settings and messages).
func (w *Workspace) AutoRuleText() string {
	switch {
	case w.AutoOn == "label":
		return fmt.Sprintf("when the label “%s” is added to a ticket assigned to you", w.AutoLabel)
	case w.AutoOn == "assigned":
		return "when a ticket is assigned to you"
	case w.AutoOn == "status" && len(w.AutoStatuses) > 0:
		quoted := make([]string, len(w.AutoStatuses))
		for i, st := range w.AutoStatuses {
			quoted[i] = "“" + st + "”"
		}
		return "when a ticket assigned to you moves to " + strings.Join(quoted, " or ")
	}
	return ""
}

// OIDC is the group's identity provider: Google Workspace, Microsoft Entra, Okta, … (OpenID Connect).
type OIDC struct {
	Issuer       string // https://accounts.google.com or https://login.microsoftonline.com/<tenant-id>/v2.0
	ClientID     string
	ClientSecret string
	Scopes       string
	Label        string // shown on the sign-in button
}

// Configured reports whether sign-in can work.
func (o *OIDC) Configured() bool { return o.Issuer != "" && o.ClientID != "" && o.ClientSecret != "" }

// AtlassianApp is an Atlassian OAuth 2.0 (3LO) app, so each person connects their own account.
type AtlassianApp struct {
	ClientID     string
	ClientSecret string // ALCHEMICA_ATLASSIAN_CLIENT_SECRET
}

// GitHubApp is a GitHub App installed on the companies' orgs; people connect with its user tokens.
type GitHubApp struct {
	ClientID     string
	ClientSecret string // ALCHEMICA_GITHUB_APP_CLIENT_SECRET
	Slug         string // github.com/apps/<slug>: used for the "install on your org" link
	WebURL       string // GitHub Enterprise: https://github.example.com
	APIURL       string // GitHub Enterprise: https://github.example.com/api/v3
}

// Host is the GitHub host the app belongs to, e.g. github.com.
func (g *GitHubApp) Host() string {
	_, rest, found := strings.Cut(g.WebURL, "://")
	if !found {
		rest = g.WebURL
	}
	return strings.ToLower(strings.Trim(rest, "/"))
}

// Budgets are monthly spending limits (USD, calendar months in UTC). 0 = no limit. These are the
// defaults; group admins can override any of them on the admin page.
type Budgets struct {
	GroupMonthlyUSD   float64
	CompanyMonthlyUSD float64            // each company, unless listed in Companies
	PersonMonthlyUSD  float64            // each person, unless listed in People
	Companies         map[string]float64 // workspace id -> USD
	People            map[string]float64 // email -> USD
	WarnAt            float64            // show a warning from this share of a limit
}

// DefaultFor returns the configured limit for a scope: "group", "company:<id>" or "person:<id>".
func (b *Budgets) DefaultFor(scope, email string) (float64, error) {
	kind, key, _ := strings.Cut(scope, ":")
	switch kind {
	case "group":
		return b.GroupMonthlyUSD, nil
	case "company":
		if v, ok := b.Companies[key]; ok {
			return v, nil
		}
		return b.CompanyMonthlyUSD, nil
	case "person":
		if v, ok := b.People[pystr.Lower(email)]; ok {
			return v, nil
		}
		return b.PersonMonthlyUSD, nil
	}
	return 0, fmt.Errorf("unknown budget scope %q", scope)
}

// Notify configures Slack, Microsoft Teams and device notifications. Channel webhooks are set
// per company.
type Notify struct {
	SlackBotToken string // SLACK_BOT_TOKEN: a Slack app's bot token, to message people directly
	// Web Push (notifications on people's phones and desktops): ALCHEMICA_VAPID_PRIVATE_KEY, from
	// `alchemica keygen`. Unset: no push notifications.
	VAPIDPrivateKey string
	VAPIDSubject    string // who the push services may contact: the public URL, or ALCHEMICA_VAPID_SUBJECT
	AllowedHosts    []string
	RetryMinutes    []int
}

// PushEnabled reports whether device notifications are set up.
func (n *Notify) PushEnabled() bool { return n.VAPIDPrivateKey != "" }

// HostAllowed reports whether notifications may be posted to a host. A "*.example.com" pattern
// matches subdomains only, so look-alikes such as hooks.slack.com.evil.com never pass.
func (n *Notify) HostAllowed(host string) bool {
	host = strings.TrimRight(pystr.Lower(host), ".")
	for _, pattern := range n.AllowedHosts {
		pattern = pystr.Lower(pattern)
		if strings.HasPrefix(pattern, "*.") && strings.HasSuffix(host, pattern[1:]) && host != pattern[2:] {
			return true
		}
		if host == pattern {
			return true
		}
	}
	return false
}

// Group is the shared, multi-person mode: sign in with SSO; everyone sees only their companies
// and jobs.
type Group struct {
	Enabled             bool
	PublicURL           string   // https://alchemica.your-group.com (the OIDC redirect URI is <PublicURL>/auth/callback)
	Admins              []string // emails of group admins
	AllowedDomains      []string // empty = any account the IdP signs in
	SessionDays         int
	SecretKey           string // signs the short-lived login cookie (ALCHEMICA_SECRET_KEY)
	OIDC                OIDC
	Atlassian           AtlassianApp
	GitHub              GitHubApp
	EncryptionKeys      []string // ALCHEMICA_ENCRYPTION_KEY (comma-separated to rotate)
	GitHubWebhookSecret string   // ALCHEMICA_GITHUB_WEBHOOK_SECRET: the GitHub App's webhook secret
	AutoStartPerHour    int      // most jobs one person's tickets can start automatically in an hour
}

// RedirectURI is the OIDC redirect URI to register with the identity provider.
func (g *Group) RedirectURI() string { return strings.TrimRight(g.PublicURL, "/") + "/auth/callback" }

// SecureCookies reports whether cookies get the Secure flag (the public URL is HTTPS).
func (g *Group) SecureCookies() bool { return strings.HasPrefix(g.PublicURL, "https://") }

// Allows reports whether an email's domain may sign in.
func (g *Group) Allows(email string) bool {
	if len(g.AllowedDomains) == 0 {
		return true
	}
	email = pystr.Lower(email)
	return slices.Contains(g.AllowedDomains, email[strings.LastIndex(email, "@")+1:])
}

// Problems lists what's missing before group mode can start. Role "worker" is a job worker,
// which never serves sign-ins, so it needs neither the identity provider's secret nor the cookie key.
func (g *Group) Problems(role string) []string {
	var out []string
	signsIn := role != "worker"
	if g.PublicURL == "" {
		out = append(out, "[group] public_url (or ALCHEMICA_PUBLIC_URL), e.g. https://alchemica.your-group.com")
	}
	if signsIn && g.OIDC.Issuer == "" {
		out = append(out, "[group.oidc] issuer, e.g. https://accounts.google.com")
	}
	if signsIn && g.OIDC.ClientID == "" {
		out = append(out, "[group.oidc] client_id or ALCHEMICA_OIDC_CLIENT_ID (from your IdP app registration)")
	}
	if signsIn && g.OIDC.ClientSecret == "" {
		out = append(out, "ALCHEMICA_OIDC_CLIENT_SECRET")
	}
	if signsIn && len(g.SecretKey) < 32 {
		out = append(out, "ALCHEMICA_SECRET_KEY (32+ random characters; `alchemica keygen` prints one)")
	}
	if len(g.Admins) == 0 {
		out = append(out, "[group] admins (at least one email)")
	}
	if g.Atlassian.ClientID == "" && g.GitHub.ClientID == "" {
		out = append(out, "[group.atlassian] client_id and/or [group.github] client_id, so people can connect their accounts")
	}
	if g.Atlassian.ClientID != "" && g.Atlassian.ClientSecret == "" {
		out = append(out, "ALCHEMICA_ATLASSIAN_CLIENT_SECRET")
	}
	if g.GitHub.ClientID != "" && g.GitHub.ClientSecret == "" {
		out = append(out, "ALCHEMICA_GITHUB_APP_CLIENT_SECRET")
	}
	if len(g.EncryptionKeys) == 0 {
		out = append(out, "ALCHEMICA_ENCRYPTION_KEY (encrypts people's tokens; generate one with `alchemica keygen`)")
	}
	return out
}

// Sandbox says where agent runs, tests and steps execute.
//
// "local": directly on this machine (personal mode).
// "docker": one locked-down container per job, with no secrets inside. Required in group mode.
type Sandbox struct {
	Mode   string
	Image  string
	Docker string // the docker CLI
	// "per-job": each job gets its own --internal network that only the two proxies join, so jobs
	// can't reach each other. A network name instead: one shared internal network (jobs CAN reach
	// each other; only for a single person's own machine).
	Network              string
	LLMProxyContainer    string // attached to each job's network as LLMProxyURL's host
	EgressProxyContainer string // ... and as EgressProxyURL's host
	Runtime              string // "runsc" for gVisor, if installed
	CPUs                 float64
	Memory               string
	Pids                 int
	TimeoutMinutes       int
	LLMProxyURL          string // as seen from inside the job network
	EgressProxyURL       string
	EgressAllow          []string
	HostHome             string // if the worker itself runs in a container: the host path of ALCHEMICA_HOME
	User                 string // uid:gid for job containers; default: the worker's own uid:gid
}

// Agent configures the coding agent.
type Agent struct {
	Backend           string // "agent" (the real one; "claude" is accepted too) or "dry-run" (no model calls)
	Provider          string // "anthropic" | "openai" | "gemini"; openai also covers OpenAI-compatible endpoints
	Model             string
	BaseURL           string // an OpenAI-compatible endpoint, e.g. http://localhost:11434/v1 for Ollama
	Effort            string
	MaxTurns          int
	MaxBudgetUSD      float64
	FixAttempts       int // how many times to hand failing tests back to the agent
	AllowWeb          bool
	OSSandbox         bool
	ExtraInstructions string
	BlockedCommands   []string
}

// DryRun reports whether jobs run without calling a model.
func (a *Agent) DryRun() bool { return a.Backend == "dry-run" }

// Settings is everything alchemica was configured with.
type Settings struct {
	Workspaces     []*Workspace
	Title          string // dashboard title, e.g. your group's name
	Home           string // where alchemica keeps its data (~/.alchemica)
	DatabaseURL    string // e.g. postgresql://alchemica@db/alchemica; blank = SQLite in Home
	BranchPrefix   string
	GitAuthorName  string
	GitAuthorEmail string

	// Pipeline
	AutoPublish       bool // false = wait for your approval before push + PR
	DraftPR           bool
	MaxConcurrentJobs int

	// Server
	ServerHost  string
	ServerPort  int
	ServerToken string

	Agent              Agent
	Group              Group
	Sandbox            Sandbox
	Budgets            Budgets
	Notifications      Notify
	AuditRetentionDays int
	Steps              *steps.Registry // custom steps from [[tasks]] and from Go code
	ConfigPath         string
}

// New returns settings with every default and no companies.
func New() *Settings {
	return &Settings{
		Title: "alchemica", Home: defaultHome(), BranchPrefix: "alchemica/",
		DraftPR: true, MaxConcurrentJobs: 2,
		ServerHost: "127.0.0.1", ServerPort: 21312,
		Agent: Agent{
			Backend: "agent", Provider: "anthropic", Model: "claude-opus-5-5", Effort: "high", MaxTurns: 200, MaxBudgetUSD: 20,
			FixAttempts: 1, AllowWeb: true, BlockedCommands: slices.Clone(DefaultBlockedCommands),
		},
		Group: Group{SessionDays: 7, AutoStartPerHour: 5,
			OIDC:   OIDC{Scopes: "openid email profile", Label: "your company account"},
			GitHub: GitHubApp{WebURL: "https://github.com", APIURL: "https://api.github.com"}},
		Sandbox: Sandbox{
			Mode: "local", Image: "alchemica-runner:latest", Docker: "docker", Network: "per-job",
			LLMProxyContainer: "alchemica-llm-proxy", EgressProxyContainer: "alchemica-egress-proxy",
			CPUs: 2, Memory: "4g", Pids: 512, TimeoutMinutes: 120,
			LLMProxyURL: "http://llm-proxy:8787", EgressProxyURL: "http://egress-proxy:3128",
			EgressAllow: slices.Clone(DefaultEgressAllow),
		},
		Budgets:            Budgets{WarnAt: 0.8, Companies: map[string]float64{}, People: map[string]float64{}},
		Notifications:      Notify{AllowedHosts: slices.Clone(DefaultNotifyHosts), RetryMinutes: []int{1, 5, 30, 120, 360}},
		AuditRetentionDays: 365,
		Steps:              steps.NewRegistry(),
	}
}

// DBPath is the SQLite file used when no database URL is configured.
func (s *Settings) DBPath() string { return filepath.Join(s.Home, "alchemica.db") }

// DBURL is what to open: the configured database URL, or the SQLite file in Home.
func (s *Settings) DBURL() string {
	if s.DatabaseURL != "" {
		return s.DatabaseURL
	}
	return s.DBPath()
}

// ReposDir holds the cached clones.
func (s *Settings) ReposDir() string { return filepath.Join(s.Home, "repos") }

// WorktreesDir holds each job's checkout.
func (s *Settings) WorktreesDir() string { return filepath.Join(s.Home, "worktrees") }

// Default returns the first company, creating one named "default" if there is none.
func (s *Settings) Default() *Workspace {
	if len(s.Workspaces) == 0 {
		s.Workspaces = append(s.Workspaces, NewWorkspace("default"))
		s.colorize()
	}
	return s.Workspaces[0]
}

// FindWorkspace returns the company with that id (any case), or nil.
func (s *Settings) FindWorkspace(id string) *Workspace {
	if id == "" {
		return nil
	}
	for _, ws := range s.Workspaces {
		if pystr.EqualLower(ws.ID, id) {
			return ws
		}
	}
	return nil
}

// WorkspacesForRepo returns the companies whose GitHub org owns owner/name.
func (s *Settings) WorkspacesForRepo(repo string) []*Workspace {
	var out []*Workspace
	for _, ws := range s.Workspaces {
		if ws.OwnsRepo(repo) {
			out = append(out, ws)
		}
	}
	return out
}

// SlackBotTokenFor returns the bot token for direct messages about a company's work: its own
// Slack, or the group's.
func (s *Settings) SlackBotTokenFor(workspace string) string {
	if ws := s.FindWorkspace(workspace); ws != nil && ws.SlackBotToken != "" {
		return ws.SlackBotToken
	}
	return s.Notifications.SlackBotToken
}

func (s *Settings) colorize() {
	for i, ws := range s.Workspaces {
		if ws.Color == "" {
			ws.Color = Palette[i%len(Palette)]
		}
	}
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
