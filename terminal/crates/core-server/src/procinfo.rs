//! Foreground process inspection.
//!
//! Every pane's terminal has a foreground process group: the job that
//! currently owns the keyboard. Looking at it tells the daemon whether the
//! shell is sitting at its prompt and, if not, which program is running.
//! That is how an agent CLI is recognised without any cooperation from it.
//!
//! * Linux: read from `/proc`.
//! * Other Unix (macOS, BSD): one `ps` call per scan. Setting
//!   `PADDOCK_PROCINFO=ps` forces this path on Linux too, which is how the
//!   test suite exercises it.
//! * Windows: not implemented. Panes there rely on `agent.start`, the status
//!   protocol and screen rules.

use paddock_proto::ProcessInfo;
use std::collections::{HashMap, HashSet};

/// The members of the process groups that were asked about.
#[derive(Default)]
pub struct Table {
    groups: HashMap<i32, Vec<ProcessInfo>>,
}

impl Table {
    /// Members of process group `pgid`, group leader first.
    pub fn group(&self, pgid: i32) -> Vec<ProcessInfo> {
        let mut members = self.groups.get(&pgid).cloned().unwrap_or_default();
        members.sort_by_key(|p| (p.pid != pgid as u32, p.pid));
        members
    }
}

/// Whether to use `ps` although `/proc` is there (`PADDOCK_PROCINFO=ps`).
#[cfg(target_os = "linux")]
fn force_ps() -> bool {
    static FORCE: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *FORCE.get_or_init(|| std::env::var("PADDOCK_PROCINFO").is_ok_and(|v| v.eq_ignore_ascii_case("ps")))
}

/// Lists the members of the given process groups.
#[cfg(target_os = "linux")]
pub fn scan(pgids: &HashSet<i32>) -> Option<Table> {
    if force_ps() {
        scan_ps(pgids)
    } else {
        scan_proc(pgids)
    }
}

#[cfg(all(unix, not(target_os = "linux")))]
pub fn scan(pgids: &HashSet<i32>) -> Option<Table> {
    scan_ps(pgids)
}

#[cfg(not(unix))]
pub fn scan(_pgids: &HashSet<i32>) -> Option<Table> {
    None
}

#[cfg(target_os = "linux")]
fn scan_proc(pgids: &HashSet<i32>) -> Option<Table> {
    let mut groups: HashMap<i32, Vec<ProcessInfo>> = HashMap::new();
    for entry in std::fs::read_dir("/proc").ok()?.flatten() {
        let name = entry.file_name();
        let Some(pid) = name.to_str().and_then(|s| s.parse::<u32>().ok()) else { continue };
        let Ok(stat) = std::fs::read_to_string(format!("/proc/{pid}/stat")) else { continue };
        let Some((comm, pgrp)) = parse_stat(&stat) else { continue };
        if !pgids.contains(&pgrp) {
            continue;
        }
        let argv: Vec<String> = std::fs::read(format!("/proc/{pid}/cmdline"))
            .map(|bytes| {
                bytes
                    .split(|b| *b == 0)
                    .filter(|part| !part.is_empty())
                    .map(|part| String::from_utf8_lossy(part).into_owned())
                    .collect()
            })
            .unwrap_or_default();
        groups.entry(pgrp).or_default().push(ProcessInfo { pid, name: comm, argv });
    }
    Some(Table { groups })
}

/// Pulls the command name and process group out of a `/proc/<pid>/stat` line.
#[cfg(any(target_os = "linux", test))]
fn parse_stat(stat: &str) -> Option<(String, i32)> {
    // The command name is in parentheses and may itself contain spaces and
    // parentheses, so find the last ')'.
    let open = stat.find('(')?;
    let close = stat.rfind(')')?;
    let comm = stat.get(open + 1..close)?.to_string();
    let mut fields = stat.get(close + 1..)?.split_whitespace();
    let _state = fields.next()?;
    let _ppid = fields.next()?;
    let pgrp = fields.next()?.parse().ok()?;
    Some((comm, pgrp))
}

/// The portable way: ask `ps`.
///
/// Each column gets its own `-o`. Written as one list (`-o pid=,pgid=,args=`)
/// the BSD `ps` of macOS reads everything after the first `=` as the header
/// of the first column and prints only that column. `-A` is every process,
/// `-ww` stops long command lines from being cut.
#[cfg(unix)]
fn scan_ps(pgids: &HashSet<i32>) -> Option<Table> {
    let output = std::process::Command::new("ps")
        .args(["-A", "-ww", "-o", "pid=", "-o", "pgid=", "-o", "args="])
        .stdin(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .output()
        .ok()?;
    if !output.status.success() && output.stdout.is_empty() {
        return None;
    }
    Some(Table { groups: parse_ps(&String::from_utf8_lossy(&output.stdout), pgids) })
}

/// Reads `ps -o pid= -o pgid= -o args=` output: two numbers, then the
/// command line.
#[cfg(any(unix, test))]
fn parse_ps(text: &str, pgids: &HashSet<i32>) -> HashMap<i32, Vec<ProcessInfo>> {
    let mut groups: HashMap<i32, Vec<ProcessInfo>> = HashMap::new();
    for line in text.lines() {
        let mut parts = line.split_whitespace();
        let Some(pid) = parts.next().and_then(|s| s.parse::<u32>().ok()) else { continue };
        let Some(pgrp) = parts.next().and_then(|s| s.parse::<i32>().ok()) else { continue };
        if !pgids.contains(&pgrp) {
            continue;
        }
        let argv: Vec<String> = parts.map(str::to_string).collect();
        groups.entry(pgrp).or_default().push(ProcessInfo { pid, name: name_from_argv0(argv.first()), argv });
    }
    groups
}

/// The program's short name, from the first word of its command line:
/// `-zsh` (a login shell) is `zsh`, `/usr/bin/node` is `node`, and the
/// `(name)` that `ps` prints when it may not read the command line is `name`.
#[cfg(any(unix, test))]
fn name_from_argv0(argv0: Option<&String>) -> String {
    let Some(first) = argv0 else { return String::new() };
    let trimmed = first.trim_start_matches('-');
    let base = trimmed.rsplit('/').next().unwrap_or(trimmed);
    base.trim_start_matches(['(', '[']).trim_end_matches([')', ']', ':']).to_string()
}

/// Reads one variable from a process's environment. Linux only.
#[cfg(target_os = "linux")]
pub fn environ_var(pid: u32, name: &str) -> Option<String> {
    let bytes = std::fs::read(format!("/proc/{pid}/environ")).ok()?;
    let prefix = format!("{name}=");
    bytes
        .split(|b| *b == 0)
        .filter_map(|entry| std::str::from_utf8(entry).ok())
        .find_map(|entry| entry.strip_prefix(&prefix).map(str::to_string))
        .filter(|v| !v.is_empty())
}

#[cfg(not(target_os = "linux"))]
pub fn environ_var(_pid: u32, _name: &str) -> Option<String> {
    None
}

/// Current working directory of a process.
#[cfg(target_os = "linux")]
pub fn cwd(pid: u32) -> Option<std::path::PathBuf> {
    if force_ps() {
        return cwd_lsof(pid);
    }
    std::fs::read_link(format!("/proc/{pid}/cwd")).ok().filter(|p| p.is_dir())
}

#[cfg(all(unix, not(target_os = "linux")))]
pub fn cwd(pid: u32) -> Option<std::path::PathBuf> {
    cwd_lsof(pid)
}

#[cfg(not(unix))]
pub fn cwd(_pid: u32) -> Option<std::path::PathBuf> {
    None
}

/// Without `/proc`, `lsof` knows a process's working directory. It ships
/// with macOS. Only called when a pane is split, so its cost does not matter.
#[cfg(unix)]
fn cwd_lsof(pid: u32) -> Option<std::path::PathBuf> {
    let output = std::process::Command::new("lsof")
        .args(["-a", "-d", "cwd", "-p", &pid.to_string(), "-Fn"])
        .stdin(std::process::Stdio::null())
        .stderr(std::process::Stdio::null())
        .output()
        .ok()?;
    parse_lsof_cwd(&String::from_utf8_lossy(&output.stdout)).filter(|p| p.is_dir())
}

/// `lsof -Fn` prints one field per line; the name field starts with `n`.
#[cfg(any(unix, test))]
fn parse_lsof_cwd(text: &str) -> Option<std::path::PathBuf> {
    text.lines().find_map(|line| line.strip_prefix('n')).filter(|p| p.starts_with('/')).map(std::path::PathBuf::from)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stat_line_with_awkward_command_name() {
        let line = "4242 (my (odd) name) S 1 4200 4200 34816 4242 4194304 0 0";
        assert_eq!(parse_stat(line), Some(("my (odd) name".into(), 4200)));
        assert_eq!(parse_stat("garbage"), None);
    }

    #[test]
    fn ps_output_as_macos_prints_it() {
        // Right-aligned numbers, a login shell with a leading dash, an
        // interpreter with a script, a command line ps may not read, and a
        // path with a space in it.
        let text = "\
  501   501 -zsh
 7301  7301 node /opt/homebrew/bin/claude --continue
 7302  7301 /opt/homebrew/Cellar/node/22.1.0/bin/node /Users/me/.npm/_npx/x/mcp.js
 7400  7400 /Users/me/.local/bin/claude
   88    88 (launchd)
 9100  9100 /Applications/Some App.app/Contents/MacOS/Some App --flag
not a line
";
        let wanted: HashSet<i32> = [501, 7301, 7400, 88, 9100].into_iter().collect();
        let groups = parse_ps(text, &wanted);
        let table = Table { groups };

        let shell = table.group(501);
        assert_eq!(shell.len(), 1);
        assert_eq!((shell[0].name.as_str(), shell[0].argv[0].as_str()), ("zsh", "-zsh"));

        let agent = table.group(7301);
        assert_eq!(agent.iter().map(|p| p.pid).collect::<Vec<_>>(), vec![7301, 7302], "group leader first");
        assert_eq!(agent[0].name, "node");
        assert_eq!(agent[0].argv, vec!["node", "/opt/homebrew/bin/claude", "--continue"]);

        assert_eq!(table.group(7400)[0].name, "claude");
        assert_eq!(table.group(88)[0].name, "launchd");
        assert_eq!(table.group(9100)[0].name, "Some");
        assert!(table.group(12345).is_empty());

        // Groups nobody asked about are left out.
        let only: HashSet<i32> = [501].into_iter().collect();
        assert_eq!(parse_ps(text, &only).len(), 1);
    }

    #[test]
    fn lsof_field_output() {
        assert_eq!(parse_lsof_cwd("p7301\nfcwd\nn/Users/me/code/app\n"), Some("/Users/me/code/app".into()));
        assert_eq!(parse_lsof_cwd("p7301\n"), None);
        assert_eq!(parse_lsof_cwd(""), None);
    }

    #[cfg(unix)]
    #[test]
    fn ps_finds_this_process_in_its_own_group() {
        // SAFETY: getpgrp cannot fail.
        let pgid = unsafe { libc::getpgrp() };
        let wanted: HashSet<i32> = [pgid].into_iter().collect();
        let table = scan_ps(&wanted).expect("ps runs");
        let me = std::process::id();
        let group = table.group(pgid);
        assert!(group.iter().any(|p| p.pid == me), "{me} not in {group:?}");
        assert!(group.iter().all(|p| !p.name.is_empty() && !p.argv.is_empty()), "{group:?}");
    }

    #[cfg(target_os = "linux")]
    #[test]
    fn finds_this_process_in_its_own_group() {
        // SAFETY: getpgrp cannot fail.
        let pgid = unsafe { libc::getpgrp() };
        let table = scan(&[pgid].into_iter().collect()).unwrap();
        let me = std::process::id();
        assert!(table.group(pgid).iter().any(|p| p.pid == me));
    }
}
