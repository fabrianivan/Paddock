//! The hierarchy: sessions, workspaces, tabs and the panes they hold.
//!
//! `Core` is plain data behind one mutex. It never blocks: starting
//! processes, running git and waiting all happen outside the lock.

use crate::pane::Pane;
use paddock_proto::*;
use std::collections::{BTreeMap, HashMap};
use std::path::PathBuf;
use std::sync::Arc;

pub struct Tab {
    pub id: String,
    pub name: String,
    pub layout: Option<Layout>,
    /// Pane ids in creation order.
    pub panes: Vec<String>,
    pub focused_pane: Option<String>,
}

pub struct Workspace {
    pub id: String,
    pub name: String,
    pub path: PathBuf,
    pub worktree: Option<WorktreeInfo>,
    pub branch: Option<String>,
    pub tabs: Vec<Tab>,
    pub active_tab: Option<String>,
    pub created_at_ms: u64,
}

pub struct Session {
    pub id: String,
    pub name: String,
    pub workspaces: Vec<Workspace>,
    pub active_workspace: Option<String>,
    pub created_at_ms: u64,
}

pub struct AgentReg {
    pub name: String,
    pub kind: String,
    pub pane: String,
    pub started_at_ms: u64,
}

pub struct Core {
    pub rev: u64,
    next_session: u32,
    next_workspace: u32,
    next_tab: u32,
    next_pane: u32,
    pub sessions: Vec<Session>,
    pub active_session: Option<String>,
    pub panes: HashMap<String, Arc<Pane>>,
    pub agents: BTreeMap<String, AgentReg>,
}

/// Position of a tab: indices into sessions, workspaces, tabs.
pub type TabPos = (usize, usize, usize);

impl Core {
    pub fn new() -> Core {
        let mut core = Core {
            rev: 0,
            next_session: 0,
            next_workspace: 0,
            next_tab: 0,
            next_pane: 0,
            sessions: Vec::new(),
            active_session: None,
            panes: HashMap::new(),
            agents: BTreeMap::new(),
        };
        core.add_session(Some("main".into())).expect("first session");
        core
    }

    // -- ids ----------------------------------------------------------------

    pub fn new_workspace_id(&mut self) -> String {
        self.next_workspace += 1;
        format!("w{}", self.next_workspace)
    }

    pub fn new_tab_id(&mut self) -> String {
        self.next_tab += 1;
        format!("t{}", self.next_tab)
    }

    pub fn new_pane_id(&mut self) -> String {
        self.next_pane += 1;
        format!("p{}", self.next_pane)
    }

    // -- sessions -----------------------------------------------------------

    pub fn add_session(&mut self, name: Option<String>) -> Result<usize, RpcError> {
        self.next_session += 1;
        let id = format!("s{}", self.next_session);
        let name = match name.map(|n| n.trim().to_string()).filter(|n| !n.is_empty()) {
            Some(name) => {
                if self.sessions.iter().any(|s| s.name == name) {
                    return Err(RpcError::new(ErrorKind::AlreadyExists, format!("session name taken: {name}")));
                }
                name
            }
            None => format!("session-{}", self.next_session),
        };
        self.sessions.push(Session {
            id: id.clone(),
            name,
            workspaces: Vec::new(),
            active_workspace: None,
            created_at_ms: now_ms(),
        });
        if self.active_session.is_none() {
            self.active_session = Some(id);
        }
        Ok(self.sessions.len() - 1)
    }

    pub fn session_index(&self, key: Option<&str>) -> Result<usize, RpcError> {
        match key {
            Some(key) => self
                .sessions
                .iter()
                .position(|s| s.id == key)
                .or_else(|| self.sessions.iter().position(|s| s.name == key))
                .ok_or_else(|| RpcError::not_found("session", key)),
            None => self
                .active_session
                .as_ref()
                .and_then(|id| self.sessions.iter().position(|s| &s.id == id))
                .or(if self.sessions.is_empty() { None } else { Some(0) })
                .ok_or_else(|| RpcError::not_found("session", "(none)")),
        }
    }

    // -- workspaces ---------------------------------------------------------

    pub fn workspace_pos(&self, key: Option<&str>) -> Result<(usize, usize), RpcError> {
        match key {
            Some(key) => {
                for by_name in [false, true] {
                    for (si, s) in self.sessions.iter().enumerate() {
                        for (wi, w) in s.workspaces.iter().enumerate() {
                            if (!by_name && w.id == key) || (by_name && w.name == key) {
                                return Ok((si, wi));
                            }
                        }
                    }
                }
                Err(RpcError::not_found("workspace", key))
            }
            None => {
                let si = self.session_index(None)?;
                let s = &self.sessions[si];
                let wi = s
                    .active_workspace
                    .as_ref()
                    .and_then(|id| s.workspaces.iter().position(|w| &w.id == id))
                    .or(if s.workspaces.is_empty() { None } else { Some(0) })
                    .ok_or_else(|| {
                        RpcError::new(ErrorKind::NotFound, "no workspace is open; create one first")
                    })?;
                Ok((si, wi))
            }
        }
    }

    /// A workspace name not yet used in the session.
    pub fn free_workspace_name(&self, si: usize, wanted: &str) -> String {
        let taken = |n: &str| self.sessions[si].workspaces.iter().any(|w| w.name == n);
        if !taken(wanted) {
            return wanted.to_string();
        }
        (2..).map(|i| format!("{wanted}-{i}")).find(|n| !taken(n)).expect("unbounded")
    }

    // -- tabs ---------------------------------------------------------------

    pub fn tab_pos(&self, key: Option<&str>) -> Result<TabPos, RpcError> {
        match key {
            Some(key) => {
                for (si, s) in self.sessions.iter().enumerate() {
                    for (wi, w) in s.workspaces.iter().enumerate() {
                        if let Some(ti) = w.tabs.iter().position(|t| t.id == key) {
                            return Ok((si, wi, ti));
                        }
                    }
                }
                // "<workspace>/<tab name>"
                if let Some((ws, tab)) = key.split_once('/') {
                    let (si, wi) = self.workspace_pos(Some(ws))?;
                    if let Some(ti) = self.sessions[si].workspaces[wi].tabs.iter().position(|t| t.name == tab) {
                        return Ok((si, wi, ti));
                    }
                }
                Err(RpcError::not_found("tab", key))
            }
            None => {
                let (si, wi) = self.workspace_pos(None)?;
                let w = &self.sessions[si].workspaces[wi];
                let ti = w
                    .active_tab
                    .as_ref()
                    .and_then(|id| w.tabs.iter().position(|t| &t.id == id))
                    .or(if w.tabs.is_empty() { None } else { Some(0) })
                    .ok_or_else(|| RpcError::new(ErrorKind::NotFound, "the workspace has no tab"))?;
                Ok((si, wi, ti))
            }
        }
    }

    pub fn tab(&self, pos: TabPos) -> &Tab {
        &self.sessions[pos.0].workspaces[pos.1].tabs[pos.2]
    }

    pub fn tab_mut(&mut self, pos: TabPos) -> &mut Tab {
        &mut self.sessions[pos.0].workspaces[pos.1].tabs[pos.2]
    }

    pub fn free_tab_name(&self, si: usize, wi: usize, wanted: Option<&str>) -> String {
        let tabs = &self.sessions[si].workspaces[wi].tabs;
        let taken = |n: &str| tabs.iter().any(|t| t.name == n);
        match wanted.map(str::trim).filter(|n| !n.is_empty()) {
            Some(name) if !taken(name) => name.to_string(),
            Some(name) => (2..).map(|i| format!("{name}-{i}")).find(|n| !taken(n)).expect("unbounded"),
            None => (tabs.len() + 1..).map(|i| format!("tab-{i}")).find(|n| !taken(n)).expect("unbounded"),
        }
    }

    // -- panes --------------------------------------------------------------

    /// The pane with this id, or the focused pane.
    pub fn pane(&self, key: Option<&str>) -> Result<Arc<Pane>, RpcError> {
        match key {
            Some(key) => self.panes.get(key).cloned().ok_or_else(|| RpcError::not_found("pane", key)),
            None => {
                let pos = self.tab_pos(None)?;
                let tab = self.tab(pos);
                tab.focused_pane
                    .as_ref()
                    .or(tab.panes.first())
                    .and_then(|id| self.panes.get(id).cloned())
                    .ok_or_else(|| RpcError::new(ErrorKind::NotFound, "no pane is focused"))
            }
        }
    }

    /// The pane of a named agent, or the pane with that id.
    pub fn agent_pane(&self, key: &str) -> Result<Arc<Pane>, RpcError> {
        if let Some(reg) = self.agents.get(key) {
            if let Some(pane) = self.panes.get(&reg.pane) {
                return Ok(pane.clone());
            }
        }
        self.panes
            .get(key)
            .cloned()
            .ok_or_else(|| RpcError::new(ErrorKind::NotFound, format!("no agent or pane called `{key}`")))
    }

    pub fn pane_tab_pos(&self, pane: &str) -> Option<TabPos> {
        for (si, s) in self.sessions.iter().enumerate() {
            for (wi, w) in s.workspaces.iter().enumerate() {
                for (ti, t) in w.tabs.iter().enumerate() {
                    if t.panes.iter().any(|p| p == pane) {
                        return Some((si, wi, ti));
                    }
                }
            }
        }
        None
    }

    // -- focus --------------------------------------------------------------

    pub fn focus(&self) -> Focus {
        let mut focus = Focus::default();
        let Ok(si) = self.session_index(None) else { return focus };
        let s = &self.sessions[si];
        focus.session = Some(s.id.clone());
        let Some(w) = s
            .active_workspace
            .as_ref()
            .and_then(|id| s.workspaces.iter().find(|w| &w.id == id))
            .or(s.workspaces.first())
        else {
            return focus;
        };
        focus.workspace = Some(w.id.clone());
        let Some(t) = w.active_tab.as_ref().and_then(|id| w.tabs.iter().find(|t| &t.id == id)).or(w.tabs.first())
        else {
            return focus;
        };
        focus.tab = Some(t.id.clone());
        focus.pane = t.focused_pane.clone().or(t.panes.first().cloned());
        focus
    }

    /// Makes the tab at `pos` the one the UI shows.
    pub fn focus_tab(&mut self, pos: TabPos) {
        let (si, wi, ti) = pos;
        let session = &mut self.sessions[si];
        self.active_session = Some(session.id.clone());
        let workspace = &mut session.workspaces[wi];
        session.active_workspace = Some(workspace.id.clone());
        workspace.active_tab = Some(workspace.tabs[ti].id.clone());
    }

    // -- views --------------------------------------------------------------

    pub fn pane_info(&self, pane: &Pane) -> PaneInfo {
        let (state, agent, foreground) = {
            let d = pane.detect.lock().unwrap();
            (d.state.clone(), d.agent.clone(), d.foreground.clone())
        };
        let meta = pane.meta.lock().unwrap();
        PaneInfo {
            id: pane.id.clone(),
            tab: meta.tab.clone(),
            workspace: meta.workspace.clone(),
            session: meta.session.clone(),
            title: meta.title.clone(),
            cwd: meta.cwd.clone(),
            command: meta.command.clone(),
            pid: meta.pid,
            rows: meta.rows,
            cols: meta.cols,
            alive: meta.alive,
            exit_code: meta.exit_code,
            foreground: if meta.alive { foreground } else { None },
            agent,
            state,
            created_at_ms: meta.created_at_ms,
        }
    }

    pub fn tab_info(&self, pos: TabPos) -> TabInfo {
        let (si, wi, _) = pos;
        let tab = self.tab(pos);
        let panes: Vec<PaneInfo> =
            tab.panes.iter().filter_map(|id| self.panes.get(id)).map(|p| self.pane_info(p)).collect();
        let mut rollup = Rollup::default();
        for pane in &panes {
            rollup.add(pane.state.state);
        }
        TabInfo {
            id: tab.id.clone(),
            workspace: self.sessions[si].workspaces[wi].id.clone(),
            session: self.sessions[si].id.clone(),
            name: tab.name.clone(),
            layout: tab.layout.clone(),
            panes,
            focused_pane: tab.focused_pane.clone().or(tab.panes.first().cloned()),
            rollup,
        }
    }

    pub fn workspace_info(&self, si: usize, wi: usize) -> WorkspaceInfo {
        let w = &self.sessions[si].workspaces[wi];
        let tabs: Vec<TabInfo> = (0..w.tabs.len()).map(|ti| self.tab_info((si, wi, ti))).collect();
        let mut rollup = Rollup::default();
        for tab in &tabs {
            rollup.merge(&tab.rollup);
        }
        WorkspaceInfo {
            id: w.id.clone(),
            session: self.sessions[si].id.clone(),
            name: w.name.clone(),
            path: w.path.to_string_lossy().into_owned(),
            worktree: w.worktree.clone(),
            branch: w.branch.clone(),
            tabs,
            active_tab: w.active_tab.clone().or(w.tabs.first().map(|t| t.id.clone())),
            rollup,
            created_at_ms: w.created_at_ms,
        }
    }

    pub fn session_info(&self, si: usize) -> SessionInfo {
        let s = &self.sessions[si];
        let workspaces: Vec<WorkspaceInfo> =
            (0..s.workspaces.len()).map(|wi| self.workspace_info(si, wi)).collect();
        let mut rollup = Rollup::default();
        for w in &workspaces {
            rollup.merge(&w.rollup);
        }
        SessionInfo {
            id: s.id.clone(),
            name: s.name.clone(),
            workspaces,
            active_workspace: s.active_workspace.clone().or(s.workspaces.first().map(|w| w.id.clone())),
            rollup,
            created_at_ms: s.created_at_ms,
        }
    }

    pub fn agent_entry(&self, reg: &AgentReg) -> Option<AgentEntry> {
        let pane = self.panes.get(&reg.pane)?;
        let (state, running) = {
            let d = pane.detect.lock().unwrap();
            (d.state.clone(), d.agent.as_ref().is_some_and(|a| a.running))
        };
        let meta = pane.meta.lock().unwrap();
        Some(AgentEntry {
            name: reg.name.clone(),
            kind: reg.kind.clone(),
            pane: reg.pane.clone(),
            tab: meta.tab.clone(),
            workspace: meta.workspace.clone(),
            session: meta.session.clone(),
            running: running && meta.alive,
            state,
            started_at_ms: reg.started_at_ms,
        })
    }

    pub fn agent_entries(&self) -> Vec<AgentEntry> {
        self.agents.values().filter_map(|reg| self.agent_entry(reg)).collect()
    }

    pub fn tree(&self) -> Tree {
        Tree {
            rev: self.rev,
            sessions: (0..self.sessions.len()).map(|si| self.session_info(si)).collect(),
            agents: self.agent_entries(),
            focus: self.focus(),
        }
    }

    // -- removal ------------------------------------------------------------

    /// Takes a pane out of the hierarchy. Empty tabs and workspaces go with
    /// it. Returns the pane so the caller can close it outside the lock.
    pub fn detach_pane(&mut self, pane_id: &str) -> Option<Arc<Pane>> {
        let pane = self.panes.remove(pane_id)?;
        self.agents.retain(|_, reg| reg.pane != pane_id);
        if let Some((si, wi, ti)) = self.pane_tab_pos(pane_id) {
            let workspace = &mut self.sessions[si].workspaces[wi];
            let tab = &mut workspace.tabs[ti];
            tab.panes.retain(|p| p != pane_id);
            tab.layout = tab.layout.take().and_then(|l| l.remove(pane_id));
            if tab.focused_pane.as_deref() == Some(pane_id) {
                tab.focused_pane = tab.panes.last().cloned();
            }
            if tab.panes.is_empty() {
                let removed = workspace.tabs.remove(ti);
                if workspace.active_tab.as_deref() == Some(removed.id.as_str()) {
                    let next = ti.min(workspace.tabs.len().saturating_sub(1));
                    workspace.active_tab = workspace.tabs.get(next).map(|t| t.id.clone());
                }
                if workspace.tabs.is_empty() {
                    let session = &mut self.sessions[si];
                    let removed = session.workspaces.remove(wi);
                    if session.active_workspace.as_deref() == Some(removed.id.as_str()) {
                        let next = wi.min(session.workspaces.len().saturating_sub(1));
                        session.active_workspace = session.workspaces.get(next).map(|w| w.id.clone());
                    }
                }
            }
        }
        Some(pane)
    }
}

impl Default for Core {
    fn default() -> Self {
        Self::new()
    }
}
