// Package cli is alchemica's command line.
package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/sandbox"
	"github.com/code-alchemica/alchemica/internal/server"
	"github.com/code-alchemica/alchemica/internal/store"
	"github.com/code-alchemica/alchemica/internal/version"
)

// Root builds the `alchemica` command with its subcommands.
func Root() *cobra.Command {
	root := &cobra.Command{
		Use:           "alchemica",
		Short:         "A coding agent with a build system inside: it builds your Jira and GitHub tickets, with your approval",
		Version:       version.Version,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error { // no command: show what there is (exit 2, as before)
			cmd.Help()
			return &exitError{code: 2}
		},
	}
	root.AddCommand(serveCommand(), demoCommand(), runCommand(), companiesCommand(), jiraCommand(), ghCommand(), stepsCommand())
	root.AddCommand(jobCommands()...)
	return root
}

// Main runs the command line and returns the process's exit code: 0 when all went well, 1 when a
// command failed, 2 when the command line itself was wrong (as with the Python version's CLI).
func Main(args []string) int { return run(args, os.Stdout, os.Stderr) }

func run(args []string, stdout, stderr io.Writer) int {
	return runContext(context.Background(), args, stdout, stderr)
}

// runContext is run with a context that, when it ends, stops a long-running command (serve, the
// demo) as Ctrl-C would.
func runContext(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	root := Root()
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return 0
	}
	var coded *exitError
	var failed commandFailed
	switch {
	case errors.As(err, &coded):
		if coded.msg != "" {
			fmt.Fprintln(stderr, "alchemica:", coded.msg)
		}
		return coded.code
	case errors.As(err, &failed):
		fmt.Fprintln(stderr, "alchemica:", err)
		return 1
	default: // a flag, an argument or a command that doesn't exist
		fmt.Fprintf(stderr, "alchemica: %v\nTry '%s --help' for help.\n", err, cmd.CommandPath())
		return 2
	}
}

type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

// commandFailed marks an error from a command's own work (exit 1), as opposed to a mistake in how
// it was called (exit 2).
type commandFailed struct{ err error }

func (e commandFailed) Error() string { return e.err.Error() }
func (e commandFailed) Unwrap() error { return e.err }

// runE wraps a command's work so its failures exit 1.
func runE(fn func(cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := fn(cmd, args)
		var coded *exitError
		if err == nil || errors.As(err, &coded) {
			return err
		}
		return commandFailed{err}
	}
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func randomToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// accessLink is the address `serve` prints: on a network address it carries the access token,
// escaped, so a pinned token with + / = & # works when the link is opened.
func accessLink(s *config.Settings) string {
	shown := s.ServerHost
	if shown == "0.0.0.0" || shown == "::" {
		shown = "127.0.0.1"
	}
	link := "http://" + net.JoinHostPort(shown, strconv.Itoa(s.ServerPort)) + "/"
	if s.ServerToken != "" {
		link += "?token=" + url.QueryEscape(s.ServerToken)
	}
	return link
}

// banner says where alchemica is and what it works with, on standard output as before (a process
// manager that keeps only stdout still records the link).
func banner(w io.Writer, s *config.Settings, link string) {
	fmt.Fprintf(w, "⚗ %s → %s\n", s.Title, link)
	companies := make([]string, len(s.Workspaces))
	for i, ws := range s.Workspaces {
		companies[i] = ws.Name
		if !ws.JiraEnabled() && !ws.GitHubEnabled() {
			companies[i] += " (not connected)"
		}
	}
	fmt.Fprintln(w, "  companies: "+strings.Join(companies, ", "))
	agent := s.Agent.Provider + " · " + s.Agent.Model
	if s.Agent.DryRun() {
		agent = "dry-run (no model calls)"
	}
	fmt.Fprintf(w, "  agent: %s · up to %d job(s) at once\n", agent, s.MaxConcurrentJobs)
	fmt.Fprintf(w, "  data:  %s\n", s.Home)
}

// newHTTPServer bounds how long a connection may take to send a request and how long it may sit
// idle, so connections opened and left (no token needed for that) can't pile up. There's no
// write timeout: live updates stream for as long as a page is open.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

// listen serves sv on s's address until ctx ends (Ctrl-C), then stops: live streams end at once,
// and open requests get 10 s to finish. stop runs as soon as the stopping starts (it lets a second
// Ctrl-C end the process at once).
func listen(ctx context.Context, out io.Writer, s *config.Settings, sv *server.Server, stop func()) error {
	srv := newHTTPServer(net.JoinHostPort(s.ServerHost, strconv.Itoa(s.ServerPort)), sv.Handler())
	srv.RegisterOnShutdown(sv.StopStreams)
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	banner(out, s, accessLink(s))
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	defer stop()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); errors.Is(err, context.DeadlineExceeded) {
		srv.Close() // requests still running when the grace time is up: the stop was asked for
		return nil
	} else {
		return err
	}
}

func serveCommand() *cobra.Command {
	var host, configPath string
	var port int
	var withWorker bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the web app and API (personal mode: and the job runner)",
		Args: func(cmd *cobra.Command, args []string) error {
			return cobra.NoArgs(cmd, args)
		},
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			s, err := config.Load(configPath)
			if err != nil {
				return err
			}
			if host != "" {
				s.ServerHost = host
			}
			if port != 0 {
				s.ServerPort = port
			}
			out := cmd.OutOrStdout()
			if s.Group.Enabled {
				return &exitError{2, "group mode (sign-in for a team) isn't in the Go version yet; it arrives with phase P3 of the port"}
			}
			_ = withWorker // group mode only: personal mode runs its jobs itself
			if err := sandbox.Check(s); err != nil {
				return &exitError{2, err.Error()}
			}
			if !isLoopback(s.ServerHost) && s.ServerToken == "" {
				s.ServerToken = randomToken(24)
				fmt.Fprintln(out, "Binding to a non-loopback address: generated a one-time access token (set ALCHEMICA_SERVER_TOKEN to pin one).")
			}
			st, err := store.Open(s.DBURL())
			if err != nil {
				return err
			}
			defer st.Close()
			m, err := pipeline.New(s, st, nil)
			if err != nil {
				return err
			}
			if err := m.Start(); err != nil { // jobs from before a restart
				return err
			}
			defer m.Shutdown() // after the web server: running jobs stop, ready to be retried
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return listen(ctx, out, s, server.New(s, st, m), stop)
		}),
	}
	cmd.Flags().StringVar(&host, "host", "", "bind address (default 127.0.0.1)")
	cmd.Flags().IntVar(&port, "port", 0, "port (default 21312)")
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to alchemica.toml")
	cmd.Flags().BoolVar(&withWorker, "with-worker", false, "group mode: also run a job worker in this process")
	return cmd
}
