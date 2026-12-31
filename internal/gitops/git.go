package gitops

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/code-alchemica/alchemica/internal/config"
	"github.com/code-alchemica/alchemica/internal/pystr"
)

// Git runs git for alchemica. Anything that talks to a remote takes the company whose
// credentials to use, and a token that never lands in .git/config.
type Git struct {
	s *config.Settings

	mu    sync.Mutex
	locks map[string]chan struct{}
}

// New returns git plumbing that keeps its clones and worktrees under s.Home.
func New(s *config.Settings) *Git { return &Git{s: s, locks: map[string]chan struct{}{}} }

// lock gives one writer at a time a shared local repository (a clone): across this process's jobs
// (a channel, so waiting stops when the job does), and across processes on this machine (a lock
// file next to it). The returned function releases it.
func (g *Git) lock(ctx context.Context, repoPath string) (func(), error) {
	g.mu.Lock()
	ch, ok := g.locks[repoPath]
	if !ok {
		ch = make(chan struct{}, 1)
		g.locks[repoPath] = ch
	}
	g.mu.Unlock()
	select {
	case ch <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	unlockFile, err := lockFile(ctx, repoPath+".lock")
	if err != nil {
		<-ch
		return nil, err
	}
	return func() {
		unlockFile()
		<-ch
	}, nil
}

var scheme = regexp.MustCompile(`^https?://`)

// CloneURL is where a company's repository is cloned from.
func CloneURL(ws *config.Workspace, repo string) string {
	switch {
	case ws.GitBaseURL != "":
		return strings.TrimRight(ws.GitBaseURL, "/") + "/" + repo + ".git"
	case ws.GitProtocol == "ssh":
		return "git@" + scheme.ReplaceAllString(ws.GitHubWebURL, "") + ":" + repo + ".git"
	}
	return ws.GitHubWebURL + "/" + repo + ".git"
}

// authArgs pass the token as a header on this one command, so it's never written into .git/config.
func authArgs(ws *config.Workspace, token string) []string {
	if ws == nil || ws.GitBaseURL != "" || ws.GitProtocol == "ssh" || token == "" {
		return nil
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{"-c", "http." + ws.GitHubWebURL + "/.extraheader=AUTHORIZATION: basic " + basic}
}

func (g *Git) identity() []string {
	var args []string
	if g.s.GitAuthorName != "" {
		args = append(args, "-c", "user.name="+g.s.GitAuthorName)
	}
	if g.s.GitAuthorEmail != "" {
		args = append(args, "-c", "user.email="+g.s.GitAuthorEmail)
	}
	return args
}

// GitOpts are git's optional settings.
type GitOpts struct {
	Log   LogFunc
	Check bool              // a failure is an error (most calls want this)
	WS    *config.Workspace // with Token: authenticate against this company's GitHub
	Token string
}

// run is a hook for tests: every git command goes through it.
var run = Run

// Run runs git in dir.
func (g *Git) Run(ctx context.Context, dir string, opts GitOpts, args ...string) (string, error) {
	cmd := append([]string{"git"}, authArgs(opts.WS, opts.Token)...)
	cmd = append(append(cmd, g.identity()...), args...)
	var redact []string
	if opts.Token != "" {
		redact = []string{opts.Token}
	}
	_, out, err := run(ctx, Cmd{Args: cmd}, dir, RunOpts{Log: opts.Log, Check: opts.Check, Redact: redact})
	return out, err
}

func (g *Git) git(ctx context.Context, dir string, args ...string) (string, error) {
	return g.Run(ctx, dir, GitOpts{Check: true}, args...)
}

// ---- clone + worktree --------------------------------------------------------------------------

var anyScheme = regexp.MustCompile(`^\w+://`)

// MirrorPath is where a company's repository is cloned: repos/<host>/<owner>/<name>.
func (g *Git) MirrorPath(ws *config.Workspace, repo string) string {
	host := "local"
	if ws.GitBaseURL == "" {
		host = strings.Trim(anyScheme.ReplaceAllString(ws.GitHubWebURL, ""), "/")
	}
	return filepath.Join(g.s.ReposDir(), host, filepath.FromSlash(repo))
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// EnsureClone clones the repository, or fetches it if it's already here.
func (g *Git) EnsureClone(ctx context.Context, ws *config.Workspace, repo string, log LogFunc, token string) (string, error) {
	path := g.MirrorPath(ws, repo)
	opts := GitOpts{Log: log, Check: true, WS: ws, Token: token}
	if g.isRepo(ctx, filepath.Join(path, ".git")) {
		_, err := g.Run(ctx, path, opts, "fetch", "origin", "--prune")
		return path, err
	}
	return path, g.clone(ctx, path, opts, CloneURL(ws, repo))
}

func (g *Git) isRepo(ctx context.Context, gitDir string) bool {
	if !exists(gitDir) {
		return false
	}
	code, _, err := Run(ctx, Cmd{Args: []string{"git", "rev-parse", "--resolve-git-dir", gitDir}}, filepath.Dir(gitDir), RunOpts{})
	return err == nil && code == 0
}

// clone clones next to path and moves it there when it is whole. A clone that is cut off (a
// cancelled job, a server that stops) must not leave half a repository that every later job
// trips over.
func (g *Git) clone(ctx context.Context, path string, opts GitOpts, url string) error {
	dir, name := filepath.Split(path)
	part := filepath.Join(dir, "."+name+".part")
	if err := os.RemoveAll(part); err != nil {
		return err
	}
	defer os.RemoveAll(part)
	if err := os.MkdirAll(part, 0o755); err != nil {
		return err
	}
	if _, err := g.Run(ctx, part, opts, "clone", "--filter=blob:none", url, name); err != nil {
		return err
	}
	if exists(path) { // half a clone, from before this was done in two steps
		broken := filepath.Join(dir, "."+name+".broken")
		if err := os.RemoveAll(broken); err != nil {
			return err
		}
		if err := os.Rename(path, broken); err != nil {
			return err
		}
	}
	return os.Rename(filepath.Join(part, name), path)
}

// RemoteBranchExists reports whether the clone knows origin/branch.
func (g *Git) RemoteBranchExists(ctx context.Context, clone, branch string) bool {
	code, _, err := run(ctx, Cmd{Args: []string{"git", "rev-parse", "--verify", "--quiet", "refs/remotes/origin/" + branch}}, clone, RunOpts{})
	return err == nil && code == 0
}

// PrepareWorktree makes the job's worktree: worktrees/<company>/<owner>__<name>/<branch>, on the
// branch as it is on the remote, or new from base. A worktree that's already there is reused.
func (g *Git) PrepareWorktree(ctx context.Context, ws *config.Workspace, repo, branch, base string, log LogFunc, token string) (string, error) {
	unlock, err := g.lock(ctx, g.MirrorPath(ws, repo)) // jobs on the same repo share its clone
	if err != nil {
		return "", err
	}
	defer unlock()
	clone, err := g.EnsureClone(ctx, ws, repo, log, token)
	if err != nil {
		return "", err
	}
	wt := filepath.Join(g.s.WorktreesDir(), ws.ID, strings.ReplaceAll(repo, "/", "__"), strings.ReplaceAll(branch, "/", "__"))
	if exists(filepath.Join(wt, ".git")) {
		if log != nil {
			log("reusing existing worktree " + wt)
		}
		return wt, nil
	}
	if err := os.MkdirAll(filepath.Dir(wt), 0o755); err != nil {
		return "", err
	}
	g.Run(ctx, clone, GitOpts{Log: log}, "worktree", "prune")
	start := "origin/" + base
	if g.RemoteBranchExists(ctx, clone, branch) {
		start = "origin/" + branch
	}
	if _, err := g.Run(ctx, clone, GitOpts{Log: log, Check: true}, "worktree", "add", "-B", branch, wt, start); err != nil {
		return "", err
	}
	return wt, nil
}

// ---- inspection ------------------------------------------------------------------------------------

// IsDirty reports whether the worktree has changes that aren't committed.
func (g *Git) IsDirty(ctx context.Context, wt string) (bool, error) {
	out, err := g.git(ctx, wt, "status", "--porcelain")
	return pystr.Strip(out) != "", err
}

// CommitsAhead counts the commits on HEAD that origin/base doesn't have (0 when git can't say).
func (g *Git) CommitsAhead(ctx context.Context, wt, base string) (int, error) {
	out, err := g.Run(ctx, wt, GitOpts{}, "rev-list", "--count", "origin/"+base+"..HEAD")
	if err != nil {
		return 0, err
	}
	lines := pystr.SplitLines(pystr.Strip(out))
	if len(lines) == 0 {
		return 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(lines[len(lines)-1]))
	if err != nil {
		return 0, nil
	}
	return n, nil
}

var sha = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// MaxDiff bounds the patch Diff returns, in characters.
const MaxDiff = 400_000

// Diff is everything the job changed since it left the base branch, uncommitted work included:
// {"stat", "patch"}.
func (g *Git) Diff(ctx context.Context, wt, base string) (map[string]string, error) {
	// a failing git step (exit code) is fine here; git that can't run at all isn't
	if _, err := g.Run(ctx, wt, GitOpts{}, "add", "-A", "--intent-to-add"); err != nil {
		return nil, err
	}
	forkPoint, err := g.Run(ctx, wt, GitOpts{}, "merge-base", "origin/"+base, "HEAD")
	if err != nil {
		return nil, err
	}
	since := pystr.Strip(forkPoint)
	if !sha.MatchString(since) {
		since = "origin/" + base
	}
	stat, err := g.Run(ctx, wt, GitOpts{}, "diff", "--stat", since)
	if err != nil {
		return nil, err
	}
	patch, err := g.Run(ctx, wt, GitOpts{}, "diff", since)
	if err != nil {
		return nil, err
	}
	if pystr.Len(patch) > MaxDiff {
		patch = pystr.Head(patch, MaxDiff) + "\n\n… diff truncated …"
	}
	return map[string]string{"stat": stat, "patch": patch}, nil
}

// ---- publishing --------------------------------------------------------------------------------------

// CommitAll commits everything that changed, as author (name, email) when given. It reports
// whether there was anything to commit.
func (g *Git) CommitAll(ctx context.Context, wt, message string, log LogFunc, author *[2]string) (bool, error) {
	dirty, err := g.IsDirty(ctx, wt)
	if err != nil || !dirty {
		return false, err
	}
	if _, err := g.Run(ctx, wt, GitOpts{Log: log, Check: true}, "add", "-A"); err != nil {
		return false, err
	}
	var who []string
	if author != nil {
		who = []string{"-c", "user.name=" + author[0], "-c", "user.email=" + author[1]}
	}
	_, err = g.Run(ctx, wt, GitOpts{Log: log, Check: true}, append(who, "commit", "-m", message)...)
	return err == nil, err
}

// Push pushes HEAD to branch on the company's remote.
func (g *Git) Push(ctx context.Context, ws *config.Workspace, wt, branch string, log LogFunc, token string) error {
	_, err := g.Run(ctx, wt, GitOpts{Log: log, Check: true, WS: ws, Token: token}, "push", "-u", "origin", "HEAD:refs/heads/"+branch)
	return err
}

// HeadSHA is the commit the worktree is on.
func (g *Git) HeadSHA(ctx context.Context, wt string) (string, error) {
	out, err := g.git(ctx, wt, "rev-parse", "HEAD")
	return pystr.Strip(out), err
}
