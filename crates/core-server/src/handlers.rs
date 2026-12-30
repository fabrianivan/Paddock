//! The JSON-RPC methods.
//!
//! Pattern for every handler: take the core lock briefly to resolve targets
//! and allocate ids, release it, do the slow part (start a process, run git,
//! wait), take it again to record the result, then announce the change.

use crate::core::{AgentReg, Core, Tab, Workspace};
use crate::detect;
use crate::git;
use crate::pane::{self, Pane, SpawnSpec, DEFAULT_COLS, DEFAULT_ROWS};
use crate::procinfo;
use crate::shared::Shared;
use paddock_proto::osc::StatusReport;
use paddock_proto::*;
use serde_json::Value;
use std::collections::{BTreeMap, HashMap};
use std::path::{Path, PathBuf};
use std::sync::atomic::Ordering;
use std::sync::Arc;
use std::time::{Duration, Instant};

pub type Res<T> = Result<T, RpcError>;

/// Methods that may block for a long time. The server runs them on their
/// own thread so the connection stays responsive.
pub const BLOCKING: &[&str] = &[
    AgentPrompt::NAME,
    AgentWait::NAME,
    AgentStart::NAME,
    PaneWaitOutput::NAME,
    WorkspaceCreate::NAME,
    WorktreeCreate::NAME,
    WorktreeRemove::NAME,
    WorkspaceClose::NAME,
    LayoutApply::NAME,
];

fn run<M: Method>(params: Value, f: impl FnOnce(M::Params) -> Res<M::Result>) -> Res<Value> {
    let params = if params.is_null() { Value::Object(Default::default()) } else { params };
    let params: M::Params =
        serde_json::from_value(params).map_err(|e| RpcError::invalid_params(format!("{}: {e}", M::NAME)))?;
    let result = f(params)?;
    serde_json::to_value(result).map_err(|e| RpcError::internal(e.to_string()))
}

/// Routes one request to its handler. `events.subscribe` is handled by the
/// connection itself and never reaches this function.
pub fn dispatch(shared: &Arc<Shared>, method: &str, params: Value) -> Res<Value> {
    let s = shared;
    match method {
        Ping::NAME => run::<Ping>(params, |_| Ok(ping(s))),
        ServerInfoMethod::NAME => run::<ServerInfoMethod>(params, |_| Ok(server_info(s))),
        ServerShutdown::NAME => run::<ServerShutdown>(params, |p| shutdown(s, p)),
        ServerReloadConfig::NAME => run::<ServerReloadConfig>(params, |_| Ok(reload_config(s))),
        ApiSchema::NAME => run::<ApiSchema>(params, |_| Ok(paddock_proto::schema::openrpc())),
        TreeGet::NAME => run::<TreeGet>(params, |_| Ok(s.core.lock().unwrap().tree())),
        FocusSet::NAME => run::<FocusSet>(params, |p| focus_set(s, p)),

        SessionCreate::NAME => run::<SessionCreate>(params, |p| session_create(s, p)),
        SessionList::NAME => run::<SessionList>(params, |_| {
            let core = s.core.lock().unwrap();
            Ok(SessionListResult { sessions: (0..core.sessions.len()).map(|i| core.session_info(i)).collect() })
        }),
        SessionGet::NAME => run::<SessionGet>(params, |p| {
            let core = s.core.lock().unwrap();
            let si = core.session_index(Some(&p.session))?;
            Ok(core.session_info(si))
        }),
        SessionRename::NAME => run::<SessionRename>(params, |p| session_rename(s, p)),
        SessionClose::NAME => run::<SessionClose>(params, |p| session_close(s, p)),

        WorkspaceCreate::NAME => run::<WorkspaceCreate>(params, |p| workspace_create(s, p)),
        WorkspaceList::NAME => run::<WorkspaceList>(params, |p| {
            let core = s.core.lock().unwrap();
            let sessions: Vec<usize> = match &p.session {
                Some(key) => vec![core.session_index(Some(key))?],
                None => (0..core.sessions.len()).collect(),
            };
            let workspaces = sessions
                .into_iter()
                .flat_map(|si| (0..core.sessions[si].workspaces.len()).map(move |wi| (si, wi)))
                .map(|(si, wi)| core.workspace_info(si, wi))
                .collect();
            Ok(WorkspaceListResult { workspaces })
        }),
        WorkspaceGet::NAME => run::<WorkspaceGet>(params, |p| {
            let core = s.core.lock().unwrap();
            let (si, wi) = core.workspace_pos(Some(&p.workspace))?;
            Ok(core.workspace_info(si, wi))
        }),
        WorkspaceRename::NAME => run::<WorkspaceRename>(params, |p| workspace_rename(s, p)),
        WorkspaceClose::NAME => run::<WorkspaceClose>(params, |p| workspace_close(s, p)),

        WorktreeCreate::NAME => run::<WorktreeCreate>(params, |p| worktree_create(s, p)),
        WorktreeList::NAME => run::<WorktreeList>(params, |p| worktree_list(s, p)),
        WorktreeRemove::NAME => run::<WorktreeRemove>(params, |p| worktree_remove(s, p)),

        TabCreate::NAME => run::<TabCreate>(params, |p| tab_create(s, p)),
        TabList::NAME => run::<TabList>(params, |p| {
            let core = s.core.lock().unwrap();
            let mut tabs = Vec::new();
            for (si, session) in core.sessions.iter().enumerate() {
                for (wi, w) in session.workspaces.iter().enumerate() {
                    if p.workspace.as_ref().is_some_and(|key| *key != w.id && *key != w.name) {
                        continue;
                    }
                    tabs.extend((0..w.tabs.len()).map(|ti| core.tab_info((si, wi, ti))));
                }
            }
            Ok(TabListResult { tabs })
        }),
        TabGet::NAME => run::<TabGet>(params, |p| {
            let core = s.core.lock().unwrap();
            let pos = core.tab_pos(Some(&p.tab))?;
            Ok(core.tab_info(pos))
        }),
        TabRename::NAME => run::<TabRename>(params, |p| tab_rename(s, p)),
        TabClose::NAME => run::<TabClose>(params, |p| tab_close(s, p)),

        PaneSplit::NAME => run::<PaneSplit>(params, |p| pane_split(s, p)),
        PaneList::NAME => run::<PaneList>(params, |p| pane_list(s, p)),
        PaneGet::NAME => run::<PaneGet>(params, |p| {
            let core = s.core.lock().unwrap();
            let pane = core.pane(p.pane.as_deref())?;
            Ok(core.pane_info(&pane))
        }),
        PaneClose::NAME => run::<PaneClose>(params, |p| {
            let id = s.core.lock().unwrap().pane(p.pane.as_deref())?.id.clone();
            close_pane(s, &id);
            Ok(CloseResult { closed_panes: 1 })
        }),
        PaneResize::NAME => run::<PaneResize>(params, |p| {
            let pane = s.core.lock().unwrap().pane(Some(&p.pane))?;
            pane.resize(s, p.rows, p.cols)?;
            Ok(Empty {})
        }),
        PaneAdjust::NAME => run::<PaneAdjust>(params, |p| pane_adjust(s, p)),
        PaneRename::NAME => run::<PaneRename>(params, |p| {
            let (pane, info) = {
                let core = s.core.lock().unwrap();
                let pane = core.pane(p.pane.as_deref())?;
                {
                    let mut meta = pane.meta.lock().unwrap();
                    meta.title = p.title.trim().to_string();
                    meta.title_fixed = !meta.title.is_empty();
                }
                let info = core.pane_info(&pane);
                (pane, info)
            };
            let _ = pane;
            s.touch("pane.renamed");
            Ok(info)
        }),
        PaneSendText::NAME => run::<PaneSendText>(params, |p| {
            let pane = s.core.lock().unwrap().pane(p.pane.as_deref())?;
            let paste = p.paste.unwrap_or_else(|| pane.bracketed_paste() && p.text.contains('\n'));
            let mut bytes = if paste { keys::bracketed_paste(&p.text) } else { p.text.into_bytes() };
            if p.enter {
                bytes.push(b'\r');
                pane.mark_baseline();
            }
            Ok(WriteResult { bytes: pane.write(s, &bytes)? })
        }),
        PaneSendKeys::NAME => run::<PaneSendKeys>(params, |p| {
            let pane = s.core.lock().unwrap().pane(p.pane.as_deref())?;
            Ok(WriteResult { bytes: pane.write(s, &keys::encode_keys(&p.keys))? })
        }),
        PaneWrite::NAME => run::<PaneWrite>(params, |p| pane_write(s, p)),
        PaneRun::NAME => run::<PaneRun>(params, |p| {
            let pane = s.core.lock().unwrap().pane(p.pane.as_deref())?;
            let mut bytes = p.command.into_bytes();
            bytes.push(b'\r');
            pane.mark_baseline();
            Ok(WriteResult { bytes: pane.write(s, &bytes)? })
        }),
        PaneRead::NAME => run::<PaneRead>(params, |p| {
            let pane = s.core.lock().unwrap().pane(p.pane.as_deref())?;
            Ok(read(&pane, p.lines, p.source))
        }),
        PaneSnapshotMethod::NAME => run::<PaneSnapshotMethod>(params, |p| {
            let pane = s.core.lock().unwrap().pane(Some(&p.pane))?;
            Ok(pane.snapshot(p.scrollback.unwrap_or(0)))
        }),
        PaneWaitOutput::NAME => run::<PaneWaitOutput>(params, |p| pane_wait_output(s, p)),
        PaneReportState::NAME => run::<PaneReportState>(params, |p| pane_report_state(s, p)),
        PaneClearState::NAME => run::<PaneClearState>(params, |p| {
            let pane = s.core.lock().unwrap().pane(p.pane.as_deref())?;
            pane.detect.lock().unwrap().apply_report(StatusReport::Clear, StateSource::Report);
            detect::tick(s);
            let state = pane.detect.lock().unwrap().state.clone();
            Ok(state)
        }),

        LayoutList::NAME => run::<LayoutList>(params, |_| {
            Ok(LayoutListResult { layouts: s.config().loaded.layouts.keys().cloned().collect() })
        }),
        LayoutExport::NAME => run::<LayoutExport>(params, |p| layout_export(s, &p.workspace)),
        LayoutSave::NAME => run::<LayoutSave>(params, |p| layout_save(s, p)),
        LayoutApply::NAME => run::<LayoutApply>(params, |p| layout_apply(s, p)),

        AgentStart::NAME => run::<AgentStart>(params, |p| agent_start(s, p)),
        AgentList::NAME => run::<AgentList>(params, |p| {
            let core = s.core.lock().unwrap();
            let session = p.session.as_deref().map(|k| core.session_index(Some(k))).transpose()?;
            let workspace = p.workspace.as_deref().map(|k| core.workspace_pos(Some(k))).transpose()?;
            let agents = core
                .agent_entries()
                .into_iter()
                .filter(|a| session.is_none_or(|si| core.sessions[si].id == a.session))
                .filter(|a| workspace.is_none_or(|(si, wi)| core.sessions[si].workspaces[wi].id == a.workspace))
                .collect();
            Ok(AgentListResult { agents })
        }),
        AgentGet::NAME => run::<AgentGet>(params, |p| agent_entry(s, &p.agent)),
        AgentPrompt::NAME => run::<AgentPrompt>(params, |p| agent_prompt(s, p)),
        AgentRead::NAME => run::<AgentRead>(params, |p| {
            let pane = s.core.lock().unwrap().agent_pane(&p.agent)?;
            Ok(read(&pane, p.lines, p.source))
        }),
        AgentWait::NAME => run::<AgentWait>(params, |p| {
            let pane = s.core.lock().unwrap().agent_pane(&p.agent)?;
            let start_work = pane.detect.lock().unwrap().work_count;
            Ok(wait_for(s, &pane, &p.agent, &p.until, p.timeout_ms, start_work))
        }),
        AgentSendKeys::NAME => run::<AgentSendKeys>(params, |p| {
            let pane = s.core.lock().unwrap().agent_pane(&p.agent)?;
            pane.detect.lock().unwrap().ack();
            Ok(WriteResult { bytes: pane.write(s, &keys::encode_keys(&p.keys))? })
        }),
        AgentStop::NAME => run::<AgentStop>(params, |p| {
            let entry = agent_entry(s, &p.agent)?;
            if p.kill {
                close_pane(s, &entry.pane);
            } else {
                let pane = s.core.lock().unwrap().agent_pane(&p.agent)?;
                pane.write(s, &[0x03])?;
            }
            Ok(entry)
        }),
        AgentRename::NAME => run::<AgentRename>(params, |p| agent_rename(s, p)),
        AgentExplainMethod::NAME => run::<AgentExplainMethod>(params, |p| agent_explain(s, &p.agent)),

        other => Err(RpcError::new(ErrorKind::MethodNotFound, format!("unknown method `{other}`"))),
    }
}

// ---------------------------------------------------------------------------
// server
// ---------------------------------------------------------------------------

fn ping(shared: &Shared) -> PingResult {
    PingResult {
        pong: true,
        version: env!("CARGO_PKG_VERSION").into(),
        protocol: PROTOCOL_VERSION,
        pid: std::process::id(),
        uptime_ms: shared.uptime_ms(),
    }
}

fn server_info(shared: &Shared) -> ServerInfo {
    let core = shared.core.lock().unwrap();
    let workspaces: usize = core.sessions.iter().map(|s| s.workspaces.len()).sum();
    let tabs: usize = core.sessions.iter().flat_map(|s| s.workspaces.iter()).map(|w| w.tabs.len()).sum();
    ServerInfo {
        version: env!("CARGO_PKG_VERSION").into(),
        protocol: PROTOCOL_VERSION,
        pid: std::process::id(),
        socket: shared.socket.clone(),
        config_dir: shared.config_dir.to_string_lossy().into_owned(),
        state_dir: shared.state_dir.to_string_lossy().into_owned(),
        started_at_ms: shared.started_at_ms,
        sessions: core.sessions.len() as u32,
        workspaces: workspaces as u32,
        tabs: tabs as u32,
        panes: core.panes.len() as u32,
        agents: core.agents.len() as u32,
        subscribers: shared.hub.subscriber_count() as u32,
        ui_clients: shared.hub.ui_clients() as u32,
    }
}

fn shutdown(shared: &Arc<Shared>, params: ShutdownParams) -> Res<Empty> {
    let alive = shared.core.lock().unwrap().panes.values().filter(|p| p.is_alive()).count();
    if alive > 0 && !params.force {
        return Err(RpcError::invalid_state(format!(
            "{alive} pane(s) are still running and would be ended; pass force to stop anyway"
        )));
    }
    if params.forget {
        shared.forget_on_stop.store(true, Ordering::Relaxed);
    }
    let shared = shared.clone();
    std::thread::spawn(move || {
        // Let the response reach the caller first.
        std::thread::sleep(Duration::from_millis(100));
        crate::stop(&shared, 0);
    });
    Ok(Empty {})
}

pub fn reload_config(shared: &Arc<Shared>) -> ReloadConfigResult {
    let previous = shared.config();
    let mut warnings = Vec::new();
    if let Err(e) = paddock_config::init_dir(&shared.config_dir) {
        warnings.push(format!("{}: {e}", shared.config_dir.display()));
    }
    let loaded = paddock_config::load(&shared.config_dir, Some(&previous.loaded));
    warnings.extend(loaded.warnings.iter().cloned());
    shared.set_config(loaded);
    shared.emit(Event::ConfigReloaded { warnings: warnings.clone() });
    shared.kick();
    ReloadConfigResult { warnings }
}

fn focus_set(shared: &Arc<Shared>, p: FocusParams) -> Res<Focus> {
    let focus = {
        let mut core = shared.core.lock().unwrap();
        let before = core.focus();
        if let Some(pane_id) = &p.pane {
            let pane = core.pane(Some(pane_id))?;
            let pos = core.pane_tab_pos(&pane.id).ok_or_else(|| RpcError::not_found("pane", pane_id))?;
            core.tab_mut(pos).focused_pane = Some(pane.id.clone());
            core.focus_tab(pos);
        } else if let Some(tab) = &p.tab {
            let pos = core.tab_pos(Some(tab))?;
            core.focus_tab(pos);
        } else if let Some(workspace) = &p.workspace {
            let (si, wi) = core.workspace_pos(Some(workspace))?;
            let id = core.sessions[si].workspaces[wi].id.clone();
            core.active_session = Some(core.sessions[si].id.clone());
            core.sessions[si].active_workspace = Some(id);
        } else if let Some(session) = &p.session {
            let si = core.session_index(Some(session))?;
            core.active_session = Some(core.sessions[si].id.clone());
        } else {
            return Err(RpcError::invalid_params("give one of session, workspace, tab, pane"));
        }
        let focus = core.focus();
        // Whatever is now in front of the user counts as seen.
        if let Some(tab) = &focus.tab {
            if let Ok(pos) = core.tab_pos(Some(tab)) {
                for id in &core.tab(pos).panes {
                    if let Some(pane) = core.panes.get(id) {
                        pane.detect.lock().unwrap().ack();
                    }
                }
            }
        }
        if focus == before {
            drop(core);
            shared.kick();
            return Ok(focus);
        }
        core.rev += 1;
        focus
    };
    shared.emit(Event::FocusChanged { focus: focus.clone() });
    shared.kick();
    Ok(focus)
}

// ---------------------------------------------------------------------------
// session
// ---------------------------------------------------------------------------

fn session_create(shared: &Arc<Shared>, p: SessionCreateParams) -> Res<SessionInfo> {
    let info = {
        let mut core = shared.core.lock().unwrap();
        let si = core.add_session(p.name)?;
        core.session_info(si)
    };
    shared.touch("session.created");
    Ok(info)
}

fn session_rename(shared: &Arc<Shared>, p: SessionRenameParams) -> Res<SessionInfo> {
    let name = p.name.trim().to_string();
    if name.is_empty() {
        return Err(RpcError::invalid_params("the name is empty"));
    }
    let info = {
        let mut core = shared.core.lock().unwrap();
        let si = core.session_index(Some(&p.session))?;
        if core.sessions.iter().enumerate().any(|(i, s)| i != si && s.name == name) {
            return Err(RpcError::new(ErrorKind::AlreadyExists, format!("session name taken: {name}")));
        }
        core.sessions[si].name = name;
        core.session_info(si)
    };
    shared.touch("session.renamed");
    Ok(info)
}

fn session_close(shared: &Arc<Shared>, p: SessionRef) -> Res<CloseResult> {
    let panes: Vec<String> = {
        let core = shared.core.lock().unwrap();
        let si = core.session_index(Some(&p.session))?;
        core.sessions[si].workspaces.iter().flat_map(|w| w.tabs.iter()).flat_map(|t| t.panes.iter().cloned()).collect()
    };
    let closed = close_panes(shared, &panes);
    {
        let mut core = shared.core.lock().unwrap();
        if let Ok(si) = core.session_index(Some(&p.session)) {
            let removed = core.sessions.remove(si);
            if core.active_session.as_deref() == Some(removed.id.as_str()) {
                core.active_session = core.sessions.first().map(|s| s.id.clone());
            }
        }
        if core.sessions.is_empty() {
            let _ = core.add_session(Some("main".into()));
        }
    }
    shared.touch("session.closed");
    Ok(CloseResult { closed_panes: closed })
}

// ---------------------------------------------------------------------------
// panes: creation and removal
// ---------------------------------------------------------------------------

/// Removes a pane from the hierarchy and ends its process.
pub fn close_pane(shared: &Arc<Shared>, pane_id: &str) -> bool {
    close_panes(shared, &[pane_id.to_string()]) > 0
}

fn close_panes(shared: &Arc<Shared>, pane_ids: &[String]) -> u32 {
    let mut closed = Vec::new();
    {
        let mut core = shared.core.lock().unwrap();
        for id in pane_ids {
            if let Some(pane) = core.detach_pane(id) {
                closed.push(pane);
            }
        }
    }
    for pane in &closed {
        let (tab, workspace, session) = {
            let meta = pane.meta.lock().unwrap();
            (meta.tab.clone(), meta.workspace.clone(), meta.session.clone())
        };
        pane.close();
        shared.emit(Event::PaneClosed { pane: pane.id.clone(), tab, workspace, session });
    }
    if !closed.is_empty() {
        shared.touch("pane.closed");
    }
    closed.len() as u32
}

fn resolve_dir(text: &str) -> Res<PathBuf> {
    let path = paddock_config::expand_tilde(text);
    let path = if path.is_absolute() { path } else { std::env::current_dir().map(|d| d.join(&path)).unwrap_or(path) };
    let path = path.canonicalize().map_err(|e| RpcError::invalid_params(format!("{}: {e}", path.display())))?;
    if !path.is_dir() {
        return Err(RpcError::invalid_params(format!("not a directory: {}", path.display())));
    }
    Ok(path)
}

/// Where a new pane next to `pane` should start: the directory its program
/// is in right now if that can be read, else where the pane was started.
pub fn live_cwd(pane: &Pane) -> PathBuf {
    let (pid, cwd) = {
        let meta = pane.meta.lock().unwrap();
        (meta.pid, meta.cwd.clone())
    };
    let fg = pane.detect.lock().unwrap().foreground.as_ref().map(|p| p.pid);
    fg.and_then(procinfo::cwd).or_else(|| pid.and_then(procinfo::cwd)).unwrap_or_else(|| PathBuf::from(cwd))
}

fn pane_split(shared: &Arc<Shared>, p: PaneSplitParams) -> Res<PaneInfo> {
    let (target, spec) = {
        let mut core = shared.core.lock().unwrap();
        let target = core.pane(p.pane.as_deref())?;
        let id = core.new_pane_id();
        let meta = target.meta.lock().unwrap();
        // The new pane gets about half of the old one until a UI says otherwise.
        let (rows, cols) = match p.direction {
            Direction::Right => (meta.rows, (meta.cols / 2).max(20)),
            Direction::Down => ((meta.rows / 2).max(5), meta.cols),
        };
        let spec = SpawnSpec {
            id,
            tab: meta.tab.clone(),
            workspace: meta.workspace.clone(),
            session: meta.session.clone(),
            command: p.command.clone(),
            cwd: PathBuf::new(),
            env: p.env.clone(),
            title: p.title.clone(),
            rows,
            cols,
        };
        drop(meta);
        (target, spec)
    };
    let cwd = match &p.cwd {
        Some(dir) => resolve_dir(dir)?,
        None => live_cwd(&target),
    };
    let new_pane = pane::spawn(shared, SpawnSpec { cwd, ..spec })?;
    let info = {
        let mut core = shared.core.lock().unwrap();
        let Some(pos) = core.pane_tab_pos(&target.id) else {
            drop(core);
            new_pane.close();
            return Err(RpcError::not_found("pane", &target.id));
        };
        core.panes.insert(new_pane.id.clone(), new_pane.clone());
        let tab = core.tab_mut(pos);
        tab.panes.push(new_pane.id.clone());
        let ratio = p.ratio.unwrap_or(0.5);
        match &mut tab.layout {
            Some(layout) => {
                layout.split(&target.id, &new_pane.id, p.direction, ratio);
            }
            None => tab.layout = Some(Layout::Pane { pane: new_pane.id.clone() }),
        }
        if p.focus {
            tab.focused_pane = Some(new_pane.id.clone());
        }
        core.pane_info(&new_pane)
    };
    shared.emit(Event::PaneCreated {
        pane: info.id.clone(),
        tab: info.tab.clone(),
        workspace: info.workspace.clone(),
        session: info.session.clone(),
    });
    shared.touch("pane.created");
    Ok(info)
}

fn pane_list(shared: &Arc<Shared>, p: PaneListParams) -> Res<PaneListResult> {
    let core = shared.core.lock().unwrap();
    let tab = p.tab.as_deref().map(|k| core.tab_pos(Some(k))).transpose()?;
    let workspace = p.workspace.as_deref().map(|k| core.workspace_pos(Some(k))).transpose()?;
    let session = p.session.as_deref().map(|k| core.session_index(Some(k))).transpose()?;
    let mut panes = Vec::new();
    for (si, s) in core.sessions.iter().enumerate() {
        if session.is_some_and(|x| x != si) {
            continue;
        }
        for (wi, w) in s.workspaces.iter().enumerate() {
            if workspace.is_some_and(|x| x != (si, wi)) {
                continue;
            }
            for (ti, t) in w.tabs.iter().enumerate() {
                if tab.is_some_and(|x| x != (si, wi, ti)) {
                    continue;
                }
                panes.extend(t.panes.iter().filter_map(|id| core.panes.get(id)).map(|pane| core.pane_info(pane)));
            }
        }
    }
    Ok(PaneListResult { panes })
}

fn pane_adjust(shared: &Arc<Shared>, p: PaneAdjustParams) -> Res<TabInfo> {
    let info = {
        let mut core = shared.core.lock().unwrap();
        let pane = core.pane(p.pane.as_deref())?;
        let pos = core.pane_tab_pos(&pane.id).ok_or_else(|| RpcError::not_found("pane", &pane.id))?;
        let tab = core.tab_mut(pos);
        let changed = tab.layout.as_mut().is_some_and(|l| l.adjust(&pane.id, p.direction, p.delta));
        if !changed {
            return Err(RpcError::invalid_state("the pane is not inside a split in that direction"));
        }
        core.tab_info(pos)
    };
    shared.touch("layout.changed");
    Ok(info)
}

fn pane_write(shared: &Arc<Shared>, p: PaneWriteParams) -> Res<WriteResult> {
    use base64::Engine as _;
    let bytes = base64::engine::general_purpose::STANDARD
        .decode(p.data.as_bytes())
        .map_err(|e| RpcError::invalid_params(format!("data is not base64: {e}")))?;
    let pane = shared.core.lock().unwrap().pane(Some(&p.pane))?;
    let written = pane.write(shared, &bytes)?;
    // Someone is typing here, so they have seen it.
    let mut d = pane.detect.lock().unwrap();
    if d.state.state == AgentState::Done {
        d.ack();
        drop(d);
        shared.kick();
    }
    Ok(WriteResult { bytes: written })
}

fn read(pane: &Pane, lines: Option<u32>, source: ReadSource) -> ReadResult {
    let max = lines.unwrap_or(100).clamp(1, 20_000) as usize;
    let text = pane.read_text(max, source);
    ReadResult { pane: pane.id.clone(), source, lines: text.len() as u32, text: text.join("\n") }
}

fn deadline(timeout_ms: Option<u64>, default_ms: u64) -> Option<Instant> {
    match timeout_ms.unwrap_or(default_ms) {
        0 => None,
        ms => Some(Instant::now() + Duration::from_millis(ms)),
    }
}

fn pane_wait_output(shared: &Arc<Shared>, p: PaneWaitOutputParams) -> Res<WaitOutputResult> {
    let regex = regex::Regex::new(&p.regex).map_err(|e| RpcError::invalid_params(format!("regex: {e}")))?;
    let pane = shared.core.lock().unwrap().pane(p.pane.as_deref())?;
    let baseline = if p.include_existing { None } else { pane.baseline() };
    let mut lines = p.lines.unwrap_or(200).clamp(1, 20_000) as usize;
    if baseline.is_some() {
        // Never look further back than the baseline remembers, or text older
        // than it would pass for new.
        lines = lines.min(crate::pane::BASELINE_LINES);
    }
    let started = Instant::now();
    let limit = deadline(p.timeout_ms, 60_000);
    let matching = |pane: &Pane| -> Vec<String> {
        pane.read_text(lines, ReadSource::RecentUnwrapped).into_iter().filter(|l| regex.is_match(l)).collect()
    };
    // Lines that were on screen before do not count, unless asked. "Before"
    // is the moment the last command was sent to the pane through the API,
    // so `pane.run` followed by this call cannot miss a quick answer. With
    // no such command it is the moment this call started.
    let before: Vec<String> = if p.include_existing {
        Vec::new()
    } else {
        match baseline {
            Some(lines) => lines.into_iter().filter(|l| regex.is_match(l)).collect(),
            None => matching(&pane),
        }
    };
    loop {
        let now = matching(&pane);
        let fresh = if now.len() > before.len() {
            now.last().cloned()
        } else {
            now.iter().rev().find(|l| !before.contains(l)).cloned()
        };
        let done = |matched: bool, timed_out: bool, line: Option<String>| WaitOutputResult {
            pane: pane.id.clone(),
            matched,
            timed_out,
            line,
            elapsed_ms: started.elapsed().as_millis() as u64,
        };
        if let Some(line) = fresh {
            return Ok(done(true, false, Some(line)));
        }
        if !pane.is_alive() {
            return Ok(done(false, false, None));
        }
        let wait = match limit {
            Some(t) if Instant::now() >= t => return Ok(done(false, true, None)),
            Some(t) => t.duration_since(Instant::now()).min(Duration::from_millis(200)),
            None => Duration::from_millis(200),
        };
        shared.wait_pulse(wait);
    }
}

fn pane_report_state(shared: &Arc<Shared>, p: PaneReportStateParams) -> Res<StateInfo> {
    let pane = shared.core.lock().unwrap().pane(p.pane.as_deref())?;
    {
        let mut detect = pane.detect.lock().unwrap();
        detect.apply_report_from(
            StatusReport::Set { state: p.state, agent: p.agent, message: p.message, ttl_ms: p.ttl_ms },
            StateSource::Report,
            p.reporter_pid,
        );
        if let Some(reported) = detect.reported.as_mut().filter(|_| p.until_input) {
            reported.until_typed = Some(pane.typed.load(Ordering::Relaxed));
        }
    }
    detect::tick(shared);
    let state = pane.detect.lock().unwrap().state.clone();
    Ok(state)
}

// ---------------------------------------------------------------------------
// tabs, workspaces, layouts
// ---------------------------------------------------------------------------

struct BuiltTab {
    tab: Tab,
    panes: Vec<Arc<Pane>>,
    agents: Vec<(String, AgentSpec)>,
}

fn build_node(
    shared: &Arc<Shared>,
    node: &PaneSpec,
    ids: (&str, &str, &str),
    root: &Path,
    built: &mut BuiltTab,
) -> Res<Layout> {
    match node {
        PaneSpec::Pane { command, cwd, title, agent, env } => {
            let id = shared.core.lock().unwrap().new_pane_id();
            let dir = match cwd {
                Some(rel) => {
                    let p = paddock_config::expand_tilde(rel);
                    if p.is_absolute() {
                        p
                    } else {
                        root.join(p)
                    }
                }
                None => root.to_path_buf(),
            };
            let pane = pane::spawn(
                shared,
                SpawnSpec {
                    id: id.clone(),
                    session: ids.0.to_string(),
                    workspace: ids.1.to_string(),
                    tab: ids.2.to_string(),
                    command: command.clone(),
                    cwd: dir,
                    env: env.clone(),
                    title: title.clone(),
                    rows: DEFAULT_ROWS,
                    cols: DEFAULT_COLS,
                },
            )?;
            built.tab.panes.push(id.clone());
            built.panes.push(pane);
            if let Some(agent) = agent {
                built.agents.push((id.clone(), agent.clone()));
            }
            Ok(Layout::Pane { pane: id })
        }
        PaneSpec::Split { direction, ratio, first, second } => {
            let first = build_node(shared, first, ids, root, built)?;
            let second = build_node(shared, second, ids, root, built)?;
            Ok(Layout::Split {
                direction: *direction,
                ratio: ratio.unwrap_or(0.5).clamp(0.1, 0.9),
                first: Box::new(first),
                second: Box::new(second),
            })
        }
    }
}

/// Starts the processes for a layout's tabs. Nothing is added to the
/// hierarchy yet; on error everything started so far is closed again.
fn build_tabs(
    shared: &Arc<Shared>,
    spec: &LayoutSpec,
    session: &str,
    workspace: &str,
    root: &Path,
    taken_names: &[String],
) -> Res<Vec<BuiltTab>> {
    let mut built: Vec<BuiltTab> = Vec::new();
    let mut names: Vec<String> = taken_names.to_vec();
    for tab_spec in &spec.tabs {
        let id = shared.core.lock().unwrap().new_tab_id();
        let wanted = tab_spec.name.replace('/', "-");
        let wanted = if wanted.trim().is_empty() { format!("tab-{}", names.len() + 1) } else { wanted };
        let name = if names.contains(&wanted) {
            (2..).map(|i| format!("{wanted}-{i}")).find(|n| !names.contains(n)).expect("unbounded")
        } else {
            wanted
        };
        names.push(name.clone());
        let mut tab = BuiltTab {
            tab: Tab { id: id.clone(), name, layout: None, panes: Vec::new(), focused_pane: None },
            panes: Vec::new(),
            agents: Vec::new(),
        };
        match build_node(shared, &tab_spec.root, (session, workspace, &id), root, &mut tab) {
            Ok(layout) => {
                tab.tab.focused_pane = tab.tab.panes.first().cloned();
                tab.tab.layout = Some(layout);
                built.push(tab);
            }
            Err(e) => {
                for pane in tab.panes.iter().chain(built.iter().flat_map(|b| b.panes.iter())) {
                    pane.close();
                }
                return Err(e);
            }
        }
    }
    Ok(built)
}

fn single_tab(
    name: Option<&str>,
    command: Option<Vec<String>>,
    cwd: Option<String>,
    env: BTreeMap<String, String>,
) -> LayoutSpec {
    LayoutSpec {
        description: None,
        tabs: vec![TabSpec {
            name: name.unwrap_or("").to_string(),
            root: PaneSpec::Pane { command, cwd, title: None, agent: None, env },
        }],
    }
}

/// Registers the panes of freshly built tabs and reports them.
fn announce_built(shared: &Arc<Shared>, session: &str, workspace: &str, built: &[(String, Vec<String>)]) {
    for (tab, panes) in built {
        for pane in panes {
            shared.emit(Event::PaneCreated {
                pane: pane.clone(),
                tab: tab.clone(),
                workspace: workspace.to_string(),
                session: session.to_string(),
            });
        }
    }
}

fn start_layout_agents(shared: &Arc<Shared>, agents: Vec<(String, AgentSpec)>) {
    for (pane_id, spec) in agents {
        let name = spec.name.clone().unwrap_or_else(|| format!("{}-{}", spec.kind, pane_id));
        let result = agent_start(
            shared,
            AgentStartParams {
                name,
                kind: spec.kind.clone(),
                pane: Some(pane_id.clone()),
                from_pane: None,
                split: None,
                args: spec.args.clone(),
                command: None,
                cwd: None,
            },
        );
        if let Err(e) = result {
            eprintln!("layout: could not start agent `{}` in {pane_id}: {e}", spec.kind);
        }
    }
}

fn tab_create(shared: &Arc<Shared>, p: TabCreateParams) -> Res<TabInfo> {
    let (session, workspace, root, names) = {
        let core = shared.core.lock().unwrap();
        let (si, wi) = core.workspace_pos(p.workspace.as_deref())?;
        let w = &core.sessions[si].workspaces[wi];
        (
            core.sessions[si].id.clone(),
            w.id.clone(),
            w.path.clone(),
            w.tabs.iter().map(|t| t.name.clone()).collect::<Vec<_>>(),
        )
    };
    let wanted = match p.name.as_deref().map(str::trim).filter(|n| !n.is_empty()) {
        Some(name) => name.to_string(),
        None => (names.len() + 1..).map(|i| format!("tab-{i}")).find(|n| !names.contains(n)).expect("unbounded"),
    };
    let spec = single_tab(Some(&wanted), p.command, p.cwd, p.env);
    let mut built = build_tabs(shared, &spec, &session, &workspace, &root, &names)?;
    let b = built.remove(0);
    let tab_id = b.tab.id.clone();
    let pane_ids = b.tab.panes.clone();
    let info = {
        let mut core = shared.core.lock().unwrap();
        let Ok((si, wi)) = core.workspace_pos(Some(&workspace)) else {
            drop(core);
            b.panes.iter().for_each(|p| p.close());
            return Err(RpcError::not_found("workspace", &workspace));
        };
        for pane in &b.panes {
            core.panes.insert(pane.id.clone(), pane.clone());
        }
        let w = &mut core.sessions[si].workspaces[wi];
        w.tabs.push(b.tab);
        let ti = w.tabs.len() - 1;
        if p.focus || w.active_tab.is_none() {
            w.active_tab = Some(tab_id.clone());
        }
        if p.focus {
            core.focus_tab((si, wi, ti));
        }
        core.tab_info((si, wi, ti))
    };
    announce_built(shared, &session, &workspace, &[(tab_id, pane_ids)]);
    shared.touch("tab.created");
    if p.focus {
        shared.emit(Event::FocusChanged { focus: shared.core.lock().unwrap().focus() });
    }
    Ok(info)
}

fn tab_rename(shared: &Arc<Shared>, p: TabRenameParams) -> Res<TabInfo> {
    let name = p.name.trim().replace('/', "-");
    if name.is_empty() {
        return Err(RpcError::invalid_params("the name is empty"));
    }
    let info = {
        let mut core = shared.core.lock().unwrap();
        let pos = core.tab_pos(Some(&p.tab))?;
        let (si, wi, ti) = pos;
        if core.sessions[si].workspaces[wi].tabs.iter().enumerate().any(|(i, t)| i != ti && t.name == name) {
            return Err(RpcError::new(ErrorKind::AlreadyExists, format!("tab name taken: {name}")));
        }
        core.tab_mut(pos).name = name;
        core.tab_info(pos)
    };
    shared.touch("tab.renamed");
    Ok(info)
}

fn tab_close(shared: &Arc<Shared>, p: TabRef) -> Res<CloseResult> {
    let panes = {
        let core = shared.core.lock().unwrap();
        let pos = core.tab_pos(Some(&p.tab))?;
        core.tab(pos).panes.clone()
    };
    Ok(CloseResult { closed_panes: close_panes(shared, &panes) })
}

pub struct NewWorkspace {
    pub session: Option<String>,
    pub name: Option<String>,
    pub path: PathBuf,
    pub worktree: Option<WorktreeInfo>,
    /// Name of a saved layout to open.
    pub layout: Option<String>,
    /// A layout given directly; wins over `layout`.
    pub spec: Option<LayoutSpec>,
    pub focus: bool,
}

pub fn open_workspace(shared: &Arc<Shared>, new: NewWorkspace) -> Res<WorkspaceInfo> {
    let cfg = shared.config();
    let spec = match (&new.spec, &new.layout) {
        (Some(spec), _) => spec.clone(),
        (None, Some(name)) => {
            cfg.loaded.layouts.get(name).cloned().ok_or_else(|| RpcError::not_found("layout", name))?
        }
        (None, None) => single_tab(Some("main"), None, None, BTreeMap::new()),
    };
    if spec.tabs.is_empty() {
        return Err(RpcError::invalid_params("the layout has no tabs"));
    }
    let default_name = match &new.worktree {
        Some(wt) => format!(
            "{}@{}",
            Path::new(&wt.repo).file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_default(),
            git::sanitize(&wt.branch)
        ),
        None => new.path.file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_else(|| "workspace".into()),
    };
    let (session_id, workspace_id, name) = {
        let mut core = shared.core.lock().unwrap();
        let si = core.session_index(new.session.as_deref())?;
        let wanted =
            new.name.as_deref().map(str::trim).filter(|n| !n.is_empty()).unwrap_or(&default_name).replace('/', "-");
        let name = core.free_workspace_name(si, &wanted);
        (core.sessions[si].id.clone(), core.new_workspace_id(), name)
    };
    let built = build_tabs(shared, &spec, &session_id, &workspace_id, &new.path, &[])?;
    let branch = git::current_branch(&new.path);
    let mut agents = Vec::new();
    let mut announce = Vec::new();
    let info = {
        let mut core = shared.core.lock().unwrap();
        let Ok(si) = core.session_index(Some(&session_id)) else {
            drop(core);
            built.iter().flat_map(|b| b.panes.iter()).for_each(|p| p.close());
            return Err(RpcError::not_found("session", &session_id));
        };
        let mut tabs = Vec::new();
        for b in built {
            for pane in &b.panes {
                core.panes.insert(pane.id.clone(), pane.clone());
            }
            announce.push((b.tab.id.clone(), b.tab.panes.clone()));
            agents.extend(b.agents);
            tabs.push(b.tab);
        }
        let active_tab = tabs.first().map(|t| t.id.clone());
        let session = &mut core.sessions[si];
        session.workspaces.push(Workspace {
            id: workspace_id.clone(),
            name,
            path: new.path.clone(),
            worktree: new.worktree.clone(),
            branch,
            tabs,
            active_tab,
            created_at_ms: now_ms(),
        });
        let wi = session.workspaces.len() - 1;
        if new.focus || session.active_workspace.is_none() {
            session.active_workspace = Some(workspace_id.clone());
        }
        if new.focus {
            core.active_session = Some(session_id.clone());
        }
        core.workspace_info(si, wi)
    };
    announce_built(shared, &session_id, &workspace_id, &announce);
    shared.touch("workspace.created");
    if new.focus {
        shared.emit(Event::FocusChanged { focus: shared.core.lock().unwrap().focus() });
    }
    start_layout_agents(shared, agents);
    Ok(info)
}

fn workspace_create(shared: &Arc<Shared>, p: WorkspaceCreateParams) -> Res<WorkspaceInfo> {
    let cfg = shared.config();
    let base = match &p.path {
        Some(path) => resolve_dir(path)?,
        None => dirs_home(),
    };
    let (path, worktree) = match &p.worktree {
        Some(wt) => {
            let repo = match &wt.repo {
                Some(repo) => resolve_dir(repo)?,
                None => base.clone(),
            };
            let info = git::add_worktree(
                &repo,
                &wt.branch,
                wt.base.as_deref(),
                wt.path.as_deref().map(paddock_config::expand_tilde),
                &cfg.loaded.config.worktrees.directory,
            )?;
            (PathBuf::from(&info.path), Some(info))
        }
        None => (base, None),
    };
    open_workspace(
        shared,
        NewWorkspace { session: p.session, name: p.name, path, worktree, layout: p.layout, spec: None, focus: p.focus },
    )
}

fn dirs_home() -> PathBuf {
    paddock_config::expand_tilde("~")
}

fn workspace_rename(shared: &Arc<Shared>, p: WorkspaceRenameParams) -> Res<WorkspaceInfo> {
    let name = p.name.trim().replace('/', "-");
    if name.is_empty() {
        return Err(RpcError::invalid_params("the name is empty"));
    }
    let info = {
        let mut core = shared.core.lock().unwrap();
        let (si, wi) = core.workspace_pos(Some(&p.workspace))?;
        if core.sessions[si].workspaces.iter().enumerate().any(|(i, w)| i != wi && w.name == name) {
            return Err(RpcError::new(ErrorKind::AlreadyExists, format!("workspace name taken: {name}")));
        }
        core.sessions[si].workspaces[wi].name = name;
        core.workspace_info(si, wi)
    };
    shared.touch("workspace.renamed");
    Ok(info)
}

fn workspace_close(shared: &Arc<Shared>, p: WorkspaceCloseParams) -> Res<CloseResult> {
    let (panes, worktree) = {
        let core = shared.core.lock().unwrap();
        let (si, wi) = core.workspace_pos(Some(&p.workspace))?;
        let w = &core.sessions[si].workspaces[wi];
        (w.tabs.iter().flat_map(|t| t.panes.iter().cloned()).collect::<Vec<_>>(), w.worktree.clone())
    };
    let closed = close_panes(shared, &panes);
    if p.remove_worktree {
        if let Some(wt) = worktree {
            // Give the processes a moment to leave the directory.
            std::thread::sleep(Duration::from_millis(150));
            git::remove_worktree(Path::new(&wt.repo), Path::new(&wt.path), p.force)?;
        }
    }
    Ok(CloseResult { closed_panes: closed })
}

fn worktree_create(shared: &Arc<Shared>, p: WorktreeCreateParams) -> Res<WorktreeCreateResult> {
    let cfg = shared.config();
    let repo = resolve_dir(&p.repo)?;
    let worktree = git::add_worktree(
        &repo,
        &p.branch,
        p.base.as_deref(),
        p.path.as_deref().map(paddock_config::expand_tilde),
        &cfg.loaded.config.worktrees.directory,
    )?;
    let workspace = if p.open {
        Some(open_workspace(
            shared,
            NewWorkspace {
                session: p.session,
                name: p.name,
                path: PathBuf::from(&worktree.path),
                worktree: Some(worktree.clone()),
                layout: p.layout,
                spec: None,
                focus: p.focus,
            },
        )?)
    } else {
        None
    };
    Ok(WorktreeCreateResult { worktree, workspace })
}

fn worktree_list(shared: &Arc<Shared>, p: WorktreeListParams) -> Res<WorktreeListResult> {
    let repo = resolve_dir(&p.repo)?;
    let mut worktrees = git::list_worktrees(&repo)?;
    let core = shared.core.lock().unwrap();
    for entry in &mut worktrees {
        let path = Path::new(&entry.path).canonicalize().unwrap_or_else(|_| PathBuf::from(&entry.path));
        entry.workspace =
            core.sessions.iter().flat_map(|s| s.workspaces.iter()).find(|w| w.path == path).map(|w| w.id.clone());
    }
    Ok(WorktreeListResult { worktrees })
}

fn worktree_remove(shared: &Arc<Shared>, p: WorktreeRemoveParams) -> Res<WorktreeRemoveResult> {
    let (path, repo, panes) = match (&p.workspace, &p.path) {
        (Some(key), _) => {
            let core = shared.core.lock().unwrap();
            let (si, wi) = core.workspace_pos(Some(key))?;
            let w = &core.sessions[si].workspaces[wi];
            let wt = w
                .worktree
                .clone()
                .ok_or_else(|| RpcError::invalid_state(format!("workspace {} is not a worktree", w.id)))?;
            let panes: Vec<String> = w.tabs.iter().flat_map(|t| t.panes.iter().cloned()).collect();
            (PathBuf::from(wt.path), PathBuf::from(wt.repo), panes)
        }
        (None, Some(path)) => {
            let path = resolve_dir(path)?;
            let repo = git::main_checkout(&path)?;
            let core = shared.core.lock().unwrap();
            let panes: Vec<String> = core
                .sessions
                .iter()
                .flat_map(|s| s.workspaces.iter())
                .filter(|w| w.path == path)
                .flat_map(|w| w.tabs.iter())
                .flat_map(|t| t.panes.iter().cloned())
                .collect();
            (path, repo, panes)
        }
        (None, None) => return Err(RpcError::invalid_params("give workspace or path")),
    };
    if path == repo {
        return Err(RpcError::invalid_state("that is the repository's main checkout, not a worktree"));
    }
    let closed = close_panes(shared, &panes);
    if closed > 0 {
        std::thread::sleep(Duration::from_millis(150));
    }
    git::remove_worktree(&repo, &path, p.force)?;
    Ok(WorktreeRemoveResult { path: path.to_string_lossy().into_owned(), closed_panes: closed })
}

/// How `export_node` writes directories.
pub struct ExportCwd<'a> {
    /// Where each pane's program is right now, by pane id. A pane that is
    /// missing here is exported with the directory it was started in.
    pub live: Option<&'a HashMap<String, PathBuf>>,
    /// Keep a directory outside the workspace, as an absolute path. A layout
    /// file meant for reuse leaves such a directory out instead.
    pub keep_outside: bool,
}

fn export_node(core: &Core, layout: &Layout, root: &Path, dirs: &ExportCwd) -> PaneSpec {
    match layout {
        Layout::Pane { pane } => {
            let Some(pane) = core.panes.get(pane) else {
                return PaneSpec::Pane { command: None, cwd: None, title: None, agent: None, env: BTreeMap::new() };
            };
            let agent = {
                let d = pane.detect.lock().unwrap();
                d.declared_kind.clone().map(|kind| AgentSpec { kind, name: d.name.clone(), args: Vec::new() })
            };
            let meta = pane.meta.lock().unwrap();
            let dir = dirs.live.and_then(|m| m.get(&pane.id)).cloned().unwrap_or_else(|| PathBuf::from(&meta.cwd));
            let cwd = match dir.strip_prefix(root) {
                Ok(rel) if rel.as_os_str().is_empty() => None,
                Ok(rel) => Some(rel.to_string_lossy().into_owned()),
                Err(_) if dirs.keep_outside => Some(dir.to_string_lossy().into_owned()),
                Err(_) => None,
            };
            PaneSpec::Pane {
                command: (!meta.is_shell).then(|| meta.command.clone()),
                cwd,
                title: meta.title_fixed.then(|| meta.title.clone()),
                agent,
                env: BTreeMap::new(),
            }
        }
        Layout::Split { direction, ratio, first, second } => PaneSpec::Split {
            direction: *direction,
            ratio: Some((*ratio * 100.0).round() / 100.0),
            first: Box::new(export_node(core, first, root, dirs)),
            second: Box::new(export_node(core, second, root, dirs)),
        },
    }
}

/// The tabs and pane arrangement of one workspace as a layout.
pub fn export_workspace(core: &Core, si: usize, wi: usize, dirs: &ExportCwd) -> LayoutSpec {
    let w = &core.sessions[si].workspaces[wi];
    let tabs = w
        .tabs
        .iter()
        .filter_map(|t| {
            t.layout.as_ref().map(|l| TabSpec { name: t.name.clone(), root: export_node(core, l, &w.path, dirs) })
        })
        .collect();
    LayoutSpec { description: Some(format!("Saved from workspace {}", w.name)), tabs }
}

fn layout_export(shared: &Arc<Shared>, workspace: &str) -> Res<LayoutSpec> {
    let core = shared.core.lock().unwrap();
    let (si, wi) = core.workspace_pos(Some(workspace))?;
    Ok(export_workspace(&core, si, wi, &ExportCwd { live: None, keep_outside: false }))
}

fn layout_save(shared: &Arc<Shared>, p: LayoutSaveParams) -> Res<LayoutSaveResult> {
    let valid = !p.name.is_empty() && p.name.chars().all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_');
    if !valid {
        return Err(RpcError::invalid_params("layout names use letters, digits, `-` and `_`"));
    }
    let spec = layout_export(shared, &p.workspace)?;
    let dir = shared.config_dir.join("layouts");
    std::fs::create_dir_all(&dir).map_err(|e| RpcError::internal(format!("{}: {e}", dir.display())))?;
    let path = dir.join(format!("{}.json", p.name));
    let mut value = serde_json::to_value(&spec).map_err(|e| RpcError::internal(e.to_string()))?;
    if let Some(object) = value.as_object_mut() {
        let mut ordered = serde_json::Map::new();
        ordered.insert("$schema".into(), "../schema/layout.schema.json".into());
        ordered.append(object);
        value = Value::Object(ordered);
    }
    let mut text = serde_json::to_string_pretty(&value).map_err(|e| RpcError::internal(e.to_string()))?;
    text.push('\n');
    std::fs::write(&path, text).map_err(|e| RpcError::internal(format!("{}: {e}", path.display())))?;
    reload_config(shared);
    Ok(LayoutSaveResult { path: path.to_string_lossy().into_owned(), spec })
}

fn layout_apply(shared: &Arc<Shared>, p: LayoutApplyParams) -> Res<WorkspaceInfo> {
    let cfg = shared.config();
    let spec = match (&p.spec, &p.name) {
        (Some(spec), _) => spec.clone(),
        (None, Some(name)) => {
            cfg.loaded.layouts.get(name).cloned().ok_or_else(|| RpcError::not_found("layout", name))?
        }
        (None, None) => return Err(RpcError::invalid_params("give name or spec")),
    };
    let (session, workspace, root, names) = {
        let core = shared.core.lock().unwrap();
        let (si, wi) = core.workspace_pos(Some(&p.workspace))?;
        let w = &core.sessions[si].workspaces[wi];
        (
            core.sessions[si].id.clone(),
            w.id.clone(),
            w.path.clone(),
            w.tabs.iter().map(|t| t.name.clone()).collect::<Vec<_>>(),
        )
    };
    let built = build_tabs(shared, &spec, &session, &workspace, &root, &names)?;
    let mut agents = Vec::new();
    let mut announce = Vec::new();
    let info = {
        let mut core = shared.core.lock().unwrap();
        let Ok((si, wi)) = core.workspace_pos(Some(&workspace)) else {
            drop(core);
            built.iter().flat_map(|b| b.panes.iter()).for_each(|p| p.close());
            return Err(RpcError::not_found("workspace", &workspace));
        };
        for b in built {
            for pane in &b.panes {
                core.panes.insert(pane.id.clone(), pane.clone());
            }
            announce.push((b.tab.id.clone(), b.tab.panes.clone()));
            agents.extend(b.agents);
            core.sessions[si].workspaces[wi].tabs.push(b.tab);
        }
        core.workspace_info(si, wi)
    };
    announce_built(shared, &session, &workspace, &announce);
    shared.touch("layout.applied");
    start_layout_agents(shared, agents);
    Ok(info)
}

// ---------------------------------------------------------------------------
// agents
// ---------------------------------------------------------------------------

fn valid_agent_name(name: &str) -> bool {
    let mut chars = name.chars();
    chars.next().is_some_and(|c| c.is_ascii_lowercase())
        && name.len() <= 32
        && chars.all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '_' || c == '-')
}

/// Quotes one word for a POSIX shell.
pub fn shell_quote(word: &str) -> String {
    let safe = !word.is_empty() && word.chars().all(|c| c.is_ascii_alphanumeric() || "-_./=:@%+,".contains(c));
    if safe {
        word.to_string()
    } else {
        format!("'{}'", word.replace('\'', "'\\''"))
    }
}

fn agent_entry(shared: &Arc<Shared>, key: &str) -> Res<AgentEntry> {
    let core = shared.core.lock().unwrap();
    if let Some(reg) = core.agents.get(key) {
        return core.agent_entry(reg).ok_or_else(|| RpcError::not_found("agent", key));
    }
    // A pane id: describe whatever agent runs there.
    let pane = core.agent_pane(key)?;
    if let Some(reg) = core.agents.values().find(|r| r.pane == pane.id) {
        return core.agent_entry(reg).ok_or_else(|| RpcError::not_found("agent", key));
    }
    let info = core.pane_info(&pane);
    Ok(AgentEntry {
        name: info.agent.as_ref().and_then(|a| a.name.clone()).unwrap_or_else(|| info.id.clone()),
        kind: info.agent.as_ref().map(|a| a.kind.clone()).unwrap_or_else(|| "shell".into()),
        pane: info.id,
        tab: info.tab,
        workspace: info.workspace,
        session: info.session,
        running: info.agent.as_ref().is_some_and(|a| a.running),
        state: info.state,
        started_at_ms: info.created_at_ms,
    })
}

fn agent_start(shared: &Arc<Shared>, p: AgentStartParams) -> Res<AgentEntry> {
    if !valid_agent_name(&p.name) {
        return Err(RpcError::invalid_params(
            "agent names start with a lowercase letter and use up to 32 of a-z, 0-9, `_`, `-`",
        ));
    }
    let cfg = shared.config();
    let launch = match (&p.command, cfg.agents.kinds.get(&p.kind)) {
        (Some(command), _) => command.clone(),
        (None, Some(kind)) if !kind.launch.is_empty() => {
            kind.launch.iter().chain(p.args.iter()).map(|w| shell_quote(w)).collect::<Vec<_>>().join(" ")
        }
        _ => {
            return Err(RpcError::invalid_params(format!(
                "unknown agent kind `{}`: add it to agents.json or pass a command. Known kinds: {}",
                p.kind,
                cfg.agents.kinds.keys().cloned().collect::<Vec<_>>().join(", ")
            )))
        }
    };
    let launch = if p.command.is_some() && !p.args.is_empty() {
        format!("{launch} {}", p.args.iter().map(|w| shell_quote(w)).collect::<Vec<_>>().join(" "))
    } else {
        launch
    };

    // A name can be reused once its pane is gone, or on the same pane after
    // the agent has exited.
    {
        let core = shared.core.lock().unwrap();
        if let Some(existing) = core.agents.get(&p.name) {
            let same_pane = p.pane.as_deref() == Some(existing.pane.as_str());
            let running = core.agent_entry(existing).is_some_and(|e| e.running);
            if !same_pane || running {
                return Err(RpcError::new(
                    ErrorKind::AlreadyExists,
                    format!("an agent called `{}` already exists in pane {}", p.name, existing.pane),
                ));
            }
        }
    }

    let pane = match &p.pane {
        Some(id) => {
            let pane = shared.core.lock().unwrap().pane(Some(id))?;
            if !pane.is_alive() {
                return Err(RpcError::new(ErrorKind::PaneDead, format!("pane {id} has exited")));
            }
            // Make sure the reading of the foreground process is current.
            detect::tick(shared);
            let d = pane.detect.lock().unwrap();
            if d.shell_idle == Some(false) {
                let busy = d.foreground.as_ref().map(|f| f.name.clone()).unwrap_or_else(|| "a program".into());
                return Err(RpcError::invalid_state(format!(
                    "pane {id} is busy running {busy}; agent.start needs a shell at its prompt"
                )));
            }
            drop(d);
            pane
        }
        None => {
            let info = pane_split(
                shared,
                PaneSplitParams {
                    pane: p.from_pane.clone(),
                    direction: p.split.unwrap_or(Direction::Right),
                    ratio: None,
                    command: None,
                    cwd: p.cwd.clone(),
                    env: BTreeMap::new(),
                    title: None,
                    focus: false,
                },
            )?;
            shared.core.lock().unwrap().pane(Some(&info.id))?
        }
    };

    let line = match (&p.cwd, &p.pane) {
        // With an existing pane the shell has to be moved there first.
        (Some(dir), Some(_)) => format!("cd {} && {launch}", shell_quote(dir)),
        _ => launch,
    };
    {
        let mut core = shared.core.lock().unwrap();
        core.agents.retain(|_, reg| reg.pane != pane.id);
        core.agents.insert(
            p.name.clone(),
            AgentReg { name: p.name.clone(), kind: p.kind.clone(), pane: pane.id.clone(), started_at_ms: now_ms() },
        );
        let mut d = pane.detect.lock().unwrap();
        d.declared_kind = Some(p.kind.clone());
        d.name = Some(p.name.clone());
        d.agent = Some(AgentInfo {
            kind: p.kind.clone(),
            name: Some(p.name.clone()),
            detected_by: DetectedBy::Started,
            running: false,
        });
    }
    wait_for_shell(shared, &pane);
    let mut bytes = line.into_bytes();
    bytes.push(b'\r');
    pane.write(shared, &bytes)?;
    shared.touch("agent.started");
    shared.kick();
    agent_entry(shared, &p.name)
}

/// A shell that has only just started echoes what is typed at it and then
/// prints its prompt and the line again, so the command shows twice. Wait
/// until it has printed something and gone quiet, but never long: a shell
/// without a prompt must not hold the caller up.
fn wait_for_shell(shared: &Shared, pane: &Pane) {
    let deadline = Instant::now() + Duration::from_millis(2500);
    while pane.last_output.load(Ordering::Relaxed) == 0 && Instant::now() < deadline {
        std::thread::sleep(Duration::from_millis(20));
    }
    loop {
        let last = pane.last_output.load(Ordering::Relaxed);
        if last == 0 || shared.uptime_ms().saturating_sub(last) >= 150 || Instant::now() >= deadline {
            return;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
}

fn agent_rename(shared: &Arc<Shared>, p: AgentRenameParams) -> Res<AgentEntry> {
    if !valid_agent_name(&p.name) {
        return Err(RpcError::invalid_params(
            "agent names start with a lowercase letter and use up to 32 of a-z, 0-9, `_`, `-`",
        ));
    }
    {
        let mut core = shared.core.lock().unwrap();
        if core.agents.contains_key(&p.name) {
            return Err(RpcError::new(ErrorKind::AlreadyExists, format!("agent name taken: {}", p.name)));
        }
        let pane = core.agent_pane(&p.agent)?;
        let old = core.agents.iter().find(|(_, r)| r.pane == pane.id).map(|(k, _)| k.clone());
        let (kind, started) = match old.and_then(|k| core.agents.remove(&k)) {
            Some(reg) => (reg.kind, reg.started_at_ms),
            None => {
                let d = pane.detect.lock().unwrap();
                (d.agent.as_ref().map(|a| a.kind.clone()).unwrap_or_else(|| "shell".into()), now_ms())
            }
        };
        core.agents.insert(
            p.name.clone(),
            AgentReg { name: p.name.clone(), kind, pane: pane.id.clone(), started_at_ms: started },
        );
        let mut d = pane.detect.lock().unwrap();
        d.name = Some(p.name.clone());
        if let Some(agent) = d.agent.as_mut() {
            agent.name = Some(p.name.clone());
        }
    }
    shared.touch("agent.renamed");
    agent_entry(shared, &p.name)
}

/// Blocks until the pane is in one of `until`, it exits, or time runs out.
fn wait_for(
    shared: &Arc<Shared>,
    pane: &Arc<Pane>,
    label: &str,
    until: &[AgentState],
    timeout_ms: Option<u64>,
    start_work: u64,
) -> WaitResult {
    let grace = Duration::from_millis(shared.config().loaded.config.detection.prompt_grace_ms);
    let started = Instant::now();
    let limit = deadline(timeout_ms, 600_000);
    let wants_rest = until.iter().any(|s| s.at_rest());
    loop {
        let (state, work_count, pending) = {
            let d = pane.detect.lock().unwrap();
            (d.state.clone(), d.work_count, d.pending_prompt.is_some_and(|t| t.elapsed() < grace))
        };
        let observed_working = work_count > start_work || state.state == AgentState::Working;
        let result = |timed_out: bool| WaitResult {
            agent: label.to_string(),
            pane: pane.id.clone(),
            state: state.clone(),
            timed_out,
            observed_working,
            elapsed_ms: started.elapsed().as_millis() as u64,
        };
        let at_rest = state.state.at_rest();
        // A prompt was just injected and the agent has not started on it:
        // "at rest" would be the state from before the prompt.
        let stale_rest = at_rest && pending && work_count == start_work;
        let reached = until.contains(&state.state) || (wants_rest && at_rest);
        if reached && !stale_rest {
            return result(false);
        }
        if !pane.is_alive() {
            return result(false);
        }
        let wait = match limit {
            Some(t) if Instant::now() >= t => return result(true),
            Some(t) => t.duration_since(Instant::now()).min(Duration::from_millis(250)),
            None => Duration::from_millis(250),
        };
        shared.wait_pulse(wait);
    }
}

fn agent_prompt(shared: &Arc<Shared>, p: AgentPromptParams) -> Res<AgentPromptResult> {
    let pane = shared.core.lock().unwrap().agent_pane(&p.agent)?;
    if !pane.is_alive() {
        return Err(RpcError::new(ErrorKind::PaneDead, format!("the pane of `{}` has exited", p.agent)));
    }
    let cfg = shared.config();
    let (state, kind, start_work) = {
        let d = pane.detect.lock().unwrap();
        (d.state.clone(), d.agent.as_ref().map(|a| a.kind.clone()), d.work_count)
    };
    if state.state == AgentState::Blocked && !p.force {
        return Err(RpcError::new(
            ErrorKind::AgentBlocked,
            format!(
                "`{}` is blocked{}; answer it with agent.send_keys or pass force",
                p.agent,
                state.message.as_ref().map(|m| format!(" ({m})")).unwrap_or_default()
            ),
        ));
    }
    let rules = kind.as_ref().and_then(|k| cfg.agents.kinds.get(k)).map(|k| k.prompt.clone()).unwrap_or_default();
    let paste = rules.paste.unwrap_or_else(|| pane.bracketed_paste());
    let bytes = if paste {
        keys::bracketed_paste(&p.text)
    } else {
        // Without bracketed paste a newline would submit early.
        p.text.replace(['\r', '\n'], " ").into_bytes()
    };
    pane.mark_baseline();
    pane.write(shared, &bytes)?;
    if p.submit {
        std::thread::sleep(Duration::from_millis(rules.submit_delay_ms.min(5000)));
        pane.write(shared, &keys::encode_key(&rules.submit_key))?;
    }
    pane.detect.lock().unwrap().pending_prompt = Some(Instant::now());
    shared.kick();

    let wait = if p.wait {
        let until = p.until.clone().unwrap_or_else(|| vec![AgentState::Blocked, AgentState::Done, AgentState::Idle]);
        Some(wait_for(shared, &pane, &p.agent, &until, p.timeout_ms, start_work))
    } else {
        None
    };
    let state = pane.detect.lock().unwrap().state.clone();
    Ok(AgentPromptResult { agent: p.agent, pane: pane.id.clone(), state, wait })
}

fn agent_explain(shared: &Arc<Shared>, key: &str) -> Res<AgentExplain> {
    let pane = shared.core.lock().unwrap().agent_pane(key)?;
    detect::tick(shared);
    let uptime = shared.uptime_ms();
    let ago = |at: u64| (at != 0).then(|| uptime.saturating_sub(at));
    let d = pane.detect.lock().unwrap();
    Ok(AgentExplain {
        pane: pane.id.clone(),
        agent: d.agent.clone(),
        state: d.state.clone(),
        foreground: d.foreground.clone(),
        shell_idle: d.shell_idle.unwrap_or(false),
        reported: d.reported.as_ref().map(|r| r.info.clone()),
        last_output_ms_ago: ago(pane.last_output.load(Ordering::Relaxed)),
        last_input_ms_ago: ago(pane.last_input.load(Ordering::Relaxed)),
        region: d.region.clone(),
        notes: d.notes.clone(),
    })
}
