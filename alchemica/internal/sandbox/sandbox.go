// Package sandbox is where a job's untrusted work runs: the agent, setup and test commands, and
// custom steps. Local runs them on this machine, in the job's worktree (personal mode). The
// Docker sandbox (one locked-down container per job, required in group mode) arrives with phase
// P5 of the Go port; until then a [sandbox] mode other than "local" is refused rather than
// quietly running jobs unsandboxed.
package sandbox

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/code-alchemica/alchemica/internal/agent"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/gitops"
	"github.com/code-alchemica/alchemica/internal/store"
)

// Sandbox runs a job's work.
type Sandbox interface {
	IsolatedCheckout() bool // each job gets its own clone, not a worktree of a shared one
	Metered() bool          // cost comes from metered model calls, not from the agent's own report
	Open(ctx context.Context, job *store.Job, owner *store.User) error
	Exec(ctx context.Context, job *store.Job, command string, log gitops.LogFunc, env map[string]string, timeout time.Duration) (int, string, error)
	Agent(ctx context.Context, job *store.Job, prompt string, c agent.Context, emit agent.Emit, resume string) (agent.Outcome, error)
	Interrupt(job *store.Job)
	Close(ctx context.Context, job *store.Job) error
	Sweep(ctx context.Context, live func(jobID string) bool) ([]string, error)
}

// Check refuses a sandbox this build doesn't have.
func Check(s *config.Settings) error {
	switch s.Sandbox.Mode {
	case "local":
		return nil
	case "docker":
		return fmt.Errorf(`[sandbox] mode = "docker": the Docker sandbox isn't in the Go version of alchemica yet (it arrives with phase P5 of the port), ` +
			`and jobs won't run unsandboxed instead: use the Python version for now, or mode = "local" on your own machine`)
	}
	return fmt.Errorf(`[sandbox] mode = %q: use "local" (on your own machine) or "docker"`, s.Sandbox.Mode)
}

// New returns the sandbox the settings ask for.
func New(s *config.Settings, newBackend func() agent.Backend) (Sandbox, error) {
	if err := Check(s); err != nil {
		return nil, err
	}
	return NewLocal(newBackend), nil
}

// Local runs in the job's worktree on this machine.
type Local struct {
	newBackend func() agent.Backend

	mu       sync.Mutex
	backends map[string]agent.Backend
}

// NewLocal runs agents made by newBackend.
func NewLocal(newBackend func() agent.Backend) *Local {
	return &Local{newBackend: newBackend, backends: map[string]agent.Backend{}}
}

// IsolatedCheckout implements Sandbox.
func (*Local) IsolatedCheckout() bool { return false }

// Metered implements Sandbox.
func (*Local) Metered() bool { return false }

// Open implements Sandbox.
func (*Local) Open(context.Context, *store.Job, *store.User) error { return nil }

// Exec implements Sandbox: the command runs through the shell in the job's worktree.
func (*Local) Exec(ctx context.Context, job *store.Job, command string, log gitops.LogFunc, env map[string]string, timeout time.Duration) (int, string, error) {
	return gitops.Run(ctx, gitops.Cmd{Shell: command}, job.Worktree, gitops.RunOpts{Log: log, Env: env, Timeout: timeout})
}

// Agent implements Sandbox.
func (l *Local) Agent(ctx context.Context, job *store.Job, prompt string, c agent.Context, emit agent.Emit, resume string) (agent.Outcome, error) {
	backend := l.newBackend()
	l.mu.Lock()
	l.backends[job.ID] = backend
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.backends, job.ID)
		l.mu.Unlock()
	}()
	return backend.Run(ctx, prompt, job.Worktree, c, emit, resume)
}

// Interrupt implements Sandbox.
func (l *Local) Interrupt(job *store.Job) {
	l.mu.Lock()
	backend := l.backends[job.ID]
	l.mu.Unlock()
	if backend != nil {
		backend.Interrupt()
	}
}

// Close implements Sandbox.
func (*Local) Close(context.Context, *store.Job) error { return nil }

// Sweep implements Sandbox.
func (*Local) Sweep(context.Context, func(string) bool) ([]string, error) { return nil, nil }
