// Package adf converts between the Atlassian Document Format (Jira Cloud's rich text) and plain,
// Markdown-ish text.
package adf

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"

	"github.com/code-alchemica/alchemica/internal/jsonv"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

// ToText renders an ADF document (decoded JSON) as text. Jira Server and the v2 API send text
// already, which comes back as it is; nil is "".
func ToText(node any) string {
	switch n := node.(type) {
	case nil:
		return ""
	case string:
		return n
	case map[string]any:
		return pystr.Strip(block(n, 0))
	}
	return "" // not a document: nothing to show
}

// inlineTypes are the nodes a block made only of them renders as one line.
var inlineTypes = map[string]bool{"text": true, "hardBreak": true, "mention": true, "emoji": true, "inlineCard": true, "status": true, "date": true}

func obj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func attrs(n map[string]any) map[string]any { return obj(n["attrs"]) }

func str(v any) string { return jsonv.Str(v) }

func get(m map[string]any, key, def string) string {
	v, ok := m[key]
	if !ok {
		return def
	}
	return str(v)
}

func inline(nodes []any) string {
	var out strings.Builder
	for _, raw := range nodes {
		n := obj(raw)
		if n == nil {
			continue
		}
		switch t, _ := n["type"].(string); t {
		case "text":
			text := get(n, "text", "")
			for _, m := range list(n["marks"]) {
				mark := obj(m)
				switch mark["type"] {
				case "code":
					text = "`" + text + "`"
				case "strong":
					text = "**" + text + "**"
				case "em":
					text = "_" + text + "_"
				case "link":
					if href := get(attrs(mark), "href", ""); href != "" && href != text {
						text = "[" + text + "](" + href + ")"
					}
				}
			}
			out.WriteString(text)
		case "hardBreak":
			out.WriteString("\n")
		case "mention":
			if text := truthy(attrs(n)["text"]); text != "" {
				out.WriteString(text)
			} else {
				out.WriteString("@someone")
			}
		case "emoji":
			a := attrs(n)
			if text := truthy(a["text"]); text != "" {
				out.WriteString(text)
			} else {
				out.WriteString(get(a, "shortName", ""))
			}
		case "inlineCard", "blockCard":
			out.WriteString(get(attrs(n), "url", ""))
		case "status":
			out.WriteString("[" + get(attrs(n), "text", "") + "]")
		case "date":
			out.WriteString(get(attrs(n), "timestamp", ""))
		default:
			if content, ok := n["content"]; ok {
				out.WriteString(inline(list(content)))
			}
		}
	}
	return out.String()
}

// truthy is a value Python's `or` would keep, as text ("" for None, "", 0, false).
func truthy(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if !x {
			return ""
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && f == 0 {
			return ""
		}
	case float64:
		if x == 0 {
			return ""
		}
	}
	return str(v)
}

func indent(depth int) string { return strings.Repeat("  ", depth) }

func blocks(content []any, depth int) []string {
	out := make([]string, 0, len(content))
	for _, c := range content {
		if m := obj(c); m != nil {
			out = append(out, block(m, depth))
		}
	}
	return out
}

func block(node map[string]any, depth int) string {
	t, _ := node["type"].(string)
	content := list(node["content"])
	switch t {
	case "doc":
		var parts []string
		for _, s := range blocks(content, depth) {
			if pystr.Strip(s) != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n\n")
	case "paragraph":
		return inline(content)
	case "heading":
		level := 2
		if v, ok := attrs(node)["level"]; ok {
			level = whole(v)
		}
		return strings.Repeat("#", max(level, 0)) + " " + inline(content)
	case "bulletList", "orderedList":
		lines := make([]string, 0, len(content))
		for i, item := range content {
			marker := "-"
			if t == "orderedList" {
				marker = strconv.Itoa(i+1) + "."
			}
			body := strings.Join(blocks(list(obj(item)["content"]), depth+1), "\n")
			body = strings.ReplaceAll(body, "\n", "\n"+indent(depth+1))
			lines = append(lines, indent(depth)+marker+" "+body)
		}
		return strings.Join(lines, "\n")
	case "taskList":
		lines := make([]string, 0, len(content))
		for _, raw := range content {
			item := obj(raw)
			box := " "
			if attrs(item)["state"] == "DONE" {
				box = "x"
			}
			lines = append(lines, indent(depth)+"- ["+box+"] "+inline(list(item["content"])))
		}
		return strings.Join(lines, "\n")
	case "codeBlock":
		return "```" + truthy(attrs(node)["language"]) + "\n" + inline(content) + "\n```"
	case "blockquote":
		inner := strings.Join(blocks(content, depth), "\n\n")
		lines := pystr.SplitLines(inner)
		for i, line := range lines {
			lines[i] = "> " + line
		}
		return strings.Join(lines, "\n")
	case "panel":
		kind := pystr.Upper(get(attrs(node), "panelType", "info"))
		return "[" + kind + "] " + strings.Join(blocks(content, depth), "\n\n")
	case "rule":
		return "---"
	case "table":
		var rows []string
		for i, raw := range content {
			var cells []string
			for _, cell := range list(obj(raw)["content"]) {
				text := strings.Join(blocks(list(obj(cell)["content"]), depth), " ")
				cells = append(cells, strings.ReplaceAll(text, "\n", " "))
			}
			rows = append(rows, "| "+strings.Join(cells, " | ")+" |")
			if i == 0 {
				rows = append(rows, "|"+strings.Repeat("---|", len(cells)))
			}
		}
		return strings.Join(rows, "\n")
	case "mediaSingle", "mediaGroup", "media":
		return "[attachment]"
	case "expand", "nestedExpand":
		title := get(attrs(node), "title", "")
		inner := strings.Join(blocks(content, depth), "\n\n")
		if title != "" {
			return title + "\n" + inner
		}
		return inner
	}
	if len(content) > 0 {
		allInline := true
		for _, c := range content {
			ct, _ := obj(c)["type"].(string)
			allInline = allInline && inlineTypes[ct]
		}
		if allInline {
			return inline(content)
		}
		return strings.Join(blocks(content, depth), "\n\n")
	}
	return inline([]any{node})
}

// whole reads a heading level. Python needed an int there (anything else stopped the whole
// ticket from loading); a level that isn't one counts as the default, 2.
func whole(v any) int {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(min(n, 6))
		}
	case float64:
		if x == math.Trunc(x) && !math.IsInf(x, 0) {
			return int(min(x, 6))
		}
	case bool: // a bool is an int in Python
		if x {
			return 1
		}
		return 0
	}
	return 2
}

// FromText turns plain text into an ADF document: one paragraph per blank-line-separated block,
// line breaks kept, and bare http(s) URLs made links.
func FromText(text string) map[string]any {
	paragraphs := []any{}
	for _, blk := range strings.Split(pystr.Strip(text), "\n\n") {
		nodes := []map[string]any{}
		for li, line := range strings.Split(blk, "\n") {
			if li > 0 {
				nodes = append(nodes, map[string]any{"type": "hardBreak"})
			}
			for wi, word := range strings.Split(line, " ") {
				piece := word
				if wi > 0 {
					piece = " " + word
				}
				switch {
				case strings.HasPrefix(word, "http://") || strings.HasPrefix(word, "https://"):
					if wi > 0 {
						nodes = append(nodes, map[string]any{"type": "text", "text": " "})
					}
					nodes = append(nodes, map[string]any{"type": "text", "text": word,
						"marks": []any{map[string]any{"type": "link", "attrs": map[string]any{"href": word}}}})
				case piece != "":
					if last := len(nodes) - 1; last >= 0 && nodes[last]["type"] == "text" && nodes[last]["marks"] == nil {
						nodes[last]["text"] = nodes[last]["text"].(string) + piece
					} else {
						nodes = append(nodes, map[string]any{"type": "text", "text": piece})
					}
				}
			}
		}
		content := make([]any, len(nodes))
		for i, n := range nodes {
			content[i] = n
		}
		if len(content) == 0 {
			content = []any{map[string]any{"type": "text", "text": " "}}
		}
		paragraphs = append(paragraphs, map[string]any{"type": "paragraph", "content": content})
	}
	return map[string]any{"type": "doc", "version": 1, "content": paragraphs}
}
