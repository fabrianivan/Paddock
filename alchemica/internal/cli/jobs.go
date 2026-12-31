package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/jsonv"
	"github.com/code-alchemica/alchemica/internal/pystr"
	"github.com/code-alchemica/alchemica/internal/store"
)

// stopped are the statuses where following a job ends.
var stopped = map[string]bool{store.Awaiting: true, store.Done: true, store.Failed: true, store.Cancelled: true}

// client talks to a running `alchemica serve`.
type client struct {
	s    *config.Settings
	base string
	http *http.Client
	out  io.Writer
	p    paint
}

func newClient(cmd *cobra.Command, s *config.Settings) *client {
	host := s.ServerHost
	if host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	out := cmd.OutOrStdout()
	return &client{s: s, base: "http://" + net.JoinHostPort(host, strconv.Itoa(s.ServerPort)), http: &http.Client{}, out: out, p: paintFor(out)}
}

func (c *client) request(method, path string, body any, timeout time.Duration) (*http.Response, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.base+"/api"+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Alchemica", "1")
	req.Header.Set("Content-Type", "application/json")
	if c.s.ServerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.s.ServerToken)
	}
	h := *c.http
	h.Timeout = timeout
	resp, err := h.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &op) && op.Op == "dial" {
			return nil, &exitError{2, "the alchemica server isn't running. Start it with `alchemica serve`, or use `alchemica run`."}
		}
		return nil, err
	}
	return resp, nil
}

// call sends one request and decodes the answer; a refusal is the command's failure, in the
// server's words.
func (c *client) call(method, path string, body any) (any, error) {
	resp, err := c.request(method, path, body, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && c.s.Group.Enabled {
		return nil, &exitError{1, "this alchemica uses SSO sign-in. Use the dashboard at " + c.s.Group.PublicURL +
			" (command-line access for signed-in users isn't available yet)."}
	}
	v, decodeErr := jsonv.DecodeBytes(raw)
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(raw))
		if m, ok := v.(map[string]any); ok && decodeErr == nil {
			for _, k := range []string{"error", "detail"} {
				if s, ok := m[k].(string); ok && s != "" {
					msg = s
					break
				}
			}
		}
		return nil, &exitError{1, msg}
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("the server's answer isn't JSON: %v", decodeErr)
	}
	return v, nil
}

func (c *client) job(method, path string, body any) (map[string]any, error) {
	v, err := c.call(method, path, body)
	if err != nil {
		return nil, err
	}
	return jsonv.Obj(v), nil
}

// follow prints a job's events as they happen and returns its status once it stops.
func (c *client) follow(jid string) (string, error) {
	resp, err := c.request("GET", "/jobs/"+url.PathEscape(jid)+"/stream", nil, 0)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(resp.Body)
		msg := strings.TrimSpace(string(raw))
		if m := jsonv.Obj(mustDecode(raw)); jsonv.Text(m["error"], "") != "" {
			msg = jsonv.Text(m["error"], "")
		}
		return "", &exitError{1, msg}
	}
	r := bufio.NewReader(resp.Body)
	event, status := "", ""
	for {
		line, err := r.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "event: "):
			event = line[7:]
		case strings.HasPrefix(line, "data: "):
			data := jsonv.Obj(mustDecode([]byte(line[6:])))
			switch event {
			case "event":
				if out := c.p.formatEvent(jsonv.Text(data["type"], ""), jsonv.Obj(data["data"])); out != "" {
					fmt.Fprintln(c.out, out)
				}
			case "job":
				status = jsonv.Text(data["status"], "")
				if stopped[status] {
					return status, nil
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return status, nil
			}
			return status, err
		}
	}
}

func mustDecode(raw []byte) any {
	v, _ := jsonv.DecodeBytes(raw)
	return v
}

// afterFollow says what's next once a followed job stops; a failed job fails the command.
func (c *client) afterFollow(status, jid string) error {
	switch status {
	case store.Awaiting:
		fmt.Fprintln(c.out, c.p.style("\nWaiting for your review. Approve with `alchemica approve "+jid+"` or in the dashboard.", "yellow"))
	case store.Failed:
		return &exitError{code: 1}
	}
	return nil
}

func (c *client) followThen(jid string) error {
	status, err := c.follow(jid)
	if err != nil {
		return err
	}
	return c.afterFollow(status, jid)
}

// ---- the commands ---------------------------------------------------------------------------------

func withClient(configPath *string, fn func(c *client, cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return runE(func(cmd *cobra.Command, args []string) error {
		s, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		return fn(newClient(cmd, s), cmd, args)
	})
}

func jobCommands() []*cobra.Command {
	var cmds []*cobra.Command
	add := func(cmd *cobra.Command, configPath *string) {
		cmd.Flags().StringVarP(configPath, "config", "c", "", "path to alchemica.toml")
		cmds = append(cmds, cmd)
	}

	var doCfg string
	var doFollow bool
	do := &cobra.Command{
		Use: "do COMMAND...", Short: "Run a dashboard command (`alchemica do help` lists them)", Args: cobra.MinimumNArgs(1),
		RunE: withClient(&doCfg, func(c *client, _ *cobra.Command, args []string) error {
			res, err := c.job("POST", "/command", map[string]any{"text": strings.Join(args, " ")})
			if err != nil {
				return err
			}
			fmt.Fprintln(c.out, jsonv.Text(res["message"], ""))
			if job := jsonv.Obj(res["job"]); doFollow && job["id"] != nil {
				return c.followThen(jsonv.Str(job["id"]))
			}
			return nil
		}),
	}
	do.Flags().BoolVarP(&doFollow, "follow", "f", false, "follow the job's progress")
	add(do, &doCfg)

	var buildCfg, repo, base, message, workspace string
	var publish, review, buildFollow bool
	build := &cobra.Command{
		Use: "build REF", Short: "Start a job for a ticket (WEB-123) or GitHub issue (repo#42) on the running server", Args: cobra.ExactArgs(1),
		RunE: withClient(&buildCfg, func(c *client, _ *cobra.Command, args []string) error {
			text := "build "
			if workspace != "" {
				text += workspace + ":"
			}
			text += args[0]
			if repo != "" {
				text += " in " + repo
			}
			if base != "" {
				text += " on " + base
			}
			switch {
			case review: // the last of --publish/--review wins, as with a switch pair
				text += " --review"
			case publish:
				text += " --publish"
			}
			if message != "" {
				text += ": " + message
			}
			res, err := c.job("POST", "/command", map[string]any{"text": text})
			if err != nil {
				return err
			}
			fmt.Fprintln(c.out, jsonv.Text(res["message"], ""))
			if buildFollow {
				return c.followThen(jsonv.Str(jsonv.Obj(res["job"])["id"]))
			}
			return nil
		}),
	}
	build.Flags().StringVarP(&repo, "repo", "r", "", "build in this repo (owner/name or name)")
	build.Flags().StringVarP(&base, "base", "b", "", "base branch")
	build.Flags().StringVarP(&message, "message", "m", "", "extra instructions for the agent")
	build.Flags().BoolVar(&publish, "publish", false, "open the PR without waiting for approval")
	build.Flags().BoolVar(&review, "review", false, "wait for approval before the PR (even with auto-publish on)")
	build.Flags().BoolVarP(&buildFollow, "follow", "f", false, "follow the job's progress")
	build.Flags().StringVarP(&workspace, "workspace", "w", "", "the company (workspace id)")
	add(build, &buildCfg)

	var jobsCfg string
	var limit int
	jobs := &cobra.Command{
		Use: "jobs", Short: "List recent jobs", Args: cobra.NoArgs,
		RunE: withClient(&jobsCfg, func(c *client, _ *cobra.Command, _ []string) error {
			v, err := c.call("GET", "/jobs?limit="+strconv.Itoa(limit), nil)
			if err != nil {
				return err
			}
			for _, raw := range jsonv.List(v) {
				j := jsonv.Obj(raw)
				cost := ""
				if n := number(j["cost_usd"]); n != 0 {
					cost = fmt.Sprintf("$%.2f", n)
				}
				ref := jsonv.Text(j["ref"], "")
				if ref == "" {
					ref = "task"
				}
				fmt.Fprintf(c.out, "%s  %s %s %s %s %7s  %s\n", jsonv.Text(j["id"], ""), c.p.status(jsonv.Text(j["status"], "")),
					pad(jsonv.Text(j["workspace"], ""), 10), pad(ref, 24), pad(pystr.Head(jsonv.Text(j["title"], ""), 60), 60), cost, jsonv.Text(j["pr_url"], ""))
			}
			return nil
		}),
	}
	jobs.Flags().IntVar(&limit, "limit", 20, "how many")
	add(jobs, &jobsCfg)

	var logsCfg string
	var logsFollow bool
	logs := &cobra.Command{
		Use: "logs JOB", Short: "Show a job's event log", Args: cobra.ExactArgs(1),
		RunE: withClient(&logsCfg, func(c *client, _ *cobra.Command, args []string) error {
			if logsFollow {
				return c.followThen(args[0])
			}
			data, err := c.job("GET", "/jobs/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			for _, raw := range jsonv.List(data["events"]) {
				ev := jsonv.Obj(raw)
				if out := c.p.formatEvent(jsonv.Text(ev["type"], ""), jsonv.Obj(ev["data"])); out != "" {
					fmt.Fprintln(c.out, out)
				}
			}
			fmt.Fprintln(c.out, "\nstatus: "+c.p.status(jsonv.Text(jsonv.Obj(data["job"])["status"], "")))
			return nil
		}),
	}
	logs.Flags().BoolVarP(&logsFollow, "follow", "f", false, "follow the job's progress")
	add(logs, &logsCfg)

	var approveCfg string
	add(&cobra.Command{
		Use: "approve JOB", Short: "Push the job's branch and open its pull request", Args: cobra.ExactArgs(1),
		RunE: withClient(&approveCfg, func(c *client, _ *cobra.Command, args []string) error {
			j, err := c.job("POST", "/jobs/"+url.PathEscape(args[0])+"/approve", nil)
			if err != nil {
				return err
			}
			_, err = c.follow(jsonv.Str(j["id"]))
			return err
		}),
	}, &approveCfg)

	var cancelCfg string
	add(&cobra.Command{
		Use: "cancel JOB", Short: "Stop a running job, or discard one awaiting approval", Args: cobra.ExactArgs(1),
		RunE: withClient(&cancelCfg, func(c *client, _ *cobra.Command, args []string) error {
			j, err := c.job("POST", "/jobs/"+url.PathEscape(args[0])+"/cancel", nil)
			if err != nil {
				return err
			}
			fmt.Fprintf(c.out, "%s → %s\n", jsonv.Str(j["id"]), jsonv.Str(j["status"]))
			return nil
		}),
	}, &cancelCfg)

	var retryCfg string
	var retryFollow bool
	retry := &cobra.Command{
		Use: "retry JOB", Short: "Retry a failed or cancelled job (resumes the agent session when possible)", Args: cobra.ExactArgs(1),
		RunE: withClient(&retryCfg, func(c *client, _ *cobra.Command, args []string) error {
			j, err := c.job("POST", "/jobs/"+url.PathEscape(args[0])+"/retry", nil)
			if err != nil {
				return err
			}
			fmt.Fprintf(c.out, "%s → %s\n", jsonv.Str(j["id"]), jsonv.Str(j["status"]))
			if retryFollow {
				return c.followThen(jsonv.Str(j["id"]))
			}
			return nil
		}),
	}
	retry.Flags().BoolVarP(&retryFollow, "follow", "f", false, "follow the job's progress")
	add(retry, &retryCfg)

	var sayCfg string
	var sayNoFollow bool
	say := &cobra.Command{
		Use: "say JOB MESSAGE...", Short: "Send the agent a follow-up instruction in an existing job", Args: cobra.MinimumNArgs(2),
		RunE: withClient(&sayCfg, func(c *client, _ *cobra.Command, args []string) error {
			j, err := c.job("POST", "/jobs/"+url.PathEscape(args[0])+"/message", map[string]any{"text": strings.Join(args[1:], " ")})
			if err != nil || sayNoFollow {
				return err
			}
			return c.followThen(jsonv.Str(j["id"]))
		}),
	}
	say.Flags().BoolP("follow", "f", true, "follow the job's progress (the default)")
	say.Flags().BoolVar(&sayNoFollow, "no-follow", false, "don't follow the job's progress")
	add(say, &sayCfg)

	var stepCfg string
	var stepNoFollow bool
	step := &cobra.Command{
		Use: "step JOB NAME", Short: "Run one custom step in a job's worktree (e.g. `alchemica step 3f2a e2e`)", Args: cobra.ExactArgs(2),
		RunE: withClient(&stepCfg, func(c *client, _ *cobra.Command, args []string) error {
			j, err := c.job("POST", "/jobs/"+url.PathEscape(args[0])+"/steps/"+url.PathEscape(args[1]), nil)
			if err != nil || stepNoFollow {
				return err
			}
			return c.followThen(jsonv.Str(j["id"]))
		}),
	}
	step.Flags().BoolP("follow", "f", true, "follow the job's progress (the default)")
	step.Flags().BoolVar(&stepNoFollow, "no-follow", false, "don't follow the job's progress")
	add(step, &stepCfg)
	return cmds
}
