package gitops

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/fakes"
)

func isolateGit(t *testing.T) {
	t.Helper()
	for k, v := range fakes.GitIdentity {
		t.Setenv(k, v)
	}
}

func TestRunStreamsLinesAndRedacts(t *testing.T) {
	var got []string
	code, out, err := Run(context.Background(), Cmd{Shell: `printf 'one  \r\ntwo s3cret\n\nthree\n'; echo oops >&2; exit 3`}, t.TempDir(),
		RunOpts{Log: func(l string) { got = append(got, l) }, Redact: []string{"s3cret", ""}})
	if err != nil || code != 3 {
		t.Fatalf("%d %v", code, err)
	}
	want := []string{"one", "two ***", "", "three", "oops"}
	if strings.Join(got, "|") != strings.Join(want, "|") || out != strings.Join(want, "\n") {
		t.Errorf("%q / %q", got, out)
	}
	// check: a failure names the command (never a token's header) and the output's end
	_, _, err = Run(context.Background(), Cmd{Args: []string{"sh", "-c", "echo bad; exit 2", "-c", "http.x/.extraheader=AUTHORIZATION: basic abc"}}, t.TempDir(), RunOpts{Check: true})
	var gerr *Error
	if !errors.As(err, &gerr) || err.Error() != "`sh -c echo bad; exit 2 -c` failed (2): bad" {
		t.Errorf("%v", err)
	}
	// the environment: ours, plus the command's, and git never prompts
	_, out, _ = Run(context.Background(), Cmd{Shell: `echo "$GIT_TERMINAL_PROMPT $ALCHEMICA_KEY"`}, t.TempDir(), RunOpts{Env: map[string]string{"ALCHEMICA_KEY": "WEB-1"}})
	if out != "0 WEB-1" {
		t.Errorf("%q", out)
	}
	// a signal's exit code is minus the signal, as Python reported it
	if code, _, _ := Run(context.Background(), Cmd{Shell: `kill -TERM $$`}, t.TempDir(), RunOpts{}); code != -15 {
		t.Errorf("killed by SIGTERM: %d", code)
	}
}

// A command that runs out of time, or whose job is stopped, takes its whole process group with it.
func TestRunStopsTheWholeGroup(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "survived")
	start := time.Now()
	_, out, err := Run(context.Background(), Cmd{Shell: "echo started; (sleep 2; touch " + marker + ") & sleep 30"}, dir, RunOpts{Timeout: 300 * time.Millisecond})
	var timeout *Timeout
	if !errors.As(err, &timeout) || out != "started" || time.Since(start) > 10*time.Second {
		t.Fatalf("%v %q after %s", err, out, time.Since(start))
	}
	if !strings.Contains(err.Error(), "didn't finish within 300ms") {
		t.Errorf("%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	if _, _, err := Run(ctx, Cmd{Shell: "sleep 30"}, dir, RunOpts{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	time.Sleep(2500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("a child of the stopped command kept running")
	}
	// a command that can't start says why
	if _, _, err := Run(context.Background(), Cmd{Args: []string{"no-such-program-xyz"}}, dir, RunOpts{}); err == nil {
		t.Error("a missing program")
	}
}

// test_git_uses_the_given_token_and_redacts_it
func TestGitUsesTheGivenTokenAndRedactsIt(t *testing.T) {
	type call struct {
		args   []string
		redact []string
	}
	var calls []call
	run = func(_ context.Context, c Cmd, _ string, o RunOpts) (int, string, error) {
		calls = append(calls, call{c.Args, o.Redact})
		return 0, "", nil
	}
	t.Cleanup(func() { run = Run })
	s := config.New()
	s.Home = t.TempDir()
	g := New(s)
	ws := config.NewWorkspace("acme")
	ws.Org = "acme-logistics"
	if err := g.Push(context.Background(), ws, s.Home, "alchemica/ops-7", nil, "s3cret"); err != nil {
		t.Fatal(err)
	}
	last := calls[len(calls)-1]
	header := ""
	for _, a := range last.args {
		if strings.Contains(a, "extraheader") {
			header = a
		}
	}
	if !strings.Contains(header, base64.StdEncoding.EncodeToString([]byte("x-access-token:s3cret"))) || len(last.redact) != 1 || last.redact[0] != "s3cret" {
		t.Errorf("%v", last)
	}
	if strings.Contains(strings.Join(last.args, " "), "s3cret") {
		t.Error("the token itself is only ever inside the base64 header")
	}
	g.Push(context.Background(), ws, s.Home, "b", nil, "") // no token (ssh / a credential helper): no header
	if strings.Contains(strings.Join(calls[len(calls)-1].args, " "), "extraheader") {
		t.Error("a header without a token")
	}
	// ssh and local mirrors never get the header
	ws.GitProtocol = "ssh"
	g.Push(context.Background(), ws, s.Home, "b", nil, "s3cret")
	if strings.Contains(strings.Join(calls[len(calls)-1].args, " "), "extraheader") {
		t.Error("ssh with a header")
	}
}

func TestCloneURLs(t *testing.T) {
	ws := config.NewWorkspace("acme")
	if got := CloneURL(ws, "acme/api"); got != "https://github.com/acme/api.git" {
		t.Error(got)
	}
	ws.GitProtocol = "ssh"
	if got := CloneURL(ws, "acme/api"); got != "git@github.com:acme/api.git" {
		t.Error(got)
	}
	ws.GitBaseURL = "file:///srv/mirrors/"
	if got := CloneURL(ws, "acme/api"); got != "file:///srv/mirrors/acme/api.git" {
		t.Error(got)
	}
}

// A worktree per branch from a shared clone: changes are seen against the base, committed with the
// given author, and pushed to the remote.
func TestWorktreeDiffCommitPush(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	bare, err := fakes.MakeRemote(remotes, "code-alchemica/web-app")
	if err != nil {
		t.Fatal(err)
	}
	s := config.New()
	s.Home = filepath.Join(root, "home")
	ws := config.NewWorkspace("alchemica")
	ws.GitBaseURL = "file://" + remotes
	g := New(s)
	ctx := context.Background()
	var log []string
	wt, err := g.PrepareWorktree(ctx, ws, "code-alchemica/web-app", "alchemica/web-1-x", "main", func(l string) { log = append(log, l) }, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(s.Home, "worktrees", "alchemica", "code-alchemica__web-app", "alchemica__web-1-x"); wt != want {
		t.Errorf("%s", wt)
	}
	if g.MirrorPath(ws, "code-alchemica/web-app") != filepath.Join(s.Home, "repos", "local", "code-alchemica", "web-app") {
		t.Error(g.MirrorPath(ws, "code-alchemica/web-app"))
	}
	if dirty, _ := g.IsDirty(ctx, wt); dirty {
		t.Error("a fresh worktree is clean")
	}
	os.WriteFile(filepath.Join(wt, "NOTES.md"), []byte("hello  \n"), 0o644)
	d, err := g.Diff(ctx, wt, "main")
	if err != nil || !strings.Contains(d["stat"], "NOTES.md") || !strings.Contains(d["patch"], "+hello") {
		t.Fatalf("%v %v", d, err)
	}
	if n, _ := g.CommitsAhead(ctx, wt, "main"); n != 0 {
		t.Errorf("ahead %d", n)
	}
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		os.Unsetenv(k) // they'd outrank the job owner's name (t.Setenv above restores them)
	}
	committed, err := g.CommitAll(ctx, wt, "WEB-1: notes", nil, &[2]string{"Alice", "alice@example.com"})
	if err != nil || !committed {
		t.Fatalf("%v %v", committed, err)
	}
	if again, _ := g.CommitAll(ctx, wt, "nothing", nil, nil); again {
		t.Error("nothing left to commit")
	}
	if n, _ := g.CommitsAhead(ctx, wt, "main"); n != 1 {
		t.Errorf("ahead %d", n)
	}
	if author, _ := fakes.Git(wt, "log", "-1", "--format=%an <%ae>"); strings.TrimSpace(author) != "Alice <alice@example.com>" {
		t.Errorf("%q", author)
	}
	if err := g.Push(ctx, ws, wt, "alchemica/web-1-x", nil, ""); err != nil {
		t.Fatal(err)
	}
	if branches, _ := fakes.Git(bare, "branch", "--list"); !strings.Contains(branches, "alchemica/web-1-x") {
		t.Errorf("%q", branches)
	}
	// the worktree is reused; a new job on the pushed branch starts from it
	log = nil
	if again, err := g.PrepareWorktree(ctx, ws, "code-alchemica/web-app", "alchemica/web-1-x", "main", func(l string) { log = append(log, l) }, ""); err != nil || again != wt {
		t.Fatal(again, err)
	}
	if len(log) != 1 || !strings.HasPrefix(log[0], "reusing existing worktree ") {
		t.Errorf("%q", log)
	}
	os.RemoveAll(wt)
	fakes.Git(g.MirrorPath(ws, "code-alchemica/web-app"), "worktree", "prune")
	wt2, err := g.PrepareWorktree(ctx, ws, "code-alchemica/web-app", "alchemica/web-1-x", "main", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(wt2, "NOTES.md")); err != nil {
		t.Error("the branch was restarted from base instead of from the remote branch")
	}
	// a big patch is cut short
	os.WriteFile(filepath.Join(wt2, "big.txt"), []byte(strings.Repeat("x\n", MaxDiff)), 0o644)
	if d, _ := g.Diff(ctx, wt2, "main"); !strings.HasSuffix(d["patch"], "\n\n… diff truncated …") {
		t.Error("an oversized patch")
	}
}

// Jobs on one repo share its clone: fetching into it and adding worktrees take turns.
func TestConcurrentWorktreesShareTheClone(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	if _, err := fakes.MakeRemote(remotes, "o/r"); err != nil {
		t.Fatal(err)
	}
	s := config.New()
	s.Home = filepath.Join(root, "home")
	ws := config.NewWorkspace("w")
	ws.GitBaseURL = "file://" + remotes
	g := New(s)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = g.PrepareWorktree(context.Background(), ws, "o/r", "b"+string(rune('0'+i)), "main", nil, "")
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("%d: %v", i, err)
		}
	}
	// a job waiting for the clone stops waiting when it's stopped
	unlock, err := g.lock(context.Background(), g.MirrorPath(ws, "o/r"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := g.PrepareWorktree(ctx, ws, "o/r", "late", "main", nil, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("%v", err)
	}
}

// A clone that was cut off is replaced, and one that is cut off now leaves nothing behind.
func TestHalfACloneIsReplaced(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	remotes := filepath.Join(root, "remotes")
	if _, err := fakes.MakeRemote(remotes, "o/r"); err != nil {
		t.Fatal(err)
	}
	s := config.New()
	s.Home = filepath.Join(root, "home")
	ws := config.NewWorkspace("w")
	ws.GitBaseURL = "file://" + remotes
	g := New(s)
	path := g.MirrorPath(ws, "o/r")

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := g.PrepareWorktree(ctx, ws, "o/r", "b1", "main", func(string) { cancel() }, ""); err == nil {
		t.Log("the clone was faster than the cancel")
	} else if exists(filepath.Join(path, ".git")) && !g.isRepo(context.Background(), filepath.Join(path, ".git")) {
		t.Error("half a clone was left behind")
	}
	if exists(filepath.Join(filepath.Dir(path), ".r.part")) {
		t.Error("the unfinished clone was left behind")
	}

	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"b2", "b3"} {
		if _, err := g.PrepareWorktree(context.Background(), ws, "o/r", branch, "main", nil, ""); err != nil {
			t.Errorf("%s: %v", branch, err)
		}
	}
}
