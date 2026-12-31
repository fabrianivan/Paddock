package cli

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/conn"
	"github.com/code-alchemica/alchemica/internal/jsonv"
	"github.com/code-alchemica/alchemica/internal/models"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

// scope is every company, or the one --workspace names.
func scope(s *config.Settings, workspace string) ([]*config.Workspace, error) {
	if workspace == "" {
		return s.Workspaces, nil
	}
	ws := s.FindWorkspace(workspace)
	if ws == nil {
		ids := make([]string, len(s.Workspaces))
		for i, w := range s.Workspaces {
			ids[i] = w.ID
		}
		return nil, &exitError{2, fmt.Sprintf("unknown company %s. Known: %s", pystr.Repr(workspace), strings.Join(ids, ", "))}
	}
	return []*config.Workspace{ws}, nil
}

// Columns are as wide as the Python version's looked: it padded text after styling it, so the
// style's codes took 8 of each bolded column's characters.

// tag names the company at the start of a line, when there's more than one.
func (p paint) tag(ws *config.Workspace, multi bool) string {
	if !multi {
		return ""
	}
	return p.style(pad(ws.ID, 10), "cyan") + " "
}

func companiesCommand() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use: "companies", Short: "List the companies (workspaces) alchemica knows about", Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			s, err := config.Load(configPath)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			p := paintFor(out)
			for _, ws := range s.Workspaces {
				jira, gh := p.style("jira –", "dim"), p.style("github –", "dim")
				if ws.JiraEnabled() {
					jira = p.style("jira ✓", "green")
				}
				if ws.GitHubEnabled() {
					gh = p.style("github ✓", "green")
				}
				org := ws.Org
				if org == "" {
					org = "-"
				}
				fmt.Fprintf(out, "%s %s %s  %s  org=%s  %s\n", p.style(pad(ws.ID, 14), "bold"), pad(ws.Name, 26), jira, gh, org, ws.JiraBaseURL)
			}
			return nil
		}),
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to alchemica.toml")
	return cmd
}

func jiraCommand() *cobra.Command {
	var configPath, jql, workspace string
	cmd := &cobra.Command{
		Use: "jira", Short: "Your open Jira tickets across every company, and where the agent would build them", Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			s, err := config.Load(configPath)
			if err != nil {
				return err
			}
			all, err := scope(s, workspace)
			if err != nil {
				return err
			}
			var targets []*config.Workspace
			for _, ws := range all {
				if ws.JiraEnabled() {
					targets = append(targets, ws)
				}
			}
			if len(targets) == 0 {
				return &exitError{1, "no company has Jira configured (JIRA_BASE_URL + JIRA_API_TOKEN[_<ID>])."}
			}
			c := conn.New(s, "", nil, conn.Transports{})
			results, errs := make([][]models.WorkItem, len(targets)), make([]error, len(targets))
			var wg sync.WaitGroup
			for i, ws := range targets {
				wg.Add(1)
				go func() {
					defer wg.Done()
					results[i], errs[i] = c.Jira[ws.ID].Search(cmd.Context(), jql, 50)
				}()
			}
			wg.Wait()
			out := cmd.OutOrStdout()
			p := paintFor(out)
			for i, ws := range targets {
				if errs[i] != nil {
					fmt.Fprintln(out, p.style(ws.Name+": "+errs[i].Error(), "red"))
					continue
				}
				for _, item := range results[i] {
					repo := ws.ResolveRepo(&item)
					if repo == "" {
						repo = p.style("no repo", "yellow")
					}
					fmt.Fprintf(out, "%s%s %s %s → %s\n", p.tag(ws, len(s.Workspaces) > 1), p.style(pad(item.Key, 12), "bold"), pad(item.Status, 14),
						pad(pystr.Head(item.Title, 64), 64), repo)
				}
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&jql, "jql", "", "a JQL query (default: each company's own)")
	cmd.Flags().StringVarP(&workspace, "workspace", "w", "", "only this company (workspace id)")
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to alchemica.toml")
	return cmd
}

func ghCommand() *cobra.Command {
	gh := &cobra.Command{Use: "gh", Short: "Your GitHub work in the org", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { cmd.Help(); return &exitError{code: 2} }}
	for _, what := range []struct{ name, short string }{
		{"issues", "Open issues assigned to you, across companies"},
		{"prs", "Your open pull requests with CI status, across companies"},
		{"reviews", "Pull requests waiting for your review, across companies"},
	} {
		var configPath, workspace string
		cmd := &cobra.Command{Use: what.name, Short: what.short, Args: cobra.NoArgs,
			RunE: runE(func(cmd *cobra.Command, _ []string) error { return listGitHub(cmd, configPath, what.name, workspace) })}
		cmd.Flags().StringVarP(&workspace, "workspace", "w", "", "only this company (workspace id)")
		cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to alchemica.toml")
		gh.AddCommand(cmd)
	}
	return gh
}

func listGitHub(cmd *cobra.Command, configPath, what, workspace string) error {
	s, err := config.Load(configPath)
	if err != nil {
		return err
	}
	all, err := scope(s, workspace)
	if err != nil {
		return err
	}
	var targets []*config.Workspace
	for _, ws := range all {
		if ws.GitHubEnabled() {
			targets = append(targets, ws)
		}
	}
	if len(targets) == 0 {
		return &exitError{1, "no company has GitHub configured (GITHUB_TOKEN[_<ID>])."}
	}
	c := conn.New(s, "", nil, conn.Transports{})
	issues, prs, errs := make([][]models.WorkItem, len(targets)), make([][]map[string]any, len(targets)), make([]error, len(targets))
	var wg sync.WaitGroup
	for i, ws := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gh, ctx := c.GitHub[ws.ID], context.Context(cmd.Context())
			switch what {
			case "issues":
				issues[i], errs[i] = gh.AssignedIssues(ctx)
			case "prs":
				prs[i], errs[i] = gh.MyPRs(ctx, true)
			default:
				prs[i], errs[i] = gh.ReviewRequests(ctx)
			}
		}()
	}
	wg.Wait()
	out := cmd.OutOrStdout()
	p := paintFor(out)
	seen := map[string]bool{}
	for i, ws := range targets {
		if errs[i] != nil {
			fmt.Fprintln(out, p.style(ws.Name+": "+errs[i].Error(), "red"))
			continue
		}
		tag := p.tag(ws, len(s.Workspaces) > 1)
		for _, item := range issues[i] {
			if seen[item.URL] {
				continue
			}
			seen[item.URL] = true
			fmt.Fprintf(out, "%s%s %s\n", tag, p.style(pad(item.Key, 32), "bold"), pystr.Head(item.Title, 80))
		}
		for _, pr := range prs[i] {
			u := jsonv.Str(pr["url"])
			if seen[u] {
				continue
			}
			seen[u] = true
			mark := " "
			switch jsonv.Text(jsonv.Obj(pr["checks"])["state"], "") {
			case "success":
				mark = p.style("✓", "green")
			case "failure":
				mark = p.style("✗", "red")
			case "pending":
				mark = p.style("●", "yellow")
			}
			draft := ""
			if jsonv.Truthy(pr["draft"]) {
				draft = p.style(" draft", "dim")
			}
			fmt.Fprintf(out, "%s%s %s %s%s  %s\n", tag, mark, p.style(pad(jsonv.Str(pr["repo"])+"#"+jsonv.Str(pr["number"]), 32), "bold"),
				pystr.Head(jsonv.Text(pr["title"], ""), 64), draft, u)
		}
	}
	return nil
}

func stepsCommand() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use: "steps", Short: "List your custom steps (from [[tasks]] in alchemica.toml)", Args: cobra.NoArgs,
		RunE: runE(func(cmd *cobra.Command, _ []string) error {
			s, err := config.Load(configPath)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			p := paintFor(out)
			all := s.Steps.All()
			if len(all) == 0 {
				fmt.Fprintln(out, "No custom steps. Add [[tasks]] to alchemica.toml.")
			}
			for _, st := range all {
				what := st.Cmd
				if what == "" {
					what = st.Message
				}
				needs := ""
				if len(st.Needs) > 0 {
					needs = " needs " + strings.Join(st.Needs, ",")
				}
				orAll := func(l []string) string {
					if len(l) == 0 {
						return "*"
					}
					return strings.Join(l, ",")
				}
				fmt.Fprintf(out, "%s %s %s on_fail=%s%s [%s/%s]  %s\n", p.style(pad(st.Name, 16), "bold"), pad(st.Hook, 15), pad(st.Kind, 4),
					pad(st.OnFail, 5), needs, orAll(st.Workspaces), orAll(st.Repos), pystr.Head(what, 60))
			}
			return nil
		}),
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to alchemica.toml")
	return cmd
}
