//! Git worktrees, so that agents working on the same repository each get
//! their own checkout and cannot trample each other's files.

use crate::shared::Shared;
use paddock_proto::{ErrorKind, RpcError, WorktreeEntry, WorktreeInfo};
use std::path::{Path, PathBuf};
use std::process::Command;

fn git(dir: &Path, args: &[&str]) -> Result<String, RpcError> {
    let output = Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(args)
        .env("GIT_TERMINAL_PROMPT", "0")
        .output()
        .map_err(|e| RpcError::new(ErrorKind::Git, format!("cannot run git: {e}")))?;
    if output.status.success() {
        Ok(String::from_utf8_lossy(&output.stdout).trim_end().to_string())
    } else {
        let stderr = String::from_utf8_lossy(&output.stderr);
        Err(RpcError::new(
            ErrorKind::Git,
            format!("git {}: {}", args.join(" "), stderr.trim()),
        ))
    }
}

/// The repository's main checkout, given any directory inside it or inside
/// one of its worktrees.
pub fn main_checkout(dir: &Path) -> Result<PathBuf, RpcError> {
    let common = git(dir, &["rev-parse", "--git-common-dir"])?;
    let common = PathBuf::from(common);
    let common = if common.is_absolute() { common } else { dir.join(common) };
    let common = common.canonicalize().unwrap_or(common);
    Ok(match common.file_name() {
        Some(name) if name == ".git" => common.parent().map(Path::to_path_buf).unwrap_or(common),
        _ => common,
    })
}

pub fn current_branch(dir: &Path) -> Option<String> {
    git(dir, &["symbolic-ref", "--short", "-q", "HEAD"]).ok().filter(|b| !b.is_empty())
}

fn branch_exists(repo: &Path, branch: &str) -> bool {
    git(repo, &["show-ref", "--verify", "--quiet", &format!("refs/heads/{branch}")]).is_ok()
}

/// `<worktrees.directory>/<repo name>/<branch>`, with `/` in the branch
/// name turned into `-`.
pub fn default_path(directory: &str, repo: &Path, branch: &str) -> PathBuf {
    let repo_name = repo.file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_else(|| "repo".into());
    paddock_config::expand_tilde(directory).join(repo_name).join(sanitize(branch))
}

pub fn sanitize(name: &str) -> String {
    name.chars().map(|c| if c == '/' || c == '\\' || c.is_whitespace() { '-' } else { c }).collect()
}

/// Runs `git worktree add`. An existing branch is checked out; a new one is
/// created from `base` (default `HEAD`).
pub fn add_worktree(
    repo_hint: &Path,
    branch: &str,
    base: Option<&str>,
    path: Option<PathBuf>,
    worktrees_directory: &str,
) -> Result<WorktreeInfo, RpcError> {
    if branch.trim().is_empty() || branch.starts_with('-') {
        return Err(RpcError::invalid_params(format!("not a usable branch name: `{branch}`")));
    }
    let repo = main_checkout(repo_hint)?;
    let path = path.unwrap_or_else(|| default_path(worktrees_directory, &repo, branch));
    if path.exists() && path.read_dir().map(|mut d| d.next().is_some()).unwrap_or(true) {
        return Err(RpcError::new(
            ErrorKind::AlreadyExists,
            format!("{} already exists and is not empty", path.display()),
        ));
    }
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)
            .map_err(|e| RpcError::internal(format!("{}: {e}", parent.display())))?;
    }
    let path_text = path.to_string_lossy().into_owned();
    let created_branch = !branch_exists(&repo, branch);
    if created_branch {
        let mut args = vec!["worktree", "add", "-b", branch, &path_text];
        if let Some(base) = base {
            args.push(base);
        }
        git(&repo, &args)?;
    } else {
        git(&repo, &["worktree", "add", &path_text, branch])?;
    }
    let path = path.canonicalize().unwrap_or(path);
    Ok(WorktreeInfo {
        repo: repo.to_string_lossy().into_owned(),
        branch: branch.to_string(),
        path: path.to_string_lossy().into_owned(),
        base: if created_branch { Some(base.unwrap_or("HEAD").to_string()) } else { None },
    })
}

pub fn remove_worktree(repo: &Path, path: &Path, force: bool) -> Result<(), RpcError> {
    let path_text = path.to_string_lossy().into_owned();
    let mut args = vec!["worktree", "remove"];
    if force {
        args.push("--force");
    }
    args.push(&path_text);
    git(repo, &args).map(|_| ())
}

pub fn list_worktrees(repo_hint: &Path) -> Result<Vec<WorktreeEntry>, RpcError> {
    let repo = main_checkout(repo_hint)?;
    let text = git(&repo, &["worktree", "list", "--porcelain"])?;
    let mut entries = Vec::new();
    let mut current: Option<WorktreeEntry> = None;
    for line in text.lines().chain(std::iter::once("")) {
        if let Some(path) = line.strip_prefix("worktree ") {
            if let Some(entry) = current.take() {
                entries.push(entry);
            }
            current = Some(WorktreeEntry {
                path: path.to_string(),
                branch: None,
                head: None,
                main: entries.is_empty(),
                workspace: None,
            });
        } else if let Some(entry) = current.as_mut() {
            if let Some(head) = line.strip_prefix("HEAD ") {
                entry.head = Some(head.to_string());
            } else if let Some(branch) = line.strip_prefix("branch ") {
                entry.branch = Some(branch.trim_start_matches("refs/heads/").to_string());
            }
        }
    }
    if let Some(entry) = current.take() {
        entries.push(entry);
    }
    Ok(entries)
}

/// Re-reads the current branch of every workspace. Runs on the engine
/// thread every few seconds, outside the core lock.
pub fn refresh_branches(shared: &Shared) {
    let paths: Vec<(String, PathBuf)> = {
        let core = shared.core.lock().unwrap();
        core.sessions
            .iter()
            .flat_map(|s| s.workspaces.iter())
            .map(|w| (w.id.clone(), w.path.clone()))
            .collect()
    };
    let branches: Vec<(String, Option<String>)> =
        paths.into_iter().map(|(id, path)| (id, current_branch(&path))).collect();
    let mut changed = false;
    {
        let mut core = shared.core.lock().unwrap();
        for (id, branch) in branches {
            for session in &mut core.sessions {
                for workspace in &mut session.workspaces {
                    if workspace.id == id && workspace.branch != branch {
                        workspace.branch = branch.clone();
                        changed = true;
                    }
                }
            }
        }
    }
    if changed {
        shared.touch("workspace.branch");
    }
}
