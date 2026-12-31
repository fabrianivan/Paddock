//! The hierarchy and the agent state model.
//!
//! ```text
//! Session            top-level runtime namespace            id "s1"
//! └─ Workspace       a project directory or git worktree    id "w1"
//!    └─ Tab          a named group of panes                 id "t1"
//!       └─ Pane      one PTY running a shell or an agent    id "p1"
//! ```
//!
//! Ids are short strings that are unique for the life of the daemon. Every
//! call that takes a session, workspace, tab or agent also accepts its name.

use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

// ---------------------------------------------------------------------------
// Agent state
// ---------------------------------------------------------------------------

/// The four live states of a pane.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq, Hash)]
#[serde(rename_all = "lowercase")]
pub enum AgentState {
    /// Actively generating or running tools.
    Working,
    /// Waiting for the user: a permission, an approval or an answer.
    Blocked,
    /// The task finished and nobody has looked at the result yet.
    Done,
    /// No active task.
    Idle,
}

impl AgentState {
    pub const ALL: [AgentState; 4] = [AgentState::Working, AgentState::Blocked, AgentState::Done, AgentState::Idle];

    pub fn as_str(self) -> &'static str {
        match self {
            AgentState::Working => "working",
            AgentState::Blocked => "blocked",
            AgentState::Done => "done",
            AgentState::Idle => "idle",
        }
    }

    pub fn parse(s: &str) -> Option<AgentState> {
        match s.trim().to_ascii_lowercase().as_str() {
            "working" | "busy" | "running" => Some(AgentState::Working),
            "blocked" | "waiting" | "needs_input" | "needs-input" => Some(AgentState::Blocked),
            "done" | "finished" | "complete" | "completed" => Some(AgentState::Done),
            "idle" | "ready" => Some(AgentState::Idle),
            _ => None,
        }
    }

    /// How urgently this state wants the user's attention. Used for rollups:
    /// a workspace shows the state of its neediest pane.
    pub fn attention(self) -> u8 {
        match self {
            AgentState::Blocked => 3,
            AgentState::Done => 2,
            AgentState::Working => 1,
            AgentState::Idle => 0,
        }
    }

    /// `done` and `idle` both mean the agent is at rest at its prompt.
    pub fn at_rest(self) -> bool {
        matches!(self, AgentState::Done | AgentState::Idle)
    }
}

impl std::fmt::Display for AgentState {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        // `pad` honours width and alignment, so `{:<8}` lines up in tables.
        f.pad(self.as_str())
    }
}

/// Where a pane's current state came from, most trusted first.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum StateSource {
    /// The program reported it with the OSC 7501 escape sequence.
    Osc,
    /// Reported over the socket with `pane.report_state` (agent hooks).
    Report,
    /// A screen rule from the agent's manifest matched the bottom of the pane.
    Screen,
    /// Foreground process inspection: a command is running in the shell.
    Process,
    /// The pane produced output recently and no rule said otherwise.
    Activity,
    /// Nothing matched; the resting state.
    Default,
    /// The pane's process has exited.
    Exited,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct StateInfo {
    pub state: AgentState,
    pub source: StateSource,
    /// Name of the screen rule that matched, when `source` is `screen`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rule: Option<String>,
    /// Free text the agent attached to its report, such as the tool it wants
    /// permission for.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
    /// When the pane entered this state, in Unix milliseconds.
    pub since_ms: u64,
}

impl StateInfo {
    pub fn idle() -> Self {
        StateInfo {
            state: AgentState::Idle,
            source: StateSource::Default,
            rule: None,
            message: None,
            since_ms: crate::now_ms(),
        }
    }
}

/// Pane states counted over a tab, workspace or session, with the state of
/// the pane that most needs attention (blocked > done > working > idle).
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq)]
pub struct Rollup {
    pub state: AgentState,
    pub working: u32,
    pub blocked: u32,
    pub done: u32,
    pub idle: u32,
}

impl Default for Rollup {
    fn default() -> Self {
        Rollup { state: AgentState::Idle, working: 0, blocked: 0, done: 0, idle: 0 }
    }
}

impl Rollup {
    pub fn add(&mut self, state: AgentState) {
        match state {
            AgentState::Working => self.working += 1,
            AgentState::Blocked => self.blocked += 1,
            AgentState::Done => self.done += 1,
            AgentState::Idle => self.idle += 1,
        }
        if state.attention() > self.state.attention() {
            self.state = state;
        }
    }

    pub fn merge(&mut self, other: &Rollup) {
        self.working += other.working;
        self.blocked += other.blocked;
        self.done += other.done;
        self.idle += other.idle;
        if other.state.attention() > self.state.attention() {
            self.state = other.state;
        }
    }

    pub fn total(&self) -> u32 {
        self.working + self.blocked + self.done + self.idle
    }
}

// ---------------------------------------------------------------------------
// Panes and agents
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Eq)]
pub struct ProcessInfo {
    pub pid: u32,
    /// Executable name without its directory.
    pub name: String,
    pub argv: Vec<String>,
}

/// How the daemon learned which agent runs in a pane.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum DetectedBy {
    /// Foreground process inspection matched an agent manifest.
    Process,
    /// `PADDOCK_AGENT` in the foreground process's environment (Linux only).
    Env,
    /// Launched with `agent.start`.
    Started,
    /// The program named itself in a status report.
    Report,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Eq)]
pub struct AgentInfo {
    /// Agent kind, a key of `agents.json`: `claude`, `codex`, `opencode`, ...
    pub kind: String,
    /// Name given with `agent.start`, unique across the daemon.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    pub detected_by: DetectedBy,
    /// False once the agent's process has left the foreground of the pane.
    pub running: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct PaneInfo {
    pub id: String,
    pub tab: String,
    pub workspace: String,
    pub session: String,
    pub title: String,
    /// The title was given by a person or a layout, not by the program.
    #[serde(default)]
    pub named: bool,
    pub cwd: String,
    /// The command the pane was started with (a shell unless given).
    pub command: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pid: Option<u32>,
    pub rows: u16,
    pub cols: u16,
    /// False once the pane's process has exited. The pane stays until closed
    /// so its last output can still be read.
    pub alive: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exit_code: Option<i32>,
    /// The process currently in the foreground of the pane's terminal.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub foreground: Option<ProcessInfo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent: Option<AgentInfo>,
    pub state: StateInfo,
    pub created_at_ms: u64,
}

impl PaneInfo {
    /// What to call the pane in a list: the agent in it, the name someone gave
    /// it, the command running in it, or else the program's title.
    pub fn label(&self) -> String {
        if let Some(agent) = &self.agent {
            let label = match &agent.name {
                // `claude-1` says what it is; `reviewer` does not.
                Some(name) if name.starts_with(&agent.kind) => name.clone(),
                Some(name) => format!("{}:{name}", agent.kind),
                None => agent.kind.clone(),
            };
            return if agent.running { label } else { format!("{label} (not running)") };
        }
        if self.named {
            return self.title.clone();
        }
        self.running().unwrap_or_else(|| self.title.clone())
    }

    /// The command line in the foreground, unless that is the pane's own shell.
    pub fn running(&self) -> Option<String> {
        let process = self.foreground.as_ref().filter(|p| self.alive && Some(p.pid) != self.pid)?;
        let program = process.argv.first().map(String::as_str).unwrap_or(&process.name);
        let program = program.rsplit('/').next().unwrap_or(program);
        let mut line = if program.is_empty() { process.name.clone() } else { program.to_string() };
        for arg in process.argv.iter().skip(1) {
            line.push(' ');
            line.push_str(arg);
        }
        Some(line.chars().filter(|c| !c.is_control()).take(80).collect())
    }
}

/// A named agent, as listed by `agent.list`.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct AgentEntry {
    pub name: String,
    pub kind: String,
    pub pane: String,
    pub tab: String,
    pub workspace: String,
    pub session: String,
    pub running: bool,
    pub state: StateInfo,
    pub started_at_ms: u64,
}

// ---------------------------------------------------------------------------
// Layout
// ---------------------------------------------------------------------------

/// `right` puts the new pane beside the old one, `down` puts it below.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum Direction {
    Right,
    Down,
}

/// The arrangement of panes in a tab: a binary tree of splits.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(tag = "type", rename_all = "lowercase")]
pub enum Layout {
    Pane {
        pane: String,
    },
    Split {
        direction: Direction,
        /// Share of the space given to `first`, between 0.1 and 0.9.
        ratio: f32,
        first: Box<Layout>,
        second: Box<Layout>,
    },
}

impl Layout {
    pub fn panes(&self) -> Vec<String> {
        let mut out = Vec::new();
        self.collect(&mut out);
        out
    }

    fn collect(&self, out: &mut Vec<String>) {
        match self {
            Layout::Pane { pane } => out.push(pane.clone()),
            Layout::Split { first, second, .. } => {
                first.collect(out);
                second.collect(out);
            }
        }
    }

    /// Replaces the leaf `target` with a split of `target` and `new_pane`.
    pub fn split(&mut self, target: &str, new_pane: &str, direction: Direction, ratio: f32) -> bool {
        match self {
            Layout::Pane { pane } if pane == target => {
                let old = Layout::Pane { pane: pane.clone() };
                *self = Layout::Split {
                    direction,
                    ratio: ratio.clamp(0.1, 0.9),
                    first: Box::new(old),
                    second: Box::new(Layout::Pane { pane: new_pane.to_string() }),
                };
                true
            }
            Layout::Pane { .. } => false,
            Layout::Split { first, second, .. } => {
                first.split(target, new_pane, direction, ratio) || second.split(target, new_pane, direction, ratio)
            }
        }
    }

    /// Removes the leaf `target`, giving its space to its sibling. Returns
    /// `None` when `target` was the only pane.
    pub fn remove(self, target: &str) -> Option<Layout> {
        match self {
            Layout::Pane { pane } if pane == target => None,
            leaf @ Layout::Pane { .. } => Some(leaf),
            Layout::Split { direction, ratio, first, second } => match (first.remove(target), second.remove(target)) {
                (Some(a), Some(b)) => Some(Layout::Split { direction, ratio, first: Box::new(a), second: Box::new(b) }),
                (Some(a), None) => Some(a),
                (None, Some(b)) => Some(b),
                (None, None) => None,
            },
        }
    }

    /// Changes the ratio of the nearest enclosing split of `target` that runs
    /// in `direction`. A positive `delta` grows the first side.
    pub fn adjust(&mut self, target: &str, direction: Direction, delta: f32) -> bool {
        match self {
            Layout::Pane { .. } => false,
            Layout::Split { direction: d, ratio, first, second } => {
                if first.adjust(target, direction, delta) || second.adjust(target, direction, delta) {
                    return true;
                }
                if *d == direction && (first.contains(target) || second.contains(target)) {
                    *ratio = (*ratio + delta).clamp(0.1, 0.9);
                    return true;
                }
                false
            }
        }
    }

    pub fn contains(&self, target: &str) -> bool {
        match self {
            Layout::Pane { pane } => pane == target,
            Layout::Split { first, second, .. } => first.contains(target) || second.contains(target),
        }
    }
}

// ---------------------------------------------------------------------------
// Tabs, workspaces, sessions
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct TabInfo {
    pub id: String,
    pub workspace: String,
    pub session: String,
    pub name: String,
    /// `null` only for the instant between a tab's creation and its first pane.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub layout: Option<Layout>,
    pub panes: Vec<PaneInfo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub focused_pane: Option<String>,
    pub rollup: Rollup,
}

/// A git worktree backing a workspace.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Eq)]
pub struct WorktreeInfo {
    /// The main checkout the worktree belongs to.
    pub repo: String,
    pub branch: String,
    /// Where the worktree was checked out. Same as the workspace's `path`.
    pub path: String,
    /// The commit or branch the worktree's branch started from, if it was
    /// created by this call.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct WorkspaceInfo {
    pub id: String,
    pub session: String,
    pub name: String,
    /// The project directory. New panes start here.
    pub path: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worktree: Option<WorktreeInfo>,
    /// Current git branch of `path`, when it is inside a repository.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    pub tabs: Vec<TabInfo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_tab: Option<String>,
    pub rollup: Rollup,
    pub created_at_ms: u64,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct SessionInfo {
    pub id: String,
    pub name: String,
    pub workspaces: Vec<WorkspaceInfo>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub active_workspace: Option<String>,
    pub rollup: Rollup,
    pub created_at_ms: u64,
}

/// What the UI is showing. Shared by every attached client, so an agent can
/// bring a tab in front of the user with `tab.focus`.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default, PartialEq, Eq)]
pub struct Focus {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tab: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
}

/// The whole hierarchy in one object, as returned by `tree.get`.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct Tree {
    /// Increases every time anything in the tree changes.
    pub rev: u64,
    pub sessions: Vec<SessionInfo>,
    pub agents: Vec<AgentEntry>,
    pub focus: Focus,
}

impl Tree {
    pub fn panes(&self) -> impl Iterator<Item = &PaneInfo> {
        self.sessions.iter().flat_map(|s| s.workspaces.iter()).flat_map(|w| w.tabs.iter()).flat_map(|t| t.panes.iter())
    }

    pub fn tabs(&self) -> impl Iterator<Item = &TabInfo> {
        self.sessions.iter().flat_map(|s| s.workspaces.iter()).flat_map(|w| w.tabs.iter())
    }

    pub fn workspaces(&self) -> impl Iterator<Item = &WorkspaceInfo> {
        self.sessions.iter().flat_map(|s| s.workspaces.iter())
    }

    pub fn pane(&self, id: &str) -> Option<&PaneInfo> {
        self.panes().find(|p| p.id == id)
    }

    pub fn tab(&self, id: &str) -> Option<&TabInfo> {
        self.tabs().find(|t| t.id == id)
    }

    pub fn workspace(&self, id: &str) -> Option<&WorkspaceInfo> {
        self.workspaces().find(|w| w.id == id)
    }
}

// ---------------------------------------------------------------------------
// Saved layouts
// ---------------------------------------------------------------------------

/// A reusable arrangement of tabs and panes. Stored as
/// `layouts/<name>.json` in the config directory and applied with
/// `workspace.create` (`layout`) or `layout.apply`.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Default)]
pub struct LayoutSpec {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    pub tabs: Vec<TabSpec>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
pub struct TabSpec {
    pub name: String,
    pub root: PaneSpec,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(tag = "type", rename_all = "lowercase")]
pub enum PaneSpec {
    Pane {
        /// Command to run instead of the default shell.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        command: Option<Vec<String>>,
        /// Working directory, relative to the workspace path.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        cwd: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        title: Option<String>,
        /// Start an agent in this pane once its shell is ready.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        agent: Option<AgentSpec>,
        #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
        env: BTreeMap<String, String>,
    },
    Split {
        direction: Direction,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        ratio: Option<f32>,
        first: Box<PaneSpec>,
        second: Box<PaneSpec>,
    },
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Eq)]
pub struct AgentSpec {
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub args: Vec<String>,
}

#[cfg(test)]
mod tests {
    use super::*;

    fn leaf(id: &str) -> Layout {
        Layout::Pane { pane: id.into() }
    }

    #[test]
    fn split_and_remove_round_trip() {
        let mut l = leaf("p1");
        assert!(l.split("p1", "p2", Direction::Right, 0.5));
        assert!(l.split("p2", "p3", Direction::Down, 0.5));
        assert_eq!(l.panes(), vec!["p1", "p2", "p3"]);
        let l = l.remove("p2").unwrap();
        assert_eq!(l.panes(), vec!["p1", "p3"]);
        let l = l.remove("p1").unwrap();
        assert_eq!(l, leaf("p3"));
        assert!(l.remove("p3").is_none());
    }

    #[test]
    fn adjust_changes_nearest_matching_split() {
        let mut l = leaf("p1");
        l.split("p1", "p2", Direction::Right, 0.5);
        l.split("p2", "p3", Direction::Down, 0.5);
        assert!(l.adjust("p3", Direction::Right, 0.2));
        match &l {
            Layout::Split { ratio, .. } => assert!((ratio - 0.7).abs() < 1e-6),
            _ => panic!(),
        }
        assert!(!leaf("p1").adjust("p1", Direction::Right, 0.1));
    }

    #[test]
    fn rollup_prefers_the_state_that_needs_attention() {
        let mut r = Rollup::default();
        r.add(AgentState::Working);
        assert_eq!(r.state, AgentState::Working);
        r.add(AgentState::Done);
        assert_eq!(r.state, AgentState::Done);
        r.add(AgentState::Blocked);
        r.add(AgentState::Idle);
        assert_eq!(r.state, AgentState::Blocked);
        assert_eq!(r.total(), 4);
    }

    #[test]
    fn state_wire_format_is_lowercase() {
        assert_eq!(serde_json::to_string(&AgentState::Blocked).unwrap(), "\"blocked\"");
        assert_eq!(AgentState::parse("DONE"), Some(AgentState::Done));
        assert_eq!(AgentState::parse("nope"), None);
    }
}
