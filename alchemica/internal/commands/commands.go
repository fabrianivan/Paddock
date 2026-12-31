// Package commands is the command language shared by the dashboard's command bar and
// `alchemica do "..."`.
//
// Refs can be prefixed with a company (workspace) id: `acme:WEB-12`, `acme:api#42`,
// `task acme:api: …`. Without a prefix, alchemica works out the company (Jira project keys,
// GitHub org, repo rules).
package commands

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Help lists the commands.
const Help = `build WEB-123                      build a Jira ticket (company + repo are worked out for you)
build acme:WEB-123                 …from a specific company's Jira
build WEB-123 in web-app           …in a specific repo
build WEB-123 on develop           …from a different base branch
build WEB-123: use the new API     …with extra instructions for the agent
build api#42 · build acme/api#42   build a GitHub issue
task api: add a /health endpoint   ad-hoc task in a repo (task acme:api: … for another company)
approve 3f2a                       push and open the PR for a job waiting on you
msg 3f2a also add a unit test      send the agent a follow-up in that job
run e2e on 3f2a                    run one of your custom steps in that job
cancel 3f2a  ·  retry 3f2a         stop or retry a job
jobs · steps · companies           list jobs, custom steps, companies
add --publish to skip the approval step, or --review to force it`

// Error is a command that can't be understood.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

// Command is what a line of text asks for.
type Command struct {
	Action string // build | cancel | approve | retry | message | step | jobs | steps | companies | help
	Spec   *models.JobSpec
	Job    string // a job id (or its prefix)
	Text   string // help: the help; message: what to tell the agent; step: the step's name
}

// The patterns of the Python version, with Python's Unicode \w, \d and \s (RE2's are ASCII-only).
const (
	w     = `[` + pystr.WordChars + `]`
	wDot  = `[` + pystr.WordChars + `.-]`
	space = `[` + pystr.SpaceChars + `]`
	jobID = `[0-9a-f]{3,8}`
	repo  = wDot + `+(?:/` + wDot + `+)?`
	ws    = `[a-zA-Z][` + pystr.WordChars + `-]*`
)

func full(flags, pattern string) *regexp.Regexp {
	return regexp.MustCompile(`(?` + flags + `)^(?:` + pattern + `)$`)
}

var (
	jobAction = full("i", `(cancel|stop|approve|ship|publish|retry|rerun)`+space+`+(`+jobID+`)`)
	message   = full("is", `(?:msg|message|tell|say|reply)`+space+`+(`+jobID+`)`+space+`*:?`+space+`+(.+)`)
	stepOn    = full("i", `(?:run|step)`+space+`+(`+wDot+`+)`+space+`+(?:on|in|for)`+space+`+(`+jobID+`)`)
	stepIn    = full("i", `step`+space+`+(`+jobID+`)`+space+`+(`+wDot+`+)`)
	task      = full("is", `task`+space+`+(?:in`+space+`+)?(?:(?P<ws>`+ws+`):)?(?P<repo>`+repo+`)`+space+`*:`+space+`*(?P<instr>.+)`)
	build     = full("is", `(?:(?:build|work`+space+`+on|implement|do|fix|kerjain)`+space+`+)?(?:(?P<ws>`+ws+`):)?`+
		`(?P<ref>[`+pystr.WordChars+`./-]+#`+pystr.Digit+`+|[A-Za-z][A-Za-z0-9_]+-`+pystr.Digit+`+)`+
		`(?:`+space+`+in`+space+`+(?P<repo>`+repo+`))?(?:`+space+`+(?:on|from)`+space+`+(?P<base>[`+pystr.WordChars+`./-]+))?`+
		`(?:`+space+`*(?:--|:)`+space+`*(?P<instr>.+))?`)
)

// takeFlag removes every `--flag` that starts the text or follows whitespace and ends at a
// non-word character (Python's `(^|\s)--flag\b`), leaving a space in its place. It reports
// whether there was one.
func takeFlag(t, flag string) (string, bool) {
	var b strings.Builder
	found := false
	for i := 0; i < len(t); {
		start, end := -1, -1
		r, size := utf8.DecodeRuneInString(t[i:])
		switch {
		case i == 0 && strings.HasPrefix(t, flag):
			start, end = 0, len(flag)
		case pystr.IsSpace(r) && strings.HasPrefix(t[i+size:], flag):
			start, end = i, i+size+len(flag)
		}
		if start >= 0 {
			next, _ := utf8.DecodeRuneInString(t[end:])
			if end == len(t) || !pystr.IsWord(next) {
				b.WriteString(" ")
				found = true
				i = end
				continue
			}
		}
		b.WriteString(t[i : i+size])
		i += size
	}
	return b.String(), found
}

func workspace(prefix string, s *config.Settings) (*string, error) {
	if prefix == "" {
		return nil, nil
	}
	found := s.FindWorkspace(prefix)
	if found == nil {
		ids := make([]string, len(s.Workspaces))
		for i, w := range s.Workspaces {
			ids[i] = w.ID
		}
		return nil, &Error{"Unknown company " + pystr.Repr(prefix) + ". Known: " + strings.Join(ids, ", ")}
	}
	return &found.ID, nil
}

func group(re *regexp.Regexp, m []string, name string) string { return m[re.SubexpIndex(name)] }

func opt(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Parse reads one command.
func Parse(text string, s *config.Settings) (*Command, error) {
	t := pystr.Strip(text)
	if !strings.Contains(text, "\n") {
		t = strings.Join(pystr.Fields(text), " ")
	}
	if t == "" {
		return nil, &Error{Help}
	}
	var auto *bool
	if rest, ok := takeFlag(t, "--publish"); ok {
		auto, t = new(true), pystr.Strip(rest)
	}
	if rest, ok := takeFlag(t, "--review"); ok {
		auto, t = new(false), pystr.Strip(rest)
	}

	switch pystr.Lower(t) {
	case "help", "?", "h":
		return &Command{Action: "help", Text: Help}, nil
	case "jobs", "ls", "list", "status":
		return &Command{Action: "jobs"}, nil
	case "steps", "tasks":
		return &Command{Action: "steps"}, nil
	case "companies", "workspaces", "sites":
		return &Command{Action: "companies"}, nil
	}

	if m := jobAction.FindStringSubmatch(t); m != nil {
		action := map[string]string{"stop": "cancel", "ship": "approve", "publish": "approve", "rerun": "retry"}[strings.ToLower(m[1])]
		if action == "" {
			action = strings.ToLower(m[1])
		}
		return &Command{Action: action, Job: m[2]}, nil
	}
	if m := message.FindStringSubmatch(t); m != nil {
		return &Command{Action: "message", Job: m[1], Text: pystr.Strip(m[2])}, nil
	}
	if m := stepOn.FindStringSubmatch(t); m != nil {
		return &Command{Action: "step", Job: m[2], Text: m[1]}, nil
	}
	if m := stepIn.FindStringSubmatch(t); m != nil {
		return &Command{Action: "step", Job: m[1], Text: m[2]}, nil
	}
	if m := task.FindStringSubmatch(t); m != nil {
		wsID, err := workspace(group(task, m, "ws"), s)
		if err != nil {
			return nil, err
		}
		spec := &models.JobSpec{Source: models.SourceAdhoc, Workspace: wsID, Repo: opt(group(task, m, "repo")),
			Instructions: pystr.Strip(group(task, m, "instr")), AutoPublish: auto}
		return &Command{Action: "build", Spec: spec}, nil
	}
	if m := build.FindStringSubmatch(t); m != nil {
		ref := group(build, m, "ref")
		source := models.SourceJira
		if strings.Contains(ref, "#") {
			source = models.SourceGitHub
		} else {
			ref = pystr.Upper(ref)
		}
		wsID, err := workspace(group(build, m, "ws"), s)
		if err != nil {
			return nil, err
		}
		spec := &models.JobSpec{Source: source, Ref: ref, Workspace: wsID, Repo: opt(group(build, m, "repo")),
			BaseBranch: opt(group(build, m, "base")), Instructions: pystr.Strip(group(build, m, "instr")), AutoPublish: auto}
		return &Command{Action: "build", Spec: spec}, nil
	}
	return nil, &Error{"Didn't understand " + pystr.Repr(pystr.Strip(text)) + ".\n\n" + Help}
}
