package models

import (
	"encoding/json"
	"strings"
	"testing"
)

// Lists are [] when empty, as the Python version's to_dict() always sent them.
func TestWorkItemListsAreNeverNull(t *testing.T) {
	raw, err := json.Marshal(WorkItem{Source: SourceGitHub, Key: "o/r#1", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"labels":[]`, `"components":[]`, `"comments":[]`, `"repo_hint":null`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %s in %s", want, raw)
		}
	}
	item := WorkItem{Labels: []string{"repo:web"}, Comments: []Comment{{Author: "a", Body: "b"}}}
	raw, _ = json.Marshal(&item)
	if !strings.Contains(string(raw), `"labels":["repo:web"]`) || !strings.Contains(string(raw), `"comments":[{"author":"a","body":"b","created":""}]`) {
		t.Errorf("filled lists: %s", raw)
	}
	// a struct that embeds WorkItem keeps its own fields (the work lists add "repo")
	withRepo := struct {
		WorkItem
		Repo string `json:"repo"`
	}{WorkItem: item, Repo: "o/web"}
	raw, _ = json.Marshal(withRepo)
	if !strings.Contains(string(raw), `"repo":"o/web"`) || !strings.Contains(string(raw), `"components":[]`) {
		t.Errorf("embedded: %s", raw)
	}
	// and in maps and interfaces too
	raw, _ = json.Marshal(map[string]any{"item": WorkItem{}})
	if !strings.Contains(string(raw), `"labels":[]`) {
		t.Errorf("in a map: %s", raw)
	}
}

func TestSlugify(t *testing.T) {
	for in, want := range map[string]string{"Fix the Login page!": "fix-the-login-page", "": "work", "---": "work", "Ünïcode": "n-code"} {
		if got := Slugify(in, 40); got != want {
			t.Errorf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Slugify("a very long title that keeps going", 12); got != "a-very-long" {
		t.Errorf("cut: %q", got)
	}
}

// test_units' GH_ISSUE_RE.fullmatch cases, with Python's Unicode \w and \d.
func TestParseGitHubIssue(t *testing.T) {
	for ref, want := range map[string][3]string{
		"code-alchemica/api#42": {"code-alchemica/api", "42", "ok"},
		"a.b/c-d_e#007":         {"a.b/c-d_e", "7", "ok"},
		"acme/wärehouse#3":      {"acme/wärehouse", "3", "ok"},
		"o/r#١٢":                {"o/r", "12", "ok"},
		"o/r#0":                 {"o/r", "0", "ok"},
		".hidden/r#1":           {"", "", ""}, // \b: the first character must be a word character
		"o/r#":                  {"", "", ""},
		"o#1":                   {"", "", ""},
		"o/r/x#1":               {"", "", ""},
		"o/r#1 ":                {"", "", ""},
		"o/r#1x":                {"", "", ""},
		"o/r#²":                 {"", "", ""}, // a superscript isn't a decimal digit
	} {
		repo, n, ok := ParseGitHubIssue(ref)
		if repo != want[0] || n != want[1] || ok != (want[2] == "ok") {
			t.Errorf("%q: %q %q %v", ref, repo, n, ok)
		}
	}
}
