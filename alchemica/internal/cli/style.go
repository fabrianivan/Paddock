package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/code-alchemica/alchemica/internal/jsonv"
)

// paint colors text for a terminal; elsewhere (a pipe, a file, NO_COLOR) the text stays plain.
type paint bool

// paintFor colors what goes to w only if w is a terminal.
func paintFor(w io.Writer) paint {
	f, ok := w.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

var colors = map[string]string{
	"red": "31", "green": "32", "yellow": "33", "blue": "34", "magenta": "35", "cyan": "36", "white": "37", "bright_black": "90",
	"bold": "1", "dim": "2",
}

// style wraps text in the ANSI codes for the given colors and weights.
func (p paint) style(text string, how ...string) string {
	if !p || len(how) == 0 {
		return text
	}
	codes := make([]string, len(how))
	for i, h := range how {
		codes[i] = colors[h]
	}
	return "\x1b[" + strings.Join(codes, ";") + "m" + text + "\x1b[0m"
}

// pad is s padded to width characters (as Python's {s:<width} did).
func pad(s string, width int) string { return fmt.Sprintf("%-*s", width, s) }

var statusColors = map[string]string{
	"running": "blue", "publishing": "blue", "queued": "white", "awaiting_approval": "yellow",
	"done": "green", "failed": "red", "cancelled": "bright_black",
}

func (p paint) status(s string) string {
	color, ok := statusColors[s]
	if !ok {
		color = "white"
	}
	return p.style(pad(s, 17), color)
}

func text(d map[string]any, key string) string {
	if v, ok := d[key]; ok && v != nil {
		return jsonv.Str(v)
	}
	return ""
}

// number reads a JSON number (0 for anything else).
func number(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	}
	return 0
}

// formatEvent is a job event as one or more lines for a terminal, or "" for events not shown.
func (p paint) formatEvent(typ string, d map[string]any) string {
	switch typ {
	case "stage":
		icon := map[string]string{"start": "▸", "done": "✓", "fail": "✗", "skip": "–"}[text(d, "status")]
		color := map[string]string{"done": "green", "fail": "red"}[text(d, "status")]
		if color == "" {
			color = "cyan"
		}
		line := icon + " " + text(d, "stage")
		if detail := text(d, "detail"); detail != "" {
			line += " — " + detail
		}
		return p.style(line, color, "bold")
	case "log":
		return p.style("  ["+text(d, "stream")+"] "+text(d, "line"), "dim")
	case "agent.text":
		return text(d, "text")
	case "agent.tool":
		if text(d, "name") == "TodoWrite" {
			marks := map[string]string{"completed": "●", "in_progress": "◐"}
			var lines []string
			for _, raw := range jsonv.List(d["todos"]) {
				todo := jsonv.Obj(raw)
				mark, ok := marks[text(todo, "status")]
				if !ok {
					mark = "○"
				}
				lines = append(lines, p.style("  "+mark+" "+text(todo, "content"), "magenta"))
			}
			return strings.Join(lines, "\n")
		}
		arg := ""
		for _, k := range []string{"command", "path", "pattern", "description", "input"} {
			if arg = text(d, k); arg != "" {
				break
			}
		}
		first, _, _ := strings.Cut(arg, "\n")
		return p.style("  ⚙ "+text(d, "name"), "magenta") + " " + first
	case "agent.tool_result":
		if jsonv.Truthy(d["is_error"]) {
			return p.style("    ✗ tool error", "red")
		}
		return ""
	case "agent.denied":
		return p.style("  ⛔ blocked "+text(d, "tool")+": "+text(d, "reason"), "yellow")
	case "agent.result":
		turns := "0"
		if v, ok := d["turns"]; ok {
			turns = jsonv.Str(v)
		}
		return p.style(fmt.Sprintf("■ agent %s · %s turns · $%.2f", text(d, "subtype"), turns, number(d["cost_usd"])), "bold")
	case "checks":
		passed := jsonv.Truthy(d["passed"])
		mark, color := "✗", "red"
		if passed {
			mark, color = "✓", "green"
		}
		return p.style(mark+" checks `"+text(d, "command")+"` exit "+text(d, "exit_code"), color)
	case "diff":
		return text(d, "stat")
	case "pr":
		return p.style("⇪ pull request: "+text(d, "url"), "green", "bold")
	case "error":
		return p.style("✗ "+text(d, "message"), "red")
	case "status":
		return p.style("status → "+text(d, "status"), "dim")
	case "ticket":
		line := p.style(text(d, "key")+": "+text(d, "title"), "bold")
		if url := text(d, "url"); url != "" {
			line += "  " + url
		}
		return line
	case "user.message":
		return p.style("you: "+text(d, "text"), "cyan")
	}
	return ""
}
