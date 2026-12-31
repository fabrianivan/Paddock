package contract

import (
	"encoding/json"
	"strings"
	"testing"
)

func parse(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDiff(t *testing.T) {
	want := parse(t, `{"id": "a", "n": 1, "tags": ["x"], "owner": {"name": "A", "email": null},
		"items": [{"key": "K-1", "job": null}, {"key": "K-2", "job": {"id": "j"}, "extra": true}],
		"by_company": {"alchemica": {"jira": {"name": "A"}}, "acme": {"jira": null}}}`)
	opts := Options{Dicts: []string{"by_company"}}

	same := parse(t, `{"id": "b", "n": 2.5, "tags": ["y", "z"], "owner": {"name": "B", "email": "b@x"},
		"items": [{"key": "K-9", "job": {"id": "q"}}], "by_company": {"zeta": {"jira": null}}}`)
	if d := Diff(want, same, opts); len(d) != 0 {
		t.Errorf("the same shape should have no differences: %v", d)
	}

	other := parse(t, `{"id": 7, "tags": [], "owner": null, "items": [{"key": "K-9", "job": "j", "new": 1}],
		"by_company": {"zeta": {"jira": 5}}, "surprise": 1}`)
	got := strings.Join(Diff(want, other, opts), "\n")
	for _, expected := range []string{
		"id: number, but the Python version sends a string",
		"n: missing",
		"owner: null, but the Python version sends an object",
		"items[].job: string, but the Python version sends an object",
		"items[].new: not in the Python version",
		"by_company.*.jira: number, but the Python version sends an object",
		"surprise: not in the Python version",
	} {
		if !strings.Contains(got, expected) {
			t.Errorf("missing difference %q in:\n%s", expected, got)
		}
	}
	if strings.Contains(got, "tags") {
		t.Errorf("an empty list is a valid list:\n%s", got)
	}
	if strings.Contains(got, "items[].extra") {
		t.Errorf("a field only some fixture items have is optional:\n%s", got)
	}

	// a pending path may be null or missing; anything else there is checked, and the entry goes
	// stale once nothing comes out null
	pending := Options{Dicts: opts.Dicts, Pending: []string{"owner", "items[].job", "id", "by_company.*.jira"}, Extra: []string{"surprise"}}
	got = strings.Join(Diff(want, other, pending), "\n")
	for _, hidden := range []string{"owner:", "surprise"} {
		if strings.Contains(got, hidden) {
			t.Errorf("%s should be left out:\n%s", hidden, got)
		}
	}
	for _, shown := range []string{
		"items[].job: string, but the Python version sends an object", // filled in, wrongly: still checked
		"id: number, but the Python version sends a string",
		"by_company.*.jira: number, but the Python version sends an object",
		"items[].job: listed as pending, but it's filled in now",
	} {
		if !strings.Contains(got, shown) {
			t.Errorf("missing %q in:\n%s", shown, got)
		}
	}
	if d := Diff(want, same, Options{Dicts: opts.Dicts, Pending: []string{"owner"}}); len(d) != 1 || !strings.Contains(d[0], "remove it from Pending") {
		t.Errorf("a pending path that's filled in correctly should be reported as stale: %v", d)
	}
	missing := parse(t, `{"id": "b", "n": 2, "tags": [], "items": [], "by_company": {}}`)
	if d := Diff(want, missing, Options{Dicts: opts.Dicts, Pending: []string{"owner"}}); len(d) != 0 {
		t.Errorf("a pending field left out: %v", d)
	}
}

// Kinds of element (an event's type, a step's kind) each keep their own required fields.
func TestVariants(t *testing.T) {
	want := parse(t, `[{"type": "stage", "data": {"name": "x", "status": "running"}},
		{"type": "log", "data": {"text": "hello"}}, {"type": "user.approve", "data": {}}]`)
	opts := Options{Variants: map[string]string{"[]": "type"}}
	ok := parse(t, `[{"type": "log", "data": {"text": "x"}}, {"type": "stage", "data": {"name": "y", "status": "done"}}]`)
	if d := Diff(want, ok, opts); len(d) != 0 {
		t.Errorf("matching kinds: %v", d)
	}
	bad := parse(t, `[{"type": "stage", "data": {}}, {"type": "log", "data": {"text": 5}}, {"type": "stagez", "data": {}}]`)
	got := strings.Join(Diff(want, bad, opts), "\n")
	for _, expected := range []string{
		"[].data.name: missing", "[].data.status: missing",
		"[].data.text: number, but the Python version sends a string",
		`[]: type "stagez" isn't a kind the Python version's fixture has`,
	} {
		if !strings.Contains(got, expected) {
			t.Errorf("missing %q in:\n%s", expected, got)
		}
	}
	// without Variants the same list passes, which is why they exist
	if d := Diff(want, parse(t, `[{"type": "stage", "data": {}}]`), Options{}); len(d) != 0 {
		t.Errorf("merged shapes: %v", d)
	}
}

func TestEmptyFixtures(t *testing.T) {
	if d := Diff(nil, map[string]any{"anything": 1}, Options{}); len(d) != 1 {
		t.Errorf("a nil fixture vouches for nothing: %v", d)
	}
	if _, err := Fixture("does/not/exist"); err == nil {
		t.Error("a missing fixture")
	}
}

func TestFixturesLoad(t *testing.T) {
	for _, name := range []string{"personal/config", "personal/job_events", "group/gina/admin_summary", "group/alice/job_done"} {
		if v, err := Fixture(name); err != nil || v == nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Pending goes stale once the path is filled in anywhere, even if other occurrences are still
// null; a path that never comes up isn't "filled in".
func TestPendingGoesStaleWhenFilledAnywhere(t *testing.T) {
	want := parse(t, `{"workspaces": {"a": {"jira": {"name": "A"}}, "b": {"jira": null}}}`)
	opts := Options{Dicts: []string{"workspaces"}, Pending: []string{"workspaces.*.jira"}}
	partly := parse(t, `{"workspaces": {"a": {"jira": {"name": "A"}}, "b": {"jira": null}}}`)
	if d := Diff(want, partly, opts); len(d) != 1 || !strings.Contains(d[0], "remove it from Pending") {
		t.Errorf("filled in for one company: %v", d)
	}
	none := parse(t, `{"workspaces": {}}`)
	if d := Diff(want, none, opts); len(d) != 0 {
		t.Errorf("never reached: %v", d)
	}
	wrong := parse(t, `{"workspaces": {"a": {"jira": "A"}}}`)
	if d := strings.Join(Diff(want, wrong, opts), "\n"); !strings.Contains(d, "workspaces.*.jira: string, but the Python version sends an object") {
		t.Errorf("filled in wrongly: %v", d)
	}
}

// A kind whose samples leave something open (an empty list) is completed from the other kinds.
func TestVariantsBackfill(t *testing.T) {
	want := parse(t, `[{"kind": "cmd", "needs": []}, {"kind": "llm", "needs": ["lint"]}]`)
	opts := Options{Variants: map[string]string{"[]": "kind"}}
	got := parse(t, `[{"kind": "cmd", "needs": [{"name": "lint"}]}]`)
	if d := strings.Join(Diff(want, got, opts), "\n"); !strings.Contains(d, "[].needs[]: object, but the Python version sends a string") {
		t.Errorf("a cmd step's needs: %q", d)
	}
	// a Variants entry that matches no list is reported, not silently ignored
	if d := strings.Join(Diff(want, got, Options{Variants: map[string]string{"steps[]": "kind"}}), "\n"); !strings.Contains(d, "steps[]: listed in Variants, but the fixture has no list there") {
		t.Errorf("an unused Variants entry: %v", d)
	}
}

// Kinds can be told apart by several fields, nested ones too: a step event's fields depend on its
// kind and on whether it starts or ends. A kind the fixture has no samples of falls back to the
// samples that share its leading fields.
func TestNestedVariants(t *testing.T) {
	want := parse(t, `[
		{"type": "step", "data": {"kind": "cmd", "status": "start", "detail": "npm test"}},
		{"type": "step", "data": {"kind": "cmd", "status": "done", "exit_code": 0, "tail": ""}},
		{"type": "step", "data": {"kind": "llm", "status": "done", "detail": "success"}},
		{"type": "stage", "data": {"stage": "agent", "status": "start", "detail": ""}},
		{"type": "stage", "data": {"stage": "agent", "status": "done", "detail": "success"}}]`)
	opts := Options{Variants: map[string]string{"[]": "type, data.kind, data.status"}}
	ok := parse(t, `[{"type": "step", "data": {"kind": "cmd", "status": "done", "exit_code": 2, "tail": "x"}},
		{"type": "step", "data": {"kind": "llm", "status": "done", "detail": "x"}},
		{"type": "stage", "data": {"stage": "checks", "status": "skip", "detail": "none"}},
		{"type": "step", "data": {"kind": "cmd", "status": "warn", "exit_code": 3, "tail": ""}}]`)
	if d := Diff(want, ok, opts); len(d) != 0 {
		t.Errorf("matching kinds (a stage that skips and a warning step fall back): %v", d)
	}
	bad := parse(t, `[{"type": "step", "data": {"kind": "cmd", "status": "done", "detail": "x"}},
		{"type": "step", "data": {"kind": "llm", "status": "done", "exit_code": 1}}, {"type": "nope", "data": {}}, {"data": {}}]`)
	got := strings.Join(Diff(want, bad, opts), "\n")
	for _, expected := range []string{
		"[].data.exit_code: missing", "[].data.tail: missing", "[].data.detail: missing",
		`[]: type "nope" isn't a kind the Python version's fixture has (it has stage, step)`,
		`[]: type "" isn't a kind`,
	} {
		if !strings.Contains(got, expected) {
			t.Errorf("missing %q in:\n%s", expected, got)
		}
	}
	// with the type alone, a done step without its exit code would pass
	if d := Diff(want, bad.([]any)[:1], Options{Variants: map[string]string{"[]": "type"}}); len(d) != 0 {
		t.Errorf("type only: %v", d)
	}
}
