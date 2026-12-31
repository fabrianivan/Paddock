package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/code-alchemica/alchemica/internal/commands"
	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/store"
)

func runCommand() *cobra.Command {
	var configPath string
	var publish bool
	cmd := &cobra.Command{
		Use:   "run TARGET...",
		Short: `Run one job in this process and print its progress, no server needed ("WEB-123", "api#42", "task api: …")`,
		Args:  cobra.MinimumNArgs(1),
		RunE: runE(func(cmd *cobra.Command, args []string) error {
			s, err := config.Load(configPath)
			if err != nil {
				return err
			}
			c, err := commands.Parse(strings.Join(args, " "), s)
			var ce *commands.Error
			if errors.As(err, &ce) {
				return &exitError{2, ce.Error()}
			} else if err != nil {
				return err
			}
			if c.Action != "build" || c.Spec == nil {
				return &exitError{2, "`run` takes a ticket or a task."}
			}
			c.Spec.AutoPublish = &publish
			st, err := store.Open(s.DBURL())
			if err != nil {
				return err
			}
			defer st.Close()
			m, err := pipeline.New(s, st, nil)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			status, err := follow(ctx, cmd, m, *c.Spec)
			if ctx.Err() != nil && cmd.Context().Err() == nil { // Ctrl-C
				return &exitError{130, "interrupted"}
			}
			if err != nil {
				return err
			}
			if status == store.Failed {
				return &exitError{code: 1}
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&publish, "publish", false, "push and open the PR when done")
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to alchemica.toml")
	return cmd
}

// follow runs one job and prints what it does until it stops (or ctx ends: the job is then stopped,
// ready to be retried).
func follow(ctx context.Context, cmd *cobra.Command, m *pipeline.Manager, spec models.JobSpec) (string, error) {
	out := cmd.OutOrStdout()
	p := paintFor(out)
	defer m.Shutdown()
	job, err := m.Submit(ctx, spec, nil)
	if err != nil {
		return "", err
	}
	sub := m.Subscribe(job.ID)
	defer m.Unsubscribe(sub)
	var last int64
	show := func(ev *store.Event) {
		if ev.ID <= last {
			return
		}
		last = ev.ID
		if line := p.formatEvent(ev.Type, ev.Data); line != "" {
			fmt.Fprintln(out, line)
		}
	}
	sofar, err := m.Store.Events(ctx, job.ID, 0, 5000) // what happened before the subscription
	if err != nil {
		return "", err
	}
	for _, ev := range sofar {
		show(ev)
	}
	done := make(chan struct{})
	go func() { m.Wait(context.Background(), job.ID); close(done) }()
	for running := true; running; {
		select {
		case msg := <-sub.C:
			if msg.Kind == "event" {
				show(msg.Event)
			}
		case <-done:
			running = false
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	for len(sub.C) > 0 {
		if msg := <-sub.C; msg.Kind == "event" {
			show(msg.Event)
		}
	}
	final, err := m.Store.GetJob(context.Background(), job.ID)
	if err != nil || final == nil {
		return store.Failed, err
	}
	if final.Status == store.Awaiting {
		fmt.Fprintln(out, p.style(fmt.Sprintf("\nDone. Worktree: %s\nReview it, then publish with `alchemica serve` + approve %s, or rerun with --publish.", final.Worktree, final.ID), "yellow"))
	}
	return final.Status, nil
}
