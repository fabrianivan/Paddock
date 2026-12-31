// Package agent is the coding agent that works inside a job's checkout. This phase of the Go port
// has the dry-run agent, which calls no model; the real one (Anthropic, OpenAI, Gemini) arrives in
// phase P2.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Context tells the agent where it works.
type Context struct {
	Org    string // the company's name
	Repo   string
	Branch string
	Base   string
	Key    string // the ticket key, or the job id
}

// Outcome is how a run ended.
type Outcome struct {
	SessionID string
	Result    string
	CostUSD   float64
	Turns     int
	IsError   bool
	Subtype   string // success | error_max_turns | error_max_budget_usd | error_during_execution | no_result | …
}

// Emit records one thing the agent did as a job event (agent.init, agent.text, agent.tool, …).
type Emit func(typ string, data map[string]any)

// Backend runs the agent. Run stops when ctx is cancelled; Interrupt asks a running agent to
// stop at its next step.
type Backend interface {
	Run(ctx context.Context, prompt, cwd string, c Context, emit Emit, resume string) (Outcome, error)
	Interrupt()
}

// ErrNotYet is the real agent, before phase P2 of the Go port.
var ErrNotYet = errors.New(`the coding agent isn't in the Go version of alchemica yet (it arrives with phase P2 of the port): ` +
	`set [agent] backend = "dry-run" to try alchemica without a model`)

type notYet struct{}

func (notYet) Run(context.Context, string, string, Context, Emit, string) (Outcome, error) {
	return Outcome{}, ErrNotYet
}

func (notYet) Interrupt() {}

// New returns the backend the settings ask for.
func New(cfg *config.Agent) Backend {
	if cfg.DryRun() {
		return NewDryRun(400 * time.Millisecond)
	}
	return notYet{}
}

// DryRun pretends to be the agent: it narrates, and appends the prompt it got to
// ALCHEMICA_NOTES.md. For demos and tests.
type DryRun struct {
	Delay time.Duration // between steps

	mu      sync.Mutex
	stopped bool
}

// NewDryRun is a dry-run agent that pauses delay between its steps.
func NewDryRun(delay time.Duration) *DryRun { return &DryRun{Delay: delay} }

// Interrupt implements Backend.
func (d *DryRun) Interrupt() {
	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
}

func (d *DryRun) isStopped() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopped
}

// Run implements Backend.
func (d *DryRun) Run(ctx context.Context, prompt, cwd string, c Context, emit Emit, resume string) (Outcome, error) {
	session := resume
	if session == "" {
		session = "dry-" + strings.ReplaceAll(c.Branch, "/", "-")
	}
	emit("agent.init", map[string]any{"model": "dry-run", "session_id": session})
	steps := []struct {
		typ  string
		data map[string]any
	}{
		{"agent.text", map[string]any{"text": fmt.Sprintf("Dry run: reading the work item and exploring `%s`.", c.Repo)}},
		{"agent.tool", map[string]any{"id": "t1", "name": "TodoWrite", "todos": []any{
			map[string]any{"content": "Understand the ticket", "status": "completed"},
			map[string]any{"content": "Write ALCHEMICA_NOTES.md", "status": "in_progress"},
		}}},
		{"agent.tool", map[string]any{"id": "t2", "name": "Write", "path": "ALCHEMICA_NOTES.md"}},
	}
	for _, s := range steps {
		if d.isStopped() {
			break
		}
		emit(s.typ, s.data)
		select {
		case <-ctx.Done():
			return Outcome{}, ctx.Err()
		case <-time.After(d.Delay):
		}
	}
	notes := filepath.Join(cwd, "ALCHEMICA_NOTES.md")
	f, err := os.OpenFile(notes, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return Outcome{}, err
	}
	_, err = fmt.Fprintf(f, "## %s\n\nDry-run agent received this prompt:\n\n```\n%s\n```\n\n", c.Key, pystr.Head(prompt, 2000))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Outcome{}, err
	}
	emit("agent.tool_result", map[string]any{"id": "t2", "is_error": false, "output": "wrote " + filepath.Base(notes)})
	summary := fmt.Sprintf("Dry run for %s: added ALCHEMICA_NOTES.md. No model was called.", c.Key)
	emit("agent.text", map[string]any{"text": summary})
	emit("agent.result", map[string]any{"subtype": "success", "is_error": false, "cost_usd": 0, "turns": 1, "duration_ms": 0, "result": summary})
	return Outcome{SessionID: session, Result: summary, Turns: 1, Subtype: "success"}, nil
}
