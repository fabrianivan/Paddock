package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"

	"github.com/code-alchemica/alchemica/internal/paths"
	"github.com/code-alchemica/alchemica/internal/pystr"
	"github.com/code-alchemica/alchemica/internal/steps"
)

// defaultHome is ~/.alchemica, or "" when there's no telling where the home folder is (Load then
// asks for ALCHEMICA_HOME).
func defaultHome() string {
	home, err := paths.Home()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".alchemica")
}

// LoadDotenv reads KEY=VALUE lines from a .env file; variables already in the environment win.
// A path that isn't a regular file (missing, a folder) means no .env, as with Python's
// Path.is_file(). A .env that is there but can't be read is an error: quietly losing every secret
// in it would only show up later as companies that aren't connected.
func LoadDotenv(path string) error {
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	// Python read it as UTF-8 text and stopped on anything else. Read as bytes, a UTF-16 file
	// (what PowerShell's > writes) would set nothing, without a word.
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return fmt.Errorf("%s isn't UTF-8 text: save it as UTF-8", path)
	}
	text := strings.TrimPrefix(string(raw), "\ufeff") // a UTF-8 BOM isn't part of the first name
	for i, line := range pystr.SplitLines(text) {     // as Python split it: \r alone ends a line too
		line = pystr.Strip(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = pystr.Strip(strings.TrimPrefix(pystr.Strip(key), "export "))
		value = pystr.Strip(value)
		if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '"' || value[0] == '\'') {
			value = value[1 : len(value)-1]
		}
		if key == "" {
			return fmt.Errorf("%s:%d: there's no name before the =", path, i+1)
		}
		if _, set := os.LookupEnv(key); !set {
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("%s:%d: %v", path, i+1, err)
			}
		}
	}
	return nil
}

// FindConfig returns the config file to use, or "".
func FindConfig() string {
	candidates := []string{os.Getenv("ALCHEMICA_CONFIG"), "alchemica.toml"}
	if home := defaultHome(); home != "" {
		candidates = append(candidates, filepath.Join(home, "config.toml"))
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		c = paths.ExpandUser(c)
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return realPath(c)
		}
	}
	return ""
}

// realPath is p made absolute, with symlinks resolved (as Python's Path.resolve() did): the .env
// read is the one beside the real config file, not beside a link to it.
func realPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// env returns the first non-empty environment variable among names, or "".
func env(names ...string) string {
	for _, n := range names {
		if n == "" {
			continue
		}
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

func envOr(def string, names ...string) string {
	if v := env(names...); v != "" {
		return v
	}
	return def
}

var nonEnvChars = regexp.MustCompile(`[^A-Za-z0-9]+`)

// EnvSuffix turns a workspace id into an env var suffix: "acme-corp" -> "ACME_CORP".
func EnvSuffix(id string) string {
	return strings.ToUpper(strings.Trim(nonEnvChars.ReplaceAllString(id, "_"), "_"))
}

// ---- reading alchemica.toml ------------------------------------------------------------------------

// problems collects the mistakes found while reading the settings, so Load can name them all at
// once.
type problems []string

func (p *problems) add(format string, args ...any) {
	if msg := fmt.Sprintf(format, args...); !slices.Contains(*p, msg) {
		*p = append(*p, msg)
	}
}

// table is one table of alchemica.toml. A missing key gives the default. A value of the wrong
// type is noted as a problem, so a typo is refused instead of quietly replaced by a default
// nobody chose: a budget of "1,000" must not mean "no limit", and allowed_domains = "acme.com"
// must not mean "anyone".
type table struct {
	m     map[string]any
	where string // names the table in messages: "[budgets]", "[[workspaces]] acme:", …
	probs *problems
	from  map[string]string // a merged table's keys that came from another table: that table's name
}

func (t table) at(key string) string {
	where := t.where
	if w, ok := t.from[key]; ok {
		where = w
	}
	if where == "" {
		return key
	}
	return where + " " + key
}

func (t table) has(key string) bool { _, ok := t.m[key]; return ok }

// blank reports whether key is missing or holds only blank text. A value of the wrong type isn't
// blank: str has already named it, and "needs a …" would contradict that message.
func (t table) blank(key string) bool {
	switch v := t.m[key].(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	}
	return false
}

// show writes a value the way it looks in TOML, for messages.
func show(v any) string {
	switch x := v.(type) {
	case string:
		return strconv.Quote(x)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case map[string]any:
		return "a table"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = show(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprint(v)
}

// sub is a table inside this one; where names it in messages.
func (t table) sub(key, where string) table {
	out := table{m: map[string]any{}, where: where, probs: t.probs}
	switch v := t.m[key].(type) {
	case nil:
	case map[string]any:
		out.m = v
	default:
		t.probs.add("%s should be a table, not %s", t.at(key), show(v))
	}
	return out
}

// tables reads an array of tables ([[spelled]] in TOML). Each entry is named "[[spelled]] #n" plus
// suffix in messages.
func (t table) tables(key, spelled, suffix string) []table {
	v, ok := t.m[key]
	if !ok {
		return nil
	}
	list, isList := v.([]any)
	var out []table
	for i, e := range list {
		m, isTable := e.(map[string]any)
		if !isTable {
			isList = false
			break
		}
		out = append(out, table{m: m, where: fmt.Sprintf("[[%s]] #%d%s", spelled, i+1, suffix), probs: t.probs})
	}
	if !isList {
		found := "a list of other values"
		switch v.(type) {
		case map[string]any:
			found = "a table"
		case []any:
		default:
			found = show(v)
		}
		t.probs.add("%s: write each entry as [[%s]] (found %s)", t.at(key), spelled, found)
		return nil
	}
	return out
}

// str reads text. Numbers are taken as written; anything else is a mistake.
func (t table) str(key, def string) string {
	switch v := t.m[key].(type) {
	case nil:
		return def
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	default:
		t.probs.add("%s should be text in quotes, not %s", t.at(key), show(v))
		return def
	}
}

// optStr is like str, but tells a value left out (nil) from one written as "".
func (t table) optStr(key string) *string {
	if !t.has(key) {
		return nil
	}
	v := t.str(key, "")
	return &v
}

// num reads a number; text holding a number counts, as Python's float() took it.
func (t table) num(key string, def float64) float64 {
	var f float64
	switch v := t.m[key].(type) {
	case nil:
		return def
	case int64:
		return float64(v)
	case float64:
		f = v
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			t.probs.add("%s = %s isn't a number", t.at(key), show(v))
			return def
		}
		f = parsed
	default:
		t.probs.add("%s = %s isn't a number", t.at(key), show(v))
		return def
	}
	if math.IsNaN(f) {
		t.probs.add("%s = %s isn't a number", t.at(key), show(t.m[key]))
		return def
	}
	return f
}

// integer reads a whole number. As with Python's int(), a fraction is cut off (8080.0 is 8080),
// and text must hold a whole number.
func (t table) integer(key string, def int) int {
	switch v := t.m[key].(type) {
	case nil:
		return def
	case int64:
		return int(v)
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return int(v)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	t.probs.add("%s = %s isn't a whole number", t.at(key), show(t.m[key]))
	return def
}

// boolean reads a switch: true or false, the numbers 1 and 0, or as text true/false, yes/no,
// on/off or 1/0 (any case). Anything else is a mistake rather than a quiet "off" (the Python
// version took any other value as off).
func (t table) boolean(key string, def bool) bool {
	v, ok := t.m[key]
	if !ok {
		return def
	}
	if b, ok := parseBool(v); ok {
		return b
	}
	t.probs.add("%s should be true or false, not %s", t.at(key), show(v))
	return def
}

func parseBool(v any) (value, ok bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case int64:
		return x == 1, x == 0 || x == 1
	case string:
		switch strings.ToLower(pystr.Strip(x)) {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off":
			return false, true
		}
	}
	return false, false
}

// envBool reads a switch from the environment, where it overrides the config.
func envBool(name string, def bool, probs *problems) bool {
	v := env(name)
	if v == "" {
		return def
	}
	b, ok := parseBool(v)
	if !ok {
		probs.add("%s = %s should be true or false", name, strconv.Quote(v))
		return def
	}
	return b
}

// strs reads a list of text. A lone string is a mistake, not a list of one: for allow and deny
// lists that difference is all that matters.
func (t table) strs(key string) []string {
	v, ok := t.m[key]
	if !ok {
		return nil
	}
	list, isList := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, isStr := e.(string)
		if !isStr {
			isList = false
			break
		}
		out = append(out, s)
	}
	if !isList {
		if s, isStr := v.(string); isStr {
			t.probs.add("%s should be a list, like [%s]", t.at(key), strconv.Quote(s))
		} else {
			t.probs.add("%s should be a list of text in quotes, not %s", t.at(key), show(v))
		}
		return nil
	}
	return out
}

// ints reads a list of whole numbers (fractions are cut off, as Python's int() did).
func (t table) ints(key string) []int {
	v, ok := t.m[key]
	if !ok {
		return nil
	}
	list, isList := v.([]any)
	out := make([]int, 0, len(list))
	for _, e := range list {
		elem := table{m: map[string]any{"x": e}, probs: &problems{}}
		n := elem.integer("x", 0)
		if len(*elem.probs) > 0 {
			isList = false
			break
		}
		out = append(out, n)
	}
	if !isList {
		t.probs.add("%s should be a list of whole numbers, like [1, 5, 30], not %s", t.at(key), show(v))
		return nil
	}
	return out
}

func lower(list []string) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = pystr.Lower(s)
	}
	return out
}

func domains(list []string) []string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = strings.TrimLeft(pystr.Lower(s), "@")
	}
	return out
}

// merged lays b over a: a company's [workspaces.jira] over the shared [jira]. A mistake in a
// value it took from a is named as a's, once, not once per company.
func merged(a, b table, where string) table {
	out := table{m: map[string]any{}, where: where, probs: a.probs, from: map[string]string{}}
	for k, v := range a.m {
		out.m[k], out.from[k] = v, a.where
	}
	for k, v := range b.m {
		out.m[k] = v
		delete(out.from, k)
	}
	return out
}

// limits reads [budgets.companies] or [budgets.people]. Names are matched without regard to case,
// so two spellings of one name are a mistake: which one should win?
func (t table) limits() map[string]float64 {
	out := map[string]float64{}
	for _, k := range slices.Sorted(maps.Keys(t.m)) {
		lk := pystr.Lower(k)
		if _, twice := out[lk]; twice {
			t.probs.add("%s has %q twice (names are matched without regard to case)", t.where, lk)
			continue
		}
		out[lk] = t.num(k, 0)
	}
	return out
}

// ---- building ----------------------------------------------------------------------------------

func rules(raw []table, ws *Workspace) []*RepoRule {
	out := make([]*RepoRule, 0, len(raw))
	for _, r := range raw {
		repo := strings.TrimSpace(r.str("repo", ""))
		if repo == "" {
			if r.blank("repo") { // a value of the wrong type was already named by str
				r.probs.add(`%s needs a repo, like repo = "web-app"`, r.where)
			}
			continue
		}
		out = append(out, &RepoRule{
			Repo: ws.Qualify(repo), Projects: r.strs("projects"), Components: r.strs("components"), Labels: r.strs("labels"),
			BaseBranch: r.optStr("base_branch"), SetupCommand: r.optStr("setup_command"), TestCommand: r.optStr("test_command"),
		})
	}
	return out
}

// buildWorkspace merges a workspace table over the shared defaults, then pulls secrets from the
// environment.
//
// Secrets are looked up as: the env var named by `token_env` / `email_env`, then
// JIRA_API_TOKEN_<ID> / JIRA_EMAIL_<ID> / GITHUB_TOKEN_<ID>, then the shared JIRA_API_TOKEN /
// JIRA_EMAIL / GITHUB_TOKEN. One Atlassian API token works on every Jira Cloud site your account
// can open, so the shared variables are often enough.
func buildWorkspace(id string, spec table, repos []table, jiraDefaults, ghDefaults table, legacy bool) *Workspace {
	jira, gh := jiraDefaults, ghDefaults
	notify, auto := table{m: map[string]any{}, probs: spec.probs}, table{m: map[string]any{}, probs: spec.probs}
	if !legacy {
		jira = merged(jiraDefaults, spec.sub("jira", ""), spec.where+" [jira]")
		gh = merged(ghDefaults, spec.sub("github", ""), spec.where+" [github]")
		notify = spec.sub("notify", spec.where+" [notify]")
		auto = spec.sub("auto", spec.where+" [auto]")
	}
	sfx := EnvSuffix(id)
	only := func(name string) string { // an env var that only the single-company format reads
		if legacy {
			return name
		}
		return ""
	}

	ws := NewWorkspace(id)
	if name := spec.str("name", ""); name != "" {
		ws.Name = name
	}
	ws.Color = spec.str("color", "")
	ws.Org = envOr(firstNonEmpty(spec.str("github_org", ""), gh.str("org", ""), spec.str("org", "")), only("ALCHEMICA_ORG"))

	ws.JiraBaseURL = strings.TrimRight(envOr(jira.str("base_url", ""), "JIRA_BASE_URL_"+sfx, only("JIRA_BASE_URL")), "/")
	ws.JiraCloudID = envOr(jira.str("cloud_id", ""), "JIRA_CLOUD_ID_"+sfx)
	ws.JiraEmail = envOr(jira.str("email", ""), jira.str("email_env", ""), "JIRA_EMAIL_"+sfx, "JIRA_EMAIL")
	ws.JiraToken = env(jira.str("token_env", ""), "JIRA_API_TOKEN_"+sfx, "JIRA_API_TOKEN")
	ws.JiraAPIVersion = jira.integer("api_version", ws.JiraAPIVersion)
	ws.JiraJQL = jira.str("jql", ws.JiraJQL)
	for _, p := range jira.strs("projects") {
		ws.JiraProjects = append(ws.JiraProjects, strings.ToUpper(p))
	}
	ws.JiraTransitionOnStart = jira.str("transition_on_start", "")
	ws.JiraTransitionOnPR = jira.str("transition_on_pr", "")
	ws.JiraCommentOnPR = jira.boolean("comment_on_pr", true)

	ws.GitHubToken = env(gh.str("token_env", ""), "GITHUB_TOKEN_"+sfx, "GITHUB_TOKEN", "GH_TOKEN")
	ws.GitHubAPIURL = strings.TrimRight(gh.str("api_url", ws.GitHubAPIURL), "/")
	ws.GitHubWebURL = strings.TrimRight(gh.str("web_url", ws.GitHubWebURL), "/")
	ws.GitProtocol = gh.str("git_protocol", ws.GitProtocol)
	ws.GitBaseURL = envOr(gh.str("git_base_url", ""), "ALCHEMICA_GIT_BASE_URL")

	ws.DefaultBaseBranch = spec.str("default_base_branch", ws.DefaultBaseBranch)
	ws.EmailDomains = domains(spec.strs("email_domains"))
	ws.Admins = lower(spec.strs("admins"))
	ws.Members = lower(spec.strs("members"))
	ws.Repos = rules(repos, ws)
	if d := strings.TrimSpace(spec.str("default_repo", "")); d != "" {
		ws.DefaultRepo = ws.Qualify(d)
	}

	ws.SlackWebhookURL = env(notify.str("slack_webhook_env", ""), "SLACK_WEBHOOK_URL_"+sfx)
	ws.TeamsWebhookURL = env(notify.str("teams_webhook_env", ""), "TEAMS_WEBHOOK_URL_"+sfx)
	ws.SlackBotToken = env("SLACK_BOT_TOKEN_" + sfx)
	if notify.has("events") {
		ws.NotifyEvents = notify.strs("events")
	}
	ws.AutoOn = pystr.Lower(auto.str("on", ""))
	switch ws.AutoOn {
	case "", "label", "assigned", "status":
	default:
		spec.probs.add(`%s on = %q: use "label", "assigned", "status" or leave it out`, auto.where, ws.AutoOn)
		ws.AutoOn = ""
	}
	ws.AutoLabel = auto.str("label", ws.AutoLabel)
	ws.AutoStatuses = auto.strs("statuses")
	ws.JiraWebhookSecret = env("JIRA_WEBHOOK_SECRET_" + sfx)
	return ws
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Load reads the settings. configPath "" means: look in the usual places (see FindConfig).
// A missing config file is fine: everything then comes from defaults and the environment.
// Mistakes in the file are refused, all of them named in one error.
func Load(configPath string) (*Settings, error) {
	if err := LoadDotenv(".env"); err != nil {
		return nil, err
	}
	path := ""
	if configPath == "" {
		configPath = os.Getenv("ALCHEMICA_CONFIG")
		if _, err := paths.Expand(configPath); err != nil { // Python's expanduser refused these too
			return nil, fmt.Errorf("ALCHEMICA_CONFIG: %w", err)
		}
		path = FindConfig()
	} else {
		p, err := paths.Expand(configPath)
		if err != nil {
			return nil, err
		}
		path = realPath(p)
	}
	probs := &problems{}
	data := table{m: map[string]any{}, probs: probs}
	if path != "" {
		if err := LoadDotenv(filepath.Join(filepath.Dir(path), ".env")); err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		if err := toml.Unmarshal(raw, &data.m); err != nil {
			var de *toml.DecodeError
			if errors.As(err, &de) {
				row, col := de.Position()
				return nil, fmt.Errorf("%s:%d:%d: %s", path, row, col, de.Error())
			}
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}

	general, jiraDefaults, ghDefaults := data.sub("general", "[general]"), data.sub("jira", "[jira]"), data.sub("github", "[github]")
	pipeline, server, agent := data.sub("pipeline", "[pipeline]"), data.sub("server", "[server]"), data.sub("agent", "[agent]")

	s := New()
	s.ConfigPath = path
	s.Title = general.str("name", s.Title)
	home, homeFrom := general.str("home", ""), general.at("home")
	if v := env("ALCHEMICA_HOME"); v != "" {
		home, homeFrom = v, "ALCHEMICA_HOME"
	}
	switch home = strings.TrimSpace(home); {
	case home == "" && s.Home == "":
		probs.add("there's no telling where your home folder is: set ALCHEMICA_HOME to where alchemica should keep its data")
	case home == "": // left out or empty: ~/.alchemica
	default:
		if p, err := paths.Expand(home); err != nil {
			probs.add("%s: %v", homeFrom, err)
		} else {
			s.Home = p
		}
	}
	s.DatabaseURL = envOr(data.sub("database", "[database]").str("url", ""), "ALCHEMICA_DATABASE_URL")
	s.BranchPrefix = general.str("branch_prefix", s.BranchPrefix)
	s.GitAuthorName = ghDefaults.str("author_name", "")
	s.GitAuthorEmail = ghDefaults.str("author_email", "")

	if specs := data.tables("workspaces", "workspaces", ""); len(specs) > 0 {
		for i, spec := range specs {
			id := strings.TrimSpace(spec.str("id", ""))
			if id == "" {
				id = strings.Trim(nonSlug.ReplaceAllString(pystr.Lower(spec.str("name", "")), "-"), "-") // "İzmir" is "i-zmir", as before
			}
			if id == "" {
				if spec.blank("id") {
					probs.add("[[workspaces]] #%d needs an id, like id = \"acme\"", i+1)
				}
				continue
			}
			spec.where = "[[workspaces]] " + id + ":"
			repos := spec.tables("repos", "workspaces.repos", " ("+id+")")
			s.Workspaces = append(s.Workspaces, buildWorkspace(id, spec, repos, jiraDefaults, ghDefaults, false))
		}
		for _, key := range []string{"repos", "default_repo"} { // read only in the single-company format
			if data.has(key) {
				probs.add("%s at the top level is only read when there are no [[workspaces]]: move it into a company's table", key)
			}
		}
	} else { // single-company config (the original format)
		org := general.str("org", "code-alchemica")
		spec := table{m: map[string]any{
			"name": general.str("company", org), "github_org": org,
			"default_base_branch": general.str("default_base_branch", "main"),
		}, where: "[general]", probs: probs}
		if d := firstNonEmpty(data.str("default_repo", ""), general.str("default_repo", "")); d != "" {
			spec.m["default_repo"] = d
		}
		repos := data.tables("repos", "repos", "")
		s.Workspaces = append(s.Workspaces, buildWorkspace(general.str("id", org), spec, repos, jiraDefaults, ghDefaults, true))
	}
	// Ids must differ, and so must the env var names made from them (JIRA_API_TOKEN_<ID>, …):
	// "acme-corp" and "acme.corp" would read each other's tokens.
	ids, suffixes := map[string]bool{}, map[string]string{}
	for _, ws := range s.Workspaces {
		sfx := EnvSuffix(ws.ID)
		switch {
		case ids[pystr.Lower(ws.ID)]:
			probs.add("workspace ids must be unique: %q appears twice", ws.ID)
		case sfx == "":
			probs.add("workspace id %q needs a letter or a digit from A to Z or 0 to 9: its env vars are named after it", ws.ID)
		case suffixes[sfx] != "":
			probs.add("workspaces %q and %q would share the env vars named after them (…_%s): give one of them another id", suffixes[sfx], ws.ID, sfx)
		}
		ids[pystr.Lower(ws.ID)], suffixes[sfx] = true, ws.ID
	}
	s.colorize()

	s.AutoPublish = envBool("ALCHEMICA_AUTO_PUBLISH", pipeline.boolean("auto_publish", s.AutoPublish), probs)
	s.DraftPR = pipeline.boolean("draft_pr", s.DraftPR)
	s.MaxConcurrentJobs = pipeline.integer("max_concurrent_jobs", s.MaxConcurrentJobs)

	s.ServerHost = envOr(server.str("host", s.ServerHost), "ALCHEMICA_HOST")
	if v := env("ALCHEMICA_PORT"); v != "" {
		s.ServerPort = (table{m: map[string]any{"ALCHEMICA_PORT": v}, probs: probs}).integer("ALCHEMICA_PORT", s.ServerPort)
	} else {
		s.ServerPort = server.integer("port", s.ServerPort)
	}
	s.ServerToken = env("ALCHEMICA_SERVER_TOKEN")

	group := data.sub("group", "[group]")
	oidc, ghApp, atlassian := group.sub("oidc", "[group.oidc]"), group.sub("github", "[group.github]"), group.sub("atlassian", "[group.atlassian]")
	g := &s.Group
	g.Enabled = envBool("ALCHEMICA_GROUP", group.boolean("enabled", false), probs)
	g.PublicURL = strings.TrimRight(envOr(group.str("public_url", ""), "ALCHEMICA_PUBLIC_URL"), "/")
	g.Admins = lower(group.strs("admins"))
	g.AllowedDomains = domains(group.strs("allowed_domains"))
	g.SessionDays = group.integer("session_days", 7)
	g.SecretKey = env("ALCHEMICA_SECRET_KEY")
	g.OIDC = OIDC{
		Issuer:       strings.TrimRight(oidc.str("issuer", ""), "/"),
		ClientID:     envOr(oidc.str("client_id", ""), "ALCHEMICA_OIDC_CLIENT_ID"),
		ClientSecret: env("ALCHEMICA_OIDC_CLIENT_SECRET"),
		Scopes:       oidc.str("scopes", "openid email profile"),
		Label:        oidc.str("label", "your company account"),
	}
	g.Atlassian = AtlassianApp{
		ClientID:     envOr(atlassian.str("client_id", ""), "ALCHEMICA_ATLASSIAN_CLIENT_ID"),
		ClientSecret: env("ALCHEMICA_ATLASSIAN_CLIENT_SECRET"),
	}
	g.GitHub = GitHubApp{
		ClientID:     envOr(ghApp.str("client_id", ""), "ALCHEMICA_GITHUB_APP_CLIENT_ID"),
		ClientSecret: env("ALCHEMICA_GITHUB_APP_CLIENT_SECRET"),
		Slug:         ghApp.str("slug", ""),
		WebURL:       strings.TrimRight(ghApp.str("web_url", "https://github.com"), "/"),
		APIURL:       strings.TrimRight(ghApp.str("api_url", "https://api.github.com"), "/"),
	}
	g.EncryptionKeys = nil
	for _, k := range strings.Split(env("ALCHEMICA_ENCRYPTION_KEY"), ",") {
		if strings.TrimSpace(k) != "" {
			g.EncryptionKeys = append(g.EncryptionKeys, k)
		}
	}
	g.GitHubWebhookSecret = env("ALCHEMICA_GITHUB_WEBHOOK_SECRET")
	g.AutoStartPerHour = group.integer("auto_start_per_hour", 5)

	n := data.sub("notifications", "[notifications]")
	s.Notifications.SlackBotToken = env("SLACK_BOT_TOKEN")
	s.Notifications.VAPIDPrivateKey = env("ALCHEMICA_VAPID_PRIVATE_KEY")
	s.Notifications.VAPIDSubject = env("ALCHEMICA_VAPID_SUBJECT")
	if s.Notifications.VAPIDSubject == "" && strings.HasPrefix(g.PublicURL, "https://") {
		s.Notifications.VAPIDSubject = g.PublicURL
	}
	if n.has("allowed_hosts") {
		s.Notifications.AllowedHosts = n.strs("allowed_hosts")
	}
	if n.has("retry_minutes") {
		s.Notifications.RetryMinutes = n.ints("retry_minutes")
	}

	a := &s.Agent
	a.Backend = envOr(agent.str("backend", a.Backend), "ALCHEMICA_AGENT_BACKEND")
	if a.Backend == "claude" { // the name the Python version used for the real agent
		a.Backend = "agent"
	}
	a.Provider = strings.ToLower(envOr(agent.str("provider", a.Provider), "ALCHEMICA_PROVIDER"))
	a.Model = envOr(agent.str("model", a.Model), "ALCHEMICA_MODEL")
	a.BaseURL = strings.TrimRight(envOr(agent.str("base_url", ""), "ALCHEMICA_BASE_URL"), "/")
	a.Effort = agent.str("effort", a.Effort)
	a.MaxTurns = agent.integer("max_turns", a.MaxTurns)
	a.MaxBudgetUSD = agent.num("max_budget_usd", a.MaxBudgetUSD)
	a.FixAttempts = agent.integer("fix_attempts", a.FixAttempts)
	a.AllowWeb = agent.boolean("allow_web", a.AllowWeb)
	a.OSSandbox = agent.boolean("os_sandbox", a.OSSandbox)
	a.ExtraInstructions = agent.str("extra_instructions", "")
	if agent.has("blocked_commands") {
		a.BlockedCommands = agent.strs("blocked_commands")
	}
	a.BlockedCommands = append(a.BlockedCommands, agent.strs("extra_blocked_commands")...)
	for _, pattern := range a.BlockedCommands {
		if _, err := regexp.Compile(pattern); err != nil {
			probs.add("[agent] blocked command %s isn't a valid pattern: %v", strconv.Quote(pattern), err)
		}
	}
	backendFrom, providerFrom := agent.at("backend"), agent.at("provider")
	if env("ALCHEMICA_AGENT_BACKEND") != "" {
		backendFrom = "ALCHEMICA_AGENT_BACKEND"
	}
	if env("ALCHEMICA_PROVIDER") != "" {
		providerFrom = "ALCHEMICA_PROVIDER"
	}
	switch a.Backend {
	case "agent", "dry-run":
	default:
		probs.add(`%s = %q: use "agent" (or "claude", its old name) or "dry-run"`, backendFrom, a.Backend)
	}
	switch a.Provider {
	case "anthropic", "openai", "gemini":
	default:
		probs.add(`%s = %q: use "anthropic", "openai" (also for OpenAI-compatible endpoints) or "gemini"`, providerFrom, a.Provider)
	}

	sb := data.sub("sandbox", "[sandbox]")
	x := &s.Sandbox
	x.Mode = envOr(sb.str("mode", x.Mode), "ALCHEMICA_SANDBOX")
	x.Image = sb.str("image", x.Image)
	x.Docker = sb.str("docker", x.Docker)
	x.Network = sb.str("network", x.Network)
	x.LLMProxyContainer = sb.str("llm_proxy_container", x.LLMProxyContainer)
	x.EgressProxyContainer = sb.str("egress_proxy_container", x.EgressProxyContainer)
	x.Runtime = sb.str("runtime", "")
	x.CPUs = sb.num("cpus", x.CPUs)
	x.Memory = sb.str("memory", x.Memory)
	x.Pids = sb.integer("pids", x.Pids)
	x.TimeoutMinutes = sb.integer("timeout_minutes", x.TimeoutMinutes)
	x.LLMProxyURL = sb.str("llm_proxy_url", x.LLMProxyURL)
	x.EgressProxyURL = sb.str("egress_proxy_url", x.EgressProxyURL)
	if sb.has("egress_allow") {
		x.EgressAllow = sb.strs("egress_allow")
	}
	x.EgressAllow = append(x.EgressAllow, sb.strs("extra_egress_allow")...)
	x.HostHome = envOr(sb.str("host_home", ""), "ALCHEMICA_HOST_HOME")
	x.User = sb.str("user", "")

	b := data.sub("budgets", "[budgets]")
	s.Budgets = Budgets{
		GroupMonthlyUSD: b.num("group_monthly_usd", 0), CompanyMonthlyUSD: b.num("company_monthly_usd", 0),
		PersonMonthlyUSD: b.num("person_monthly_usd", 0), WarnAt: b.num("warn_at", 0.8),
		Companies: map[string]float64{}, People: map[string]float64{},
	}
	companies, people := b.sub("companies", "[budgets.companies]"), b.sub("people", "[budgets.people]")
	s.Budgets.Companies, s.Budgets.People = companies.limits(), people.limits()
	s.AuditRetentionDays = data.sub("audit", "[audit]").integer("retention_days", 365)

	var entries []map[string]any
	for _, t := range data.tables("tasks", "tasks", "") {
		entries = append(entries, t.m)
	}
	declared, err := steps.FromTOML(entries)
	if err != nil {
		errs := []error{err}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			errs = joined.Unwrap()
		}
		for _, e := range errs {
			probs.add("%s", e)
		}
	} else if err := s.Steps.Add(declared...); err != nil {
		probs.add("%v", err)
	} else if err := s.Steps.CheckNeeds(); err != nil {
		probs.add("%v", err)
	}

	if len(*probs) > 0 {
		return nil, refuse(path, *probs)
	}
	return s, nil
}

// refuse names every mistake, so they can all be fixed in one go.
func refuse(path string, probs problems) error {
	where := "alchemica's settings"
	if path != "" {
		where = path
	}
	if len(probs) == 1 {
		return fmt.Errorf("%s: %s", where, probs[0])
	}
	return fmt.Errorf("%s has %d mistakes:\n  • %s", where, len(probs), strings.Join(probs, "\n  • "))
}
