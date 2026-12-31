package cli

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/code-alchemica/alchemica/internal/agent"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/demo"
	"github.com/code-alchemica/alchemica/internal/pipeline"
	"github.com/code-alchemica/alchemica/internal/server"
	"github.com/code-alchemica/alchemica/internal/store"
)

func demoCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "demo",
		Short: "Try alchemica with made-up companies: no real Jira, GitHub or model",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { cmd.Help(); return &exitError{code: 2} },
	}
	var port int
	var dir string
	personal := &cobra.Command{
		Use:   "personal",
		Short: "The dashboard in personal mode: three companies, their Jira and GitHub faked, the dry-run agent",
		Long: "The dashboard in personal mode, for trying it out: three made-up companies (one whose Jira and GitHub are down), " +
			"their Jira and GitHub answered by alchemica itself, git remotes in a folder, and the dry-run agent. Nothing here talks " +
			"to a real Jira, GitHub or model, and nothing reads your own settings. Its data is reset on every start.",
		Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			root := dir
			if root == "" {
				root = filepath.Join(os.TempDir(), "alchemica-demo-personal")
			}
			remotes, err := demo.Prepare(root)
			if err != nil {
				return err
			}
			s, err := demo.Settings(filepath.Join(root, "home"), remotes)
			if err != nil {
				return err
			}
			s.ServerHost, s.ServerPort = "127.0.0.1", port
			st, err := store.Open(s.DBPath())
			if err != nil {
				return err
			}
			defer st.Close()
			m, err := pipeline.New(s, st, conn.NewFactory(s, nil, demo.Transports()))
			if err != nil {
				return err
			}
			m.NewBackend = func() agent.Backend { return agent.NewDryRun(600 * time.Millisecond) }
			if err := m.Start(); err != nil {
				return err
			}
			defer m.Shutdown()
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, "alchemica demo: made-up companies, faked Jira and GitHub, the dry-run agent (data in "+root+", reset on every start)")
			return listen(ctx, out, s, server.New(s, st, m), stop)
		}),
	}
	personal.Flags().IntVar(&port, "port", demo.Port, "port")
	personal.Flags().StringVar(&dir, "dir", "", "where the demo keeps its data (default: a folder in the system's temporary folder)")
	cmd.AddCommand(personal)
	return cmd
}
