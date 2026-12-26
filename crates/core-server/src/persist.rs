//! Remembering the workspaces across restarts of the daemon.
//!
//! Detaching the UI costs nothing, because the daemon keeps running. When the
//! daemon itself stops (a reboot, a crash, an upgrade) its processes are
//! gone, but the arrangement need not be: which sessions and workspaces were
//! open, their tabs, how the panes were split, what each pane was called and
//! which directory it was in. That is written to
//! `<state dir>/workspaces.json` a moment after every change and read back
//! when the daemon starts. Panes come back as fresh shells in the same
//! directories; `restore` in `config.json` can also start agents and
//! commands again.

use crate::handlers::{self, ExportCwd, NewWorkspace};
use crate::shared::Shared;
use paddock_proto::{LayoutSpec, PaneSpec, WorktreeInfo};
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::atomic::Ordering;
use std::sync::mpsc::{Receiver, RecvTimeoutError};
use std::sync::{Arc, Mutex};
use std::time::Duration;

const VERSION: u32 = 1;
const FILE: &str = "workspaces.json";

/// Wait this long after a change before writing, so a burst of changes
/// (a layout opening six panes) becomes one write.
const DEBOUNCE: Duration = Duration::from_millis(400);

/// Without any change, look again this often. It picks up shells that have
/// moved to another directory, which is not an event.
const REFRESH: Duration = Duration::from_secs(30);

#[derive(Serialize, Deserialize, Debug, Clone, PartialEq)]
pub struct Saved {
    pub version: u32,
    pub saved_at_ms: u64,
    /// Index into `sessions` of the session that was in front.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_session: Option<usize>,
    pub sessions: Vec<SavedSession>,
}

#[derive(Serialize, Deserialize, Debug, Clone, PartialEq)]
pub struct SavedSession {
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_workspace: Option<usize>,
    pub workspaces: Vec<SavedWorkspace>,
}

#[derive(Serialize, Deserialize, Debug, Clone, PartialEq)]
pub struct SavedWorkspace {
    pub name: String,
    pub path: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worktree: Option<WorktreeInfo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_tab: Option<usize>,
    pub layout: LayoutSpec,
}

pub fn file(shared: &Shared) -> PathBuf {
    shared.state_dir.join(FILE)
}

/// What is open right now.
pub fn snapshot(shared: &Arc<Shared>) -> Saved {
    // Asking where a shell is can mean running a program (`lsof` on macOS),
    // so do it without holding the tree lock.
    let shells: Vec<_> = {
        let core = shared.core.lock().unwrap();
        core.panes.values().filter(|p| p.meta.lock().unwrap().is_shell && p.is_alive()).cloned().collect()
    };
    let live: HashMap<String, PathBuf> = shells.iter().map(|p| (p.id.clone(), handlers::live_cwd(p))).collect();

    let core = shared.core.lock().unwrap();
    let dirs = ExportCwd { live: Some(&live), keep_outside: true };
    let sessions = core
        .sessions
        .iter()
        .enumerate()
        .map(|(si, session)| SavedSession {
            name: session.name.clone(),
            active_workspace: session
                .active_workspace
                .as_ref()
                .and_then(|id| session.workspaces.iter().position(|w| &w.id == id)),
            workspaces: session
                .workspaces
                .iter()
                .enumerate()
                .map(|(wi, w)| {
                    let mut layout = handlers::export_workspace(&core, si, wi, &dirs);
                    layout.description = None;
                    SavedWorkspace {
                        name: w.name.clone(),
                        path: w.path.to_string_lossy().into_owned(),
                        worktree: w.worktree.clone(),
                        active_tab: w.active_tab.as_ref().and_then(|id| w.tabs.iter().position(|t| &t.id == id)),
                        layout,
                    }
                })
                .collect(),
        })
        .collect();
    Saved {
        version: VERSION,
        saved_at_ms: paddock_proto::now_ms(),
        active_session: core.active_session.as_ref().and_then(|id| core.sessions.iter().position(|s| &s.id == id)),
        sessions,
    }
}

/// Text of the last write, without the timestamp, to skip writes that would
/// change nothing.
static LAST: Mutex<Option<String>> = Mutex::new(None);

fn comparable(saved: &Saved) -> String {
    let mut copy = saved.clone();
    copy.saved_at_ms = 0;
    serde_json::to_string(&copy).unwrap_or_default()
}

/// Writes the snapshot if it differs from what is on disk. The file is
/// replaced in one step, so a crash mid-write cannot leave half a file.
pub fn save_now(shared: &Arc<Shared>) {
    if !shared.config().loaded.config.restore.enabled {
        return;
    }
    let saved = snapshot(shared);
    let key = comparable(&saved);
    let mut last = LAST.lock().unwrap();
    if last.as_deref() == Some(key.as_str()) {
        return;
    }
    let path = file(shared);
    let tmp = path.with_extension("json.tmp");
    let Ok(mut text) = serde_json::to_string_pretty(&saved) else { return };
    text.push('\n');
    let written = std::fs::create_dir_all(&shared.state_dir)
        .and_then(|_| std::fs::write(&tmp, text))
        .and_then(|_| std::fs::rename(&tmp, &path));
    match written {
        Ok(()) => *last = Some(key),
        Err(e) => eprintln!("restore: cannot write {}: {e}", path.display()),
    }
}

/// Removes the saved arrangement (`server.shutdown` with `forget`).
pub fn forget(shared: &Shared) {
    let path = file(shared);
    match std::fs::remove_file(&path) {
        Ok(()) => eprintln!("restore: forgot the saved workspaces"),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => eprintln!("restore: cannot remove {}: {e}", path.display()),
    }
}

/// The saving thread: sleeps until something changed, waits for the burst to
/// end, writes.
pub fn run(shared: Arc<Shared>, changes: Receiver<()>) {
    loop {
        match changes.recv_timeout(REFRESH) {
            Ok(()) => {
                // Debounce: keep waiting while changes keep coming.
                loop {
                    match changes.recv_timeout(DEBOUNCE) {
                        Ok(()) => continue,
                        Err(RecvTimeoutError::Timeout) => break,
                        Err(RecvTimeoutError::Disconnected) => return,
                    }
                }
            }
            Err(RecvTimeoutError::Timeout) => {}
            Err(RecvTimeoutError::Disconnected) => return,
        }
        // While stopping, panes close one after another. That is not the
        // user closing them, so it must not be saved; `stop` saved already.
        if shared.shutting_down.load(Ordering::Relaxed) {
            return;
        }
        save_now(&shared);
    }
}

/// Drops what the settings say should not come back by itself.
fn filter(spec: &mut PaneSpec, agents: bool, commands: bool) {
    match spec {
        PaneSpec::Pane { command, agent, .. } => {
            if !agents {
                *agent = None;
            }
            // An agent is started by typing into the pane's shell, so a pane
            // that gets its agent back is a shell pane.
            if !commands || agent.is_some() {
                *command = None;
            }
        }
        PaneSpec::Split { first, second, .. } => {
            filter(first, agents, commands);
            filter(second, agents, commands);
        }
    }
}

fn read(path: &Path) -> Option<Saved> {
    let text = match std::fs::read_to_string(path) {
        Ok(text) => text,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return None,
        Err(e) => {
            eprintln!("restore: cannot read {}: {e}", path.display());
            return None;
        }
    };
    match serde_json::from_str::<Saved>(&text) {
        Ok(saved) if saved.version == VERSION => Some(saved),
        Ok(saved) => {
            eprintln!("restore: {} is version {}, this daemon reads {VERSION}; ignored", path.display(), saved.version);
            None
        }
        Err(e) => {
            eprintln!("restore: {} is not readable ({e}); ignored", path.display());
            None
        }
    }
}

/// Reopens what was saved. Called once, before the first client connects.
/// Returns how many workspaces came back.
pub fn restore(shared: &Arc<Shared>) -> usize {
    let cfg = shared.config();
    let settings = cfg.loaded.config.restore.clone();
    if !settings.enabled {
        return 0;
    }
    let Some(saved) = read(&file(shared)) else { return 0 };
    let mut restored = 0;
    let mut front: Option<(String, Option<String>)> = None;

    for (si, session) in saved.sessions.iter().enumerate() {
        // The daemon starts with one session, `main`. Any other is created.
        let session_id = {
            let mut core = shared.core.lock().unwrap();
            let index = match core.sessions.iter().position(|s| s.name == session.name) {
                Some(index) => Some(index),
                None => core.add_session(Some(session.name.clone())).ok(),
            };
            index.map(|i| core.sessions[i].id.clone())
        };
        let Some(session_id) = session_id else { continue };
        let mut ids: Vec<Option<String>> = Vec::new();

        for workspace in &session.workspaces {
            let path = PathBuf::from(&workspace.path);
            if !path.is_dir() {
                eprintln!("restore: skipped workspace `{}`: {} is gone", workspace.name, path.display());
                ids.push(None);
                continue;
            }
            let mut spec = workspace.layout.clone();
            for tab in &mut spec.tabs {
                filter(&mut tab.root, settings.agents, settings.commands);
            }
            if spec.tabs.is_empty() {
                ids.push(None);
                continue;
            }
            let opened = handlers::open_workspace(
                shared,
                NewWorkspace {
                    session: Some(session_id.clone()),
                    name: Some(workspace.name.clone()),
                    path,
                    worktree: workspace.worktree.clone(),
                    layout: None,
                    spec: Some(spec),
                    focus: false,
                },
            );
            match opened {
                Ok(info) => {
                    restored += 1;
                    // Bring the tab that was in front back to the front.
                    if let Some(tab) = workspace.active_tab.and_then(|i| info.tabs.get(i)) {
                        let mut core = shared.core.lock().unwrap();
                        if let Ok((s, w)) = core.workspace_pos(Some(&info.id)) {
                            core.sessions[s].workspaces[w].active_tab = Some(tab.id.clone());
                        }
                    }
                    ids.push(Some(info.id));
                }
                Err(e) => {
                    eprintln!("restore: could not reopen workspace `{}`: {e}", workspace.name);
                    ids.push(None);
                }
            }
        }

        let active = session.active_workspace.and_then(|i| ids.get(i).cloned().flatten());
        if let Some(active) = &active {
            let mut core = shared.core.lock().unwrap();
            if let Some(s) = core.sessions.iter_mut().find(|s| s.id == session_id) {
                s.active_workspace = Some(active.clone());
            }
        }
        if saved.active_session == Some(si) {
            front = Some((session_id, active));
        }
    }

    if let Some((session_id, _)) = front {
        shared.core.lock().unwrap().active_session = Some(session_id);
    }
    if restored > 0 {
        shared.touch("workspaces.restored");
        eprintln!("restore: reopened {restored} workspace(s) from {}", file(shared).display());
    }
    restored
}

#[cfg(test)]
mod tests {
    use super::*;
    use paddock_proto::{AgentSpec, Direction, TabSpec};
    use std::collections::BTreeMap;

    fn pane(command: Option<Vec<&str>>, agent: Option<&str>) -> PaneSpec {
        PaneSpec::Pane {
            command: command.map(|c| c.into_iter().map(String::from).collect()),
            cwd: None,
            title: None,
            agent: agent.map(|kind| AgentSpec { kind: kind.into(), name: Some("helper".into()), args: Vec::new() }),
            env: BTreeMap::new(),
        }
    }

    fn parts(spec: &PaneSpec) -> Vec<(bool, bool)> {
        match spec {
            PaneSpec::Pane { command, agent, .. } => vec![(command.is_some(), agent.is_some())],
            PaneSpec::Split { first, second, .. } => [parts(first), parts(second)].concat(),
        }
    }

    #[test]
    fn by_default_everything_comes_back_as_a_shell() {
        let mut spec = PaneSpec::Split {
            direction: Direction::Right,
            ratio: Some(0.5),
            first: Box::new(pane(Some(vec!["npm", "run", "dev"]), None)),
            second: Box::new(pane(None, Some("claude"))),
        };
        let original = spec.clone();
        filter(&mut spec, false, false);
        assert_eq!(parts(&spec), vec![(false, false), (false, false)]);

        let mut spec = original.clone();
        filter(&mut spec, true, true);
        assert_eq!(parts(&spec), vec![(true, false), (false, true)]);

        // An agent pane that was started with its own command becomes a
        // shell pane with the agent, never both.
        let mut both = pane(Some(vec!["claude"]), Some("claude"));
        filter(&mut both, true, true);
        assert_eq!(parts(&both), vec![(false, true)]);
    }

    #[test]
    fn the_file_format_round_trips() {
        let saved = Saved {
            version: VERSION,
            saved_at_ms: 1,
            active_session: Some(0),
            sessions: vec![SavedSession {
                name: "main".into(),
                active_workspace: Some(0),
                workspaces: vec![SavedWorkspace {
                    name: "app".into(),
                    path: "/code/app".into(),
                    worktree: None,
                    active_tab: Some(1),
                    layout: LayoutSpec {
                        description: None,
                        tabs: vec![TabSpec { name: "Agents".into(), root: pane(None, None) }],
                    },
                }],
            }],
        };
        let text = serde_json::to_string_pretty(&saved).unwrap();
        assert_eq!(serde_json::from_str::<Saved>(&text).unwrap(), saved);
        // Fields added later must not break older files.
        let minimal = r#"{"version":1,"saved_at_ms":0,"sessions":[{"name":"main","workspaces":[]}]}"#;
        assert_eq!(serde_json::from_str::<Saved>(minimal).unwrap().sessions[0].workspaces.len(), 0);
    }
}
