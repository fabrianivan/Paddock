//! Foreground process inspection.
//!
//! Every pane's terminal has a foreground process group: the job that
//! currently owns the keyboard. Looking at it tells the daemon whether the
//! shell is sitting at its prompt and, if not, which program is running.
//! That is how an agent CLI is recognised without any cooperation from it.
//!
//! * Linux: read from `/proc`.
//! * Other Unix (macOS, BSD): one `ps` call per scan. Not exercised by the
//!   test suite, which runs on Linux.
//! * Windows: not implemented. Panes there rely on `agent.start`, the status
//!   protocol and screen rules.

use paddock_proto::ProcessInfo;
use std::collections::{HashMap, HashSet};

/// The members of the process groups that were asked about.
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

#[cfg(target_os = "linux")]
pub fn scan(pgids: &HashSet<i32>) -> Option<Table> {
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

#[cfg(all(unix, not(target_os = "linux")))]
pub fn scan(pgids: &HashSet<i32>) -> Option<Table> {
    let output = std::process::Command::new("ps").args(["-axo", "pid=,pgid=,args="]).output().ok()?;
    let text = String::from_utf8_lossy(&output.stdout);
    let mut groups: HashMap<i32, Vec<ProcessInfo>> = HashMap::new();
    for line in text.lines() {
        let mut parts = line.split_whitespace();
        let Some(pid) = parts.next().and_then(|s| s.parse::<u32>().ok()) else { continue };
        let Some(pgrp) = parts.next().and_then(|s| s.parse::<i32>().ok()) else { continue };
        if !pgids.contains(&pgrp) {
            continue;
        }
        let argv: Vec<String> = parts.map(str::to_string).collect();
        let name = argv
            .first()
            .map(|a| a.trim_start_matches('-').rsplit('/').next().unwrap_or(a).to_string())
            .unwrap_or_default();
        groups.entry(pgrp).or_default().push(ProcessInfo { pid, name, argv });
    }
    Some(Table { groups })
}

#[cfg(not(unix))]
pub fn scan(_pgids: &HashSet<i32>) -> Option<Table> {
    None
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

/// Current working directory of a process. Linux only.
#[cfg(target_os = "linux")]
pub fn cwd(pid: u32) -> Option<std::path::PathBuf> {
    std::fs::read_link(format!("/proc/{pid}/cwd")).ok().filter(|p| p.is_dir())
}

#[cfg(not(target_os = "linux"))]
pub fn cwd(_pid: u32) -> Option<std::path::PathBuf> {
    None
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
