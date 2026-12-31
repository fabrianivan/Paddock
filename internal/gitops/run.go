// Package gitops is alchemica's git plumbing: one cached clone per repo, one worktree per job
// branch, and running commands with their output streamed line by line.
package gitops

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/code-alchemica/alchemica/internal/pystr"
)

// LogFunc receives a command's output, one line at a time.
type LogFunc func(line string)

// Error is a command that failed.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

// Timeout is a command that ran out of time and was stopped.
type Timeout struct {
	Command string
	After   time.Duration
}

func (e *Timeout) Error() string {
	return fmt.Sprintf("`%s` didn't finish within %s, so it was stopped", e.Command, e.After)
}

// Cmd is a command to run: Shell runs through /bin/sh -c (a command line from the config), Args
// runs a program directly.
type Cmd struct {
	Shell string
	Args  []string
}

func (c Cmd) shown() string {
	if c.Args == nil {
		return c.Shell
	}
	var keep []string
	for _, a := range c.Args {
		if !strings.Contains(a, "extraheader") { // the token's header never reaches a message
			keep = append(keep, a)
		}
	}
	return strings.Join(keep, " ")
}

// RunOpts are Run's optional settings.
type RunOpts struct {
	Log     LogFunc
	Env     map[string]string // added to this process's environment
	Check   bool              // a non-zero exit is an *Error
	Timeout time.Duration     // 0: none
	Redact  []string          // secrets to blank out of the output
}

// Run runs a command in dir, streaming its combined output to opts.Log line by line, and returns
// the exit code and the whole output (lines without trailing whitespace, joined by \n). A command
// that is stopped (ctx cancelled, or the timeout passed) takes its whole process group with it.
func Run(ctx context.Context, c Cmd, dir string, opts RunOpts) (int, string, error) {
	var cmd *exec.Cmd
	if c.Args == nil {
		cmd = exec.Command("/bin/sh", "-c", c.Shell)
	} else {
		cmd = exec.Command(c.Args[0], c.Args[1:]...)
	}
	cmd.Dir = dir
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	cmd.Stdin = nil
	ownGroup(cmd)
	pr, pw, err := os.Pipe()
	if err != nil {
		return 0, "", err
	}
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return 0, "", err
	}
	pw.Close() // the child holds its own copy

	var lines []string
	pumped := make(chan error, 1)
	go func() {
		r := bufio.NewReaderSize(pr, 64<<10)
		for {
			raw, err := r.ReadString('\n')
			if raw != "" {
				line := pystr.RStrip(strings.ToValidUTF8(strings.TrimSuffix(raw, "\n"), "�"))
				for _, secret := range opts.Redact {
					if secret != "" {
						line = strings.ReplaceAll(line, secret, "***")
					}
				}
				lines = append(lines, line)
				if opts.Log != nil {
					opts.Log(line)
				}
			}
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				pumped <- err
				return
			}
		}
	}()

	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	var timer <-chan time.Time
	if opts.Timeout > 0 {
		t := time.NewTimer(opts.Timeout)
		defer t.Stop()
		timer = t.C
	}
	// Both the output and the process must end: a command that closes its output early still runs,
	// and one that exits leaves its output open while a child of it holds it.
	var stopped, readErr, waitErr error
	for outputDone, exited := false, false; !(outputDone && exited); {
		select {
		case readErr = <-pumped:
			outputDone, pumped = true, nil
		case waitErr = <-waited:
			exited, waited = true, nil
		case <-ctx.Done():
			stopped = ctx.Err()
		case <-timer:
			stopped = &Timeout{Command: c.shown(), After: opts.Timeout}
		}
		if stopped != nil {
			killGroup(cmd)
			if !outputDone {
				select {
				case <-pumped:
				case <-time.After(5 * time.Second): // something outside the group still holds the output
					pr.Close()
					<-pumped
				}
			}
			if !exited {
				<-waited
			}
			break
		}
	}
	pr.Close()
	if stopped != nil {
		return -1, strings.Join(lines, "\n"), stopped
	}
	code := exitCode(cmd)
	if readErr != nil {
		return code, strings.Join(lines, "\n"), readErr
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return code, strings.Join(lines, "\n"), waitErr
	}
	out := strings.Join(lines, "\n")
	if opts.Check && code != 0 {
		return code, out, &Error{fmt.Sprintf("`%s` failed (%d): %s", c.shown(), code, pystr.Tail(out, 800))}
	}
	return code, out, nil
}
