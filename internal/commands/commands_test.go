package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/models"
)

func settings() *config.Settings {
	s := config.New()
	a, b := config.NewWorkspace("alchemica"), config.NewWorkspace("acme")
	a.Org, b.Org = "code-alchemica", "acme-logistics"
	s.Workspaces = []*config.Workspace{a, b}
	return s
}

func str(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

// test_parse_build
func TestParseBuild(t *testing.T) {
	s := settings()
	for _, c := range []struct {
		text, source string
		ws, ref      any
		repo, base   any
		instr        string
		auto         any
	}{
		{"build WEB-123", "jira", nil, "WEB-123", nil, nil, "", nil},
		{"WEB-123", "jira", nil, "WEB-123", nil, nil, "", nil},
		{"kerjain web-123 in web-app", "jira", nil, "WEB-123", "web-app", nil, "", nil},
		{"build acme:OPS-7", "jira", "acme", "OPS-7", nil, nil, "", nil},
		{"build Acme:ops-7 in warehouse", "jira", "acme", "OPS-7", "warehouse", nil, "", nil},
		{"build WEB-9 in acme/other on develop: use the v2 API", "jira", nil, "WEB-9", "acme/other", "develop", "use the v2 API", nil},
		{"build api#42 --publish", "github", nil, "api#42", nil, nil, "", true},
		{"work on code-alchemica/api#7 --review", "github", nil, "code-alchemica/api#7", nil, nil, "", false},
		{"build acme:warehouse#3", "github", "acme", "warehouse#3", nil, nil, "", nil},
	} {
		cmd, err := Parse(c.text, s)
		if err != nil || cmd.Action != "build" || cmd.Spec == nil {
			t.Fatalf("%q: %v %v", c.text, cmd, err)
		}
		sp := cmd.Spec
		var auto any
		if sp.AutoPublish != nil {
			auto = *sp.AutoPublish
		}
		got := []any{sp.Source, str(sp.Workspace), sp.Ref, str(sp.Repo), str(sp.BaseBranch), sp.Instructions, auto}
		want := []any{c.source, c.ws, c.ref, c.repo, c.base, c.instr, c.auto}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, want %v", c.text, got, want)
		}
	}
}

// test_parse_task_and_job_actions
func TestParseTaskAndJobActions(t *testing.T) {
	s := settings()
	must := func(text string) *Command {
		t.Helper()
		cmd, err := Parse(text, s)
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		return cmd
	}
	cmd := must("task api: add a /health endpoint\nreturning 200")
	if cmd.Spec.Source != models.SourceAdhoc || *cmd.Spec.Repo != "api" || cmd.Spec.Workspace != nil || !strings.Contains(cmd.Spec.Instructions, "returning 200") {
		t.Errorf("%+v", cmd.Spec)
	}
	cmd = must("task acme:warehouse: add pallet scanning")
	if *cmd.Spec.Workspace != "acme" || *cmd.Spec.Repo != "warehouse" || cmd.Spec.Instructions != "add pallet scanning" {
		t.Errorf("%+v", cmd.Spec)
	}
	if c := must("run e2e on 3f2a"); c.Action != "step" || c.Text != "e2e" || c.Job != "3f2a" {
		t.Errorf("%+v", c)
	}
	if c := must("step 3f2a lint"); c.Text != "lint" {
		t.Errorf("%+v", c)
	}
	if must("companies").Action != "companies" {
		t.Error("companies")
	}
	if _, err := Parse("build globex:WEB-1", s); err == nil || !strings.Contains(err.Error(), "Unknown company") {
		t.Errorf("%v", err)
	}
	if must("approve 3f2a").Action != "approve" || must("ship 3f2a91bc").Action != "approve" || must("stop abc").Action != "cancel" {
		t.Error("job actions")
	}
	if m := must("msg 3f2a also add a unit test"); m.Action != "message" || m.Job != "3f2a" || m.Text != "also add a unit test" {
		t.Errorf("%+v", m)
	}
	if must("help").Action != "help" {
		t.Error("help")
	}
	var cerr *Error
	if _, err := Parse("make me a sandwich", s); !errors.As(err, &cerr) {
		t.Errorf("%v", err)
	}
}

// Every command line the Python version was given parses the same (testdata/python_commands.json,
// made by testdata/gen_python_commands.py).
func TestMatchesPython(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "python_commands.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Text   string          `json:"text"`
		Action string          `json:"action"`
		Job    *string         `json:"job"`
		Say    string          `json:"say"`
		Spec   *models.JobSpec `json:"spec"`
		Error  *string         `json:"error"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 2000 {
		t.Fatalf("only %d cases", len(cases))
	}
	s := settings()
	for _, c := range cases {
		cmd, err := Parse(c.Text, s)
		if c.Error != nil {
			got := "(parsed)"
			if err != nil {
				got = strings.ReplaceAll(err.Error(), Help, "{HELP}")
			}
			if got != *c.Error {
				t.Errorf("%q: %q\nPython: %q", c.Text, got, *c.Error)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v (Python parsed it as %s)", c.Text, err, c.Action)
			continue
		}
		job := ""
		if c.Job != nil {
			job = *c.Job
		}
		say := c.Say
		if c.Action == "help" {
			say = Help
		}
		if cmd.Action != c.Action || cmd.Job != job || cmd.Text != say || !reflect.DeepEqual(cmd.Spec, c.Spec) {
			g, _ := json.Marshal(cmd.Spec)
			w, _ := json.Marshal(c.Spec)
			t.Errorf("%q: %s %q %q %s\nPython: %s %q %q %s", c.Text, cmd.Action, cmd.Job, cmd.Text, g, c.Action, job, say, w)
		}
	}
}
