// Package steps holds the custom steps that plug into a job's pipeline: shell commands and
// agent prompts that run at fixed points (hooks), in dependency order.
//
// Declare them in alchemica.toml:
//
//	[[tasks]]
//	name = "lint"
//	cmd = "npm run lint"
//	hook = "after_checks"
//	on_fail = "fix"
//
// Hooks (where in the job a step runs):
//
//	after_workspace  after the checkout and setup command are ready
//	after_agent      right after the agent's first pass, before tests
//	after_checks     after tests pass (the usual place for lint, audits, docs)
//	before_publish   after you approve, before the push
//	after_publish    after the PR exists (notify, deploy a preview, …)
//	manual           only when you run it from the dashboard or `alchemica step`
//
// Commands run in the job's checkout with job details in the environment (ALCHEMICA_KEY,
// ALCHEMICA_TITLE, ALCHEMICA_REPO, ALCHEMICA_BRANCH, ALCHEMICA_BASE, ALCHEMICA_WORKSPACE,
// ALCHEMICA_JOB, ALCHEMICA_PR_URL). Agent messages are formatted with the same fields as {key},
// {title}, {repo}, … and run in the agent's session.
package steps

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Hooks and failure policies a step may use.
var (
	Hooks  = []string{"after_workspace", "after_agent", "after_checks", "before_publish", "after_publish", "manual"}
	OnFail = []string{"fail", "warn", "fix"}
)

// Kinds of step.
const (
	KindCmd = "cmd"
	KindLLM = "llm"
)

// Step is one custom step.
type Step struct {
	Name        string
	Kind        string // "cmd" or "llm"
	Hook        string
	Needs       []string
	Workspaces  []string // empty = every workspace
	Repos       []string // "web-app" or "owner/web-app"; empty = every repo
	OnFail      string   // fail the job | warn and continue | hand the failure to the agent, then retry
	Timeout     int      // seconds
	Description string
	Cmd         string // Kind == "cmd"
	Message     string // Kind == "llm"
}

// Validate fills the defaults and checks the step: its name, hook, failure policy, timeout and,
// for an agent step, the message's {fields}.
func (s *Step) Validate() error {
	if s.Hook == "" {
		s.Hook = "after_checks"
	}
	if s.OnFail == "" {
		s.OnFail = "fail"
	}
	if s.Timeout == 0 {
		s.Timeout = 1800
	}
	switch {
	case strings.TrimSpace(s.Name) == "":
		return fmt.Errorf("every task needs a name")
	case !slices.Contains(Hooks, s.Hook):
		return fmt.Errorf("task %q: hook must be one of %v", s.Name, Hooks)
	case !slices.Contains(OnFail, s.OnFail):
		return fmt.Errorf("task %q: on_fail must be one of %v", s.Name, OnFail)
	case s.Timeout < 0:
		return fmt.Errorf("task %q: timeout must be a number of seconds above 0", s.Name)
	}
	if s.Kind == KindLLM {
		if _, err := parseMessage(s.Message); err != nil {
			return fmt.Errorf("task %q: message: %v (write {{ and }} for a literal brace)", s.Name, err)
		}
	}
	return nil
}

// Then makes next run after s, and only if s succeeded. It returns next, so calls chain:
// lint.Then(changelog).Then(notify).
func (s *Step) Then(next *Step) *Step {
	if !slices.Contains(next.Needs, s.Name) {
		next.Needs = append(next.Needs, s.Name)
	}
	return next
}

// Applies reports whether the step runs for this workspace and repo.
func (s *Step) Applies(workspace, repo string) bool {
	if len(s.Workspaces) > 0 && !containsFold(s.Workspaces, workspace) {
		return false
	}
	if len(s.Repos) == 0 {
		return true
	}
	name := repo[strings.LastIndex(repo, "/")+1:]
	for _, r := range s.Repos {
		if pystr.EqualLower(r, repo) || pystr.EqualLower(r, name) {
			return true
		}
	}
	return false
}

// Render fills {key}, {title}, … in an agent message (see format.go); unknown fields stay as
// written. A message Validate refused comes back unchanged.
func (s *Step) Render(ctx map[string]string) string {
	pieces, err := parseMessage(s.Message)
	if err != nil {
		return s.Message
	}
	return render(pieces, ctx)
}

// Describe is the step as the API shows it.
func (s *Step) Describe() map[string]any {
	d := map[string]any{
		"name": s.Name, "kind": s.Kind, "hook": s.Hook, "needs": orEmpty(s.Needs), "on_fail": s.OnFail,
		"workspaces": orEmpty(s.Workspaces), "repos": orEmpty(s.Repos), "description": s.Description,
	}
	if s.Kind == KindCmd {
		d["cmd"] = s.Cmd
	} else {
		d["message"] = s.Message
	}
	return d
}

// Registry holds the steps of one alchemica, in the order they were added.
type Registry struct {
	order []string
	steps map[string]*Step
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{steps: map[string]*Step{}} }

// Add registers steps; a step with a name already present replaces it.
func (r *Registry) Add(steps ...*Step) error {
	for _, s := range steps {
		if err := s.Validate(); err != nil {
			return err
		}
		if _, ok := r.steps[s.Name]; !ok {
			r.order = append(r.order, s.Name)
		}
		r.steps[s.Name] = s
	}
	return nil
}

// Get returns the step with that name, or nil.
func (r *Registry) Get(name string) *Step { return r.steps[name] }

// All returns every step, in the order added.
func (r *Registry) All() []*Step {
	out := make([]*Step, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.steps[n])
	}
	return out
}

// ForHook returns the steps for this hook, workspace and repo, ordered so dependencies come first.
func (r *Registry) ForHook(hook, workspace, repo string) ([]*Step, error) {
	var chosen []*Step
	for _, s := range r.All() {
		if s.Hook == hook && s.Applies(workspace, repo) {
			chosen = append(chosen, s)
		}
	}
	return toposort(chosen)
}

// Manual returns the steps people run by hand for this workspace and repo.
func (r *Registry) Manual(workspace, repo string) []*Step {
	var out []*Step
	for _, s := range r.All() {
		if s.Hook == "manual" && s.Applies(workspace, repo) {
			out = append(out, s)
		}
	}
	return out
}

// Describe lists every step as the API shows it.
func (r *Registry) Describe() []map[string]any {
	out := make([]map[string]any, 0, len(r.order))
	for _, s := range r.All() {
		out = append(out, s.Describe())
	}
	return out
}

// CheckNeeds reports a step that needs a step nobody defined.
func (r *Registry) CheckNeeds() error {
	for _, s := range r.All() {
		var unknown []string
		for _, d := range s.Needs {
			if r.steps[d] == nil {
				unknown = append(unknown, d)
			}
		}
		if len(unknown) > 0 {
			return fmt.Errorf("task %q needs unknown task(s): %v", s.Name, unknown)
		}
	}
	return nil
}

func toposort(steps []*Step) ([]*Step, error) {
	byName := map[string]*Step{}
	for _, s := range steps {
		byName[s.Name] = s
	}
	state := map[string]int{}
	var out []*Step
	var visit func(s *Step) error
	visit = func(s *Step) error {
		switch state[s.Name] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("task dependency cycle at %q", s.Name)
		}
		state[s.Name] = 1
		for _, dep := range s.Needs {
			if d, ok := byName[dep]; ok {
				if err := visit(d); err != nil {
					return err
				}
			}
		}
		state[s.Name] = 2
		out = append(out, s)
		return nil
	}
	for _, s := range steps {
		if err := visit(s); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FromTOML builds steps from the [[tasks]] tables of alchemica.toml. Mistakes are refused, all of
// them in one error (one per line): a step that would silently run everywhere, never, or without
// its gate is worse than a config that doesn't load.
func FromTOML(entries []map[string]any) ([]*Step, error) {
	var out []*Step
	var errs []error
	seen := map[string]bool{}
	for i, e := range entries {
		r := entry{e: e, label: fmt.Sprintf("[[tasks]] #%d", i+1)}
		if name, ok := e["name"].(string); ok && strings.TrimSpace(name) != "" {
			r.label = fmt.Sprintf("task %q", name)
		}
		for _, k := range slices.Sorted(maps.Keys(e)) { // a misspelt key would leave a step unscoped or ungated
			if !slices.Contains(taskKeys, k) {
				r.fail("has a key alchemica doesn't know: %s%s", k, suggest(k))
			}
		}
		s := &Step{
			Name: r.text("name"), Hook: r.choice("hook"), OnFail: r.choice("on_fail"), Description: r.text("description"),
			Needs: r.list("needs"), Workspaces: r.list("workspaces"), Repos: r.list("repos"), Timeout: r.seconds("timeout"),
		}
		_, hasCmd := e["cmd"]
		_, hasMessage := e["message"]
		switch {
		case hasCmd && hasMessage:
			r.fail("has both `cmd` and `message`: a step either runs a command or asks the agent")
		case hasCmd:
			if s.Kind, s.Cmd = KindCmd, r.command("cmd"); strings.TrimSpace(s.Cmd) == "" && len(r.errs) == 0 {
				r.fail("has an empty `cmd`")
			}
		case hasMessage:
			if s.Kind, s.Message = KindLLM, r.text("message"); strings.TrimSpace(s.Message) == "" && len(r.errs) == 0 {
				r.fail("has an empty `message`")
			}
		default:
			r.fail("needs either `cmd` or `message`")
		}
		if strings.TrimSpace(s.Name) == "" {
			r.fail(`needs a name, like name = "lint"`)
		} else if seen[s.Name] {
			r.fail("is declared twice")
		}
		seen[s.Name] = true
		if len(r.errs) > 0 {
			errs = append(errs, r.errs...)
			continue
		}
		if err := s.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, s)
	}
	return out, errors.Join(errs...)
}

// taskKeys are the keys a [[tasks]] table may have.
var taskKeys = []string{"name", "cmd", "message", "hook", "needs", "workspaces", "repos", "on_fail", "timeout", "description"}

// suggest names the key that was likely meant, as " (did you mean …?)", or "".
func suggest(key string) string {
	aliases := map[string]string{"repo": "repos", "workspace": "workspaces", "need": "needs", "depends_on": "needs", "after": "needs",
		"hooks": "hook", "when": "hook", "command": "cmd", "run": "cmd", "prompt": "message", "desc": "description", "onfail": "on_fail",
		"on-fail": "on_fail", "on_failure": "on_fail", "timeout_seconds": "timeout"}
	best, bestDist := aliases[strings.ToLower(key)], 3
	if best == "" { // a near miss of a key, or of a name some other tool uses for it ("comand")
		candidates := slices.Concat(taskKeys, slices.Sorted(maps.Keys(aliases)))
		for _, k := range candidates {
			if d := distance(strings.ToLower(key), k); d < bestDist {
				best, bestDist = k, d
			}
		}
		if target, ok := aliases[best]; ok {
			best = target
		}
	}
	if best == "" {
		return ""
	}
	return " (did you mean " + best + "?)"
}

// distance is the edit distance between two short strings.
func distance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// show writes a value as it looks in TOML, on one line, for messages.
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

// entry reads one [[tasks]] table, noting values of the wrong type.
type entry struct {
	e     map[string]any
	label string
	errs  []error
}

func (r *entry) fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("%s %s", r.label, fmt.Sprintf(format, args...)))
}

func (r *entry) text(key string) string {
	switch v := r.e[key].(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		r.fail("%s should be text in quotes, not %s", key, show(v))
		return ""
	}
}

// choice reads hook or on_fail: left out means the default, but written as "" it's a mistake, as
// it was for the Python version.
func (r *entry) choice(key string) string {
	v := r.text(key)
	if s, ok := r.e[key].(string); ok && strings.TrimSpace(s) == "" {
		r.fail("%s is empty: leave it out for the default, or choose one", key)
	}
	return v
}

func (r *entry) list(key string) []string {
	v, ok := r.e[key]
	if !ok {
		return nil
	}
	list, isList := v.([]any)
	out := make([]string, 0, len(list))
	for _, x := range list {
		s, isStr := x.(string)
		if !isStr {
			isList = false
			break
		}
		out = append(out, s)
	}
	if !isList {
		if s, isStr := v.(string); isStr {
			r.fail("%s should be a list, like [%q]", key, s)
		} else {
			r.fail("%s should be a list of text in quotes, not %s", key, show(v))
		}
		return nil
	}
	return out
}

// seconds reads a timeout: a whole number of seconds, or a fraction (rounded up).
func (r *entry) seconds(key string) int {
	switch v := r.e[key].(type) {
	case nil:
		return 0
	case int64:
		if v > 0 {
			return int(min(v, math.MaxInt32))
		}
	case float64:
		if v > 0 && v <= math.MaxInt32 {
			return int(math.Ceil(v))
		}
	}
	r.fail("%s should be a number of seconds above 0, not %s", key, show(r.e[key]))
	return 0
}

// command reads cmd: a shell command line, or a list of arguments (as the Python version also
// took it), which becomes the command line that runs exactly those arguments.
func (r *entry) command(key string) string {
	switch v := r.e[key].(type) {
	case string:
		return v
	case []any:
		args := make([]string, 0, len(v))
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				r.fail("%s should be a command line or a list of arguments in quotes, not %s", key, show(v))
				return ""
			}
			args = append(args, shellQuote(s))
		}
		if len(args) == 0 {
			r.fail("%s is an empty list", key)
		}
		return strings.Join(args, " ")
	default:
		r.fail("%s should be a command line in quotes, not %s", key, show(v))
		return ""
	}
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func containsFold(list []string, v string) bool {
	for _, x := range list {
		if pystr.EqualLower(x, v) {
			return true
		}
	}
	return false
}
