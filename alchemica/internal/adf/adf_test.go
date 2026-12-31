package adf

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/code-alchemica/alchemica/internal/jsonv"
)

// The conftest ticket's description: a paragraph with a strong mark, then a bullet list.
const description = `{"type": "doc", "version": 1, "content": [
	{"type": "paragraph", "content": [{"type": "text", "text": "Users want a "}, {"type": "text", "text": "dark mode", "marks": [{"type": "strong"}]}, {"type": "text", "text": "."}]},
	{"type": "bulletList", "content": [
		{"type": "listItem", "content": [{"type": "paragraph", "content": [{"type": "text", "text": "toggle in the header"}]}]},
		{"type": "listItem", "content": [{"type": "paragraph", "content": [{"type": "text", "text": "remember the choice"}]}]}]}]}`

func decode(t *testing.T, s string) any {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// test_adf_to_text_keeps_structure
func TestToTextKeepsStructure(t *testing.T) {
	if got := ToText(decode(t, description)); got != "Users want a **dark mode**.\n\n- toggle in the header\n- remember the choice" {
		t.Errorf("%q", got)
	}
}

// test_text_to_adf_links_and_paragraphs
func TestFromTextLinksAndParagraphs(t *testing.T) {
	doc := FromText("PR: https://x.test/pull/1\n\nsecond para")
	content := doc["content"].([]any)
	if len(content) != 2 || content[0].(map[string]any)["type"] != "paragraph" || content[1].(map[string]any)["type"] != "paragraph" {
		t.Fatalf("%v", doc)
	}
	var link map[string]any
	for _, n := range content[0].(map[string]any)["content"].([]any) {
		if node := n.(map[string]any); node["marks"] != nil {
			link = node
		}
	}
	href := link["marks"].([]any)[0].(map[string]any)["attrs"].(map[string]any)["href"]
	if href != "https://x.test/pull/1" {
		t.Errorf("href %v", href)
	}
	// a link whose text is its address renders bare
	raw, _ := json.Marshal(doc)
	if got := ToText(decode(t, string(raw))); strings.HasPrefix(got, "PR: [https://x.test/pull/1]") || !strings.HasPrefix(got, "PR: https://x.test/pull/1") {
		t.Errorf("%q", got)
	}
}

// Both directions give what Python gave, on random documents and texts
// (testdata/python_adf.json, made by testdata/gen_python_adf.py).
func TestMatchesPython(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "python_adf.json"))
	if err != nil {
		t.Fatal(err)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber() // as the Jira client decodes: a whole number stays an int, as in Python
	var cases struct {
		ToText []struct {
			ADF  any    `json:"adf"`
			Text string `json:"text"`
		} `json:"to_text"`
		ToADF []struct {
			Text string `json:"text"`
			ADF  any    `json:"adf"`
		} `json:"to_adf"`
	}
	if err := d.Decode(&cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.ToText) < 500 || len(cases.ToADF) < 200 {
		t.Fatalf("only %d and %d cases", len(cases.ToText), len(cases.ToADF))
	}
	for _, c := range cases.ToText {
		if got := ToText(c.ADF); got != c.Text {
			doc, _ := json.Marshal(c.ADF)
			t.Errorf("ToText(%s)\n = %q\nPython %q", doc, got, c.Text)
		}
	}
	for _, c := range cases.ToADF {
		got, _ := json.Marshal(FromText(c.Text))
		want, _ := json.Marshal(c.ADF)
		var g, w any
		json.Unmarshal(got, &g)
		json.Unmarshal(want, &w)
		if !reflect.DeepEqual(g, w) {
			t.Errorf("FromText(%q)\n = %s\nPython %s", c.Text, got, want)
		}
	}
}

func TestNumbersAsPythonPrintedThem(t *testing.T) {
	for literal, want := range map[string]string{
		"1700000000000": "1700000000000", "1.5": "1.5", "1e16": "1e+16", "1E16": "1e+16", "123.0": "123.0",
		"1.5e-07": "1.5e-07", "0.0001": "0.0001", "0.00001": "1e-05", "-0": "0", "-0.0": "-0.0", "12345678901234567890": "12345678901234567890",
		"1e15": "1000000000000000.0", "0.1": "0.1",
	} {
		if got := jsonv.Number(literal); got != want {
			t.Errorf("number(%s) = %s, want %s", literal, got, want)
		}
	}
}

// Text that isn't a document comes back as it is; anything else is empty.
func TestToTextOddInput(t *testing.T) {
	for in, want := range map[any]string{nil: "", "plain": "plain", 5.0: ""} {
		if got := ToText(in); got != want {
			t.Errorf("ToText(%v) = %q", in, got)
		}
	}
	// a heading level that isn't a number doesn't stop the ticket from loading
	if got := ToText(decode(t, `{"type": "doc", "content": [{"type": "heading", "attrs": {"level": "x"}, "content": [{"type": "text", "text": "T"}]}]}`)); got != "## T" {
		t.Errorf("%q", got)
	}
}
