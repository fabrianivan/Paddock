package steps

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func names(list []*Step) string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = s.Name
	}
	return strings.Join(out, ",")
}

func TestRegistryOrdersDependenciesAndFiltersScope(t *testing.T) {
	r := NewRegistry()
	lint := &Step{Name: "lint", Kind: KindCmd, Cmd: "npm run lint", OnFail: "fix", Repos: []string{"web-app"}}
	audit := &Step{Name: "audit", Kind: KindCmd, Cmd: "npm audit", OnFail: "warn"}
	changelog := &Step{Name: "changelog", Kind: KindLLM, Message: "Add a CHANGELOG entry for {key}: {title}. {unknown}"}
	e2e := &Step{Name: "e2e", Kind: KindCmd, Cmd: "npm run e2e", Hook: "manual", Workspaces: []string{"Alchemica"}}
	// changelog is added first, but runs after lint
	if err := r.Add(changelog, lint, audit, e2e); err != nil {
		t.Fatal(err)
	}
	lint.Then(changelog)
	lint.Then(changelog) // twice is the same as once
	if len(changelog.Needs) != 1 {
		t.Errorf("needs: %v", changelog.Needs)
	}
	got, err := r.ForHook("after_checks", "alchemica", "code-alchemica/web-app")
	if err != nil || names(got) != "lint,changelog,audit" {
		t.Errorf("web-app: %q %v", names(got), err)
	}
	// lint is only for web-app; changelog still runs elsewhere (its dependency just isn't in this run)
	if got, _ := r.ForHook("after_checks", "alchemica", "code-alchemica/api"); names(got) != "changelog,audit" {
		t.Errorf("api: %q", names(got))
	}
	if got := r.Manual("alchemica", "code-alchemica/api"); names(got) != "e2e" {
		t.Errorf("manual: %q", names(got))
	}
	if got := r.Manual("acme", "acme-logistics/warehouse"); len(got) != 0 {
		t.Errorf("another company's manual steps: %q", names(got))
	}
	if got := changelog.Render(map[string]string{"key": "WEB-1", "title": "Dark mode"}); got != "Add a CHANGELOG entry for WEB-1: Dark mode. {unknown}" {
		t.Error(got)
	}
	d := r.Describe()
	if len(d) != 4 || d[1]["cmd"] != "npm run lint" || d[0]["message"] == nil || d[1]["hook"] != "after_checks" || d[1]["on_fail"] != "fix" {
		t.Errorf("describe: %v", d)
	}
	if r.Get("lint") != lint || r.Get("nope") != nil {
		t.Error("Get")
	}
}

func TestMistakesAreRefused(t *testing.T) {
	r := NewRegistry()
	if err := r.Add(&Step{Name: "x", Kind: KindCmd, Hook: "whenever"}); err == nil {
		t.Error("an unknown hook")
	}
	if err := r.Add(&Step{Name: "x", Kind: KindCmd, OnFail: "shrug"}); err == nil {
		t.Error("an unknown failure policy")
	}
	a, b := &Step{Name: "a", Kind: KindCmd}, &Step{Name: "b", Kind: KindCmd}
	r.Add(a, b)
	a.Then(b)
	b.Then(a)
	if _, err := r.ForHook("after_checks", "w", "o/r"); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("a cycle: %v", err)
	}
	r2 := NewRegistry()
	r2.Add(&Step{Name: "x", Kind: KindCmd, Needs: []string{"ghost"}})
	if err := r2.CheckNeeds(); err == nil {
		t.Error("a missing dependency")
	}
	if _, err := FromTOML([]map[string]any{{"name": "x"}}); err == nil {
		t.Error("a task with neither cmd nor message")
	}
	got, err := FromTOML([]map[string]any{{"name": "x", "cmd": "true", "timeout": int64(60), "needs": []any{"y"}}, {"name": "y", "message": "hi", "hook": "manual"}})
	if err != nil || got[0].Timeout != 60 || got[0].Needs[0] != "y" || got[1].Kind != KindLLM || got[1].Timeout != 1800 {
		t.Errorf("FromTOML: %+v %v", got, err)
	}
}

// A [[tasks]] entry that would quietly run everywhere, never, or without its gate is refused.
func TestFromTOMLRefusesWhatPythonWouldNotRunAsWritten(t *testing.T) {
	for name, entry := range map[string]map[string]any{
		"no name":                {"cmd": "npm run lint"},
		"blank name":             {"name": " ", "cmd": "npm run lint"},
		"workspaces as a string": {"name": "deploy", "cmd": "./deploy.sh", "workspaces": "acme"},
		"needs as a string":      {"name": "notes", "cmd": "true", "needs": "lint"},
		"repos with a number":    {"name": "x", "cmd": "true", "repos": []any{"web-app", int64(3)}},
		"on_fail not text":       {"name": "x", "cmd": "true", "on_fail": false},
		"hook not text":          {"name": "x", "cmd": "true", "hook": int64(1)},
		"cmd a table":            {"name": "x", "cmd": map[string]any{"run": "x"}},
		"cmd an empty list":      {"name": "x", "cmd": []any{}},
		"timeout zero":           {"name": "x", "cmd": "true", "timeout": int64(0)},
		"timeout negative":       {"name": "x", "cmd": "true", "timeout": -5.5},
		"timeout text":           {"name": "x", "cmd": "true", "timeout": "1h"},
		"a lone brace":           {"name": "x", "message": `Write {"v": 1} to v.json`},
		"a positional field":     {"name": "x", "message": "Fix {0}"},
		"!r":                     {"name": "x", "message": "Fix {key!r}"},
		"a number spec":          {"name": "x", "message": "Fix {key:d}"},
		"cmd and message":        {"name": "x", "cmd": "true", "message": "hi"},
		"an empty cmd":           {"name": "x", "cmd": " "},
		"an empty message":       {"name": "x", "message": ""},
		"hook empty":             {"name": "x", "cmd": "true", "hook": ""},
		"on_fail empty":          {"name": "x", "cmd": "true", "on_fail": " "},
	} {
		if _, err := FromTOML([]map[string]any{entry}); err == nil {
			t.Errorf("%s: should be refused", name)
		}
	}
	// two steps with one name: the first (a lint gate, say) would silently disappear
	_, err := FromTOML([]map[string]any{{"name": "lint", "cmd": "npm run lint"}, {"name": "lint", "cmd": "npm audit"}})
	if err == nil || !strings.Contains(err.Error(), `task "lint" is declared twice`) {
		t.Errorf("a name used twice: %v", err)
	}
	// every mistake is reported, not just the first
	_, err = FromTOML([]map[string]any{{"cmd": "x"}, {"name": "y", "cmd": "true", "workspaces": "acme"}})
	if err == nil || len(strings.Split(err.Error(), "\n")) != 2 {
		t.Errorf("both mistakes: %v", err)
	}
	// a fractional timeout is rounded up; a list cmd becomes the command line running exactly it
	got, err := FromTOML([]map[string]any{{"name": "gate", "cmd": []any{"./check release.sh", "--tag", "it's"}, "timeout": 90.2}})
	if err != nil || got[0].Timeout != 91 || got[0].Cmd != `'./check release.sh' --tag 'it'"'"'s'` {
		t.Errorf("list cmd and timeout: %+v %v", got, err)
	}
}

// Agent messages render exactly as Python's str.format rendered them in alchemica's first
// version (testdata/python_format.json, made by testdata/gen_python_format.py): the same text,
// or a refusal where Python would have failed when the step ran.
func TestRenderMatchesPython(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "python_format.json"))
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Ctx   map[string]string `json:"ctx"`
		Cases []struct {
			Msg   string  `json:"msg"`
			Out   *string `json:"out"`
			Error string  `json:"error"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	ok := 0
	for _, c := range data.Cases {
		pieces, err := parseMessage(c.Msg)
		switch {
		case c.Out == nil && err == nil:
			t.Errorf("%q: Python fails (%s), Go renders %q", c.Msg, c.Error, render(pieces, data.Ctx))
		case c.Out != nil && err != nil:
			t.Errorf("%q: Python renders %q, Go refuses it: %v", c.Msg, *c.Out, err)
		case c.Out != nil:
			if got := render(pieces, data.Ctx); got != *c.Out {
				t.Errorf("%q: Go renders %q, Python %q", c.Msg, got, *c.Out)
			} else {
				ok++
			}
		}
	}
	if len(data.Cases) < 4000 || ok < 3000 {
		t.Errorf("only %d of %d cases rendered", ok, len(data.Cases))
	}
	step := &Step{Name: "notes", Kind: KindLLM, Message: `Write {{"version": "{key}"}} and {title:.3}… {nope}`}
	if got := step.Render(map[string]string{"key": "WEB-1", "title": "Dark mode"}); got != `Write {"version": "WEB-1"} and Dar… {nope}` {
		t.Error(got)
	}
}

// Lookups a message never needs are refused rather than imitated.
func TestRenderRefusesPythonOnlyLookups(t *testing.T) {
	for _, msg := range []string{"{key!r}", "{key!a}", "{key.upper}", "{key[0]}", "{title:{key}}", "{key:99999}", "{key:.99999}"} {
		if _, err := parseMessage(msg); err == nil {
			t.Errorf("%q: should be refused", msg)
		}
	}
}

// A misspelt key would leave a step running everywhere, automatically, or without its gate.
func TestFromTOMLRefusesUnknownKeys(t *testing.T) {
	for entry, says := range map[string]string{
		"repo":      "repo (did you mean repos?)",
		"workspace": "workspace (did you mean workspaces?)",
		"hooks":     "hooks (did you mean hook?)",
		"need":      "need (did you mean needs?)",
		"comand":    "comand (did you mean cmd?)",
		"onfail":    "onfail (did you mean on_fail?)",
		"colour":    "colour",
	} {
		_, err := FromTOML([]map[string]any{{"name": "deploy", "cmd": "./deploy.sh", entry: "x"}})
		if err == nil || !strings.Contains(err.Error(), `task "deploy" has a key alchemica doesn't know: `+says) {
			t.Errorf("%s: %v", entry, err)
		}
	}
	// a mistake in a multi-line message stays one line, its text quoted
	_, err := FromTOML([]map[string]any{{"name": "notes", "message": "Write {\n  \"title\": \"...\"\n}"}})
	if err == nil || strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), "literal brace") {
		t.Errorf("a multi-line message: %q", err)
	}
	if _, err := FromTOML([]map[string]any{{"name": "x", "cmd": "true", "timeout": "60"}}); err == nil || !strings.Contains(err.Error(), `not "60"`) {
		t.Errorf("a timeout in quotes: %v", err)
	}
}
