//! Every JSON-RPC method with its parameter and result types.
//!
//! The `methods!` table at the bottom is the single list of methods. The
//! daemon dispatches on it, the client is typed by it, and `api.schema`
//! documents it.

use crate::model::*;
use schemars::JsonSchema;
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use std::collections::BTreeMap;

/// A JSON-RPC method: a name, a params type and a result type.
pub trait Method {
    const NAME: &'static str;
    const SUMMARY: &'static str;
    type Params: Serialize + DeserializeOwned + JsonSchema;
    type Result: Serialize + DeserializeOwned + JsonSchema;
}

fn yes() -> bool {
    true
}

/// A method that takes no parameters, or returns nothing.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default, PartialEq, Eq)]
pub struct Empty {}

// ---------------------------------------------------------------------------
// server
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PingResult {
    pub pong: bool,
    pub version: String,
    pub protocol: u32,
    pub pid: u32,
    pub uptime_ms: u64,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct ServerInfo {
    pub version: String,
    pub protocol: u32,
    pub pid: u32,
    pub socket: String,
    pub config_dir: String,
    pub state_dir: String,
    pub started_at_ms: u64,
    pub sessions: u32,
    pub workspaces: u32,
    pub tabs: u32,
    pub panes: u32,
    pub agents: u32,
    /// Connections with an open `events.subscribe` stream.
    pub subscribers: u32,
    /// How many of those are interactive UIs.
    pub ui_clients: u32,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct ReloadConfigResult {
    /// Problems found in the config files. The daemon keeps its previous
    /// value for anything it could not read.
    pub warnings: Vec<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct ShutdownParams {
    /// Required when panes are still running, because stopping the daemon
    /// ends every process it owns.
    #[serde(default)]
    pub force: bool,
    /// Also forget the saved workspaces, so the next start is empty.
    /// Without it the daemon reopens them when it starts again.
    #[serde(default)]
    pub forget: bool,
}

// ---------------------------------------------------------------------------
// session
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct SessionCreateParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct SessionRef {
    /// Session id or name.
    pub session: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct SessionRenameParams {
    pub session: String,
    pub name: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct SessionListResult {
    pub sessions: Vec<SessionInfo>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct CloseResult {
    /// How many panes were closed (their processes get SIGHUP).
    pub closed_panes: u32,
}

// ---------------------------------------------------------------------------
// workspace and worktree
// ---------------------------------------------------------------------------

/// Ask for the workspace to live in a new git worktree.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorktreeSpec {
    /// Branch to check out. Created from `base` if it does not exist.
    pub branch: String,
    /// The repository. Defaults to the workspace `path`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub repo: Option<String>,
    /// Commit or branch to start a new branch from. Defaults to `HEAD`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base: Option<String>,
    /// Where to put the worktree. Defaults to
    /// `<worktrees.directory>/<repo name>/<branch>`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct WorkspaceCreateParams {
    /// Session id or name. Defaults to the focused session.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session: Option<String>,
    /// Defaults to the directory name.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    /// Project directory. Defaults to the daemon's home directory.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worktree: Option<WorktreeSpec>,
    /// Name of a saved layout to open. Without it the workspace gets one tab
    /// with one shell.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub layout: Option<String>,
    /// Bring the new workspace in front of the user.
    #[serde(default)]
    pub focus: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorkspaceRef {
    /// Workspace id or name.
    pub workspace: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct WorkspaceListParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorkspaceListResult {
    pub workspaces: Vec<WorkspaceInfo>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorkspaceRenameParams {
    pub workspace: String,
    pub name: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorkspaceCloseParams {
    pub workspace: String,
    /// Also run `git worktree remove` when the workspace is a worktree.
    #[serde(default)]
    pub remove_worktree: bool,
    /// Passed to `git worktree remove --force` (discards uncommitted changes).
    #[serde(default)]
    pub force: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorktreeCreateParams {
    /// Any directory inside the repository.
    pub repo: String,
    pub branch: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    /// Open a workspace on the new worktree. On by default.
    #[serde(default = "yes")]
    pub open: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session: Option<String>,
    /// Workspace name. Defaults to `<repo name>/<branch>`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub layout: Option<String>,
    #[serde(default)]
    pub focus: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorktreeCreateResult {
    pub worktree: WorktreeInfo,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<WorkspaceInfo>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorktreeListParams {
    pub repo: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorktreeEntry {
    pub path: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub branch: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub head: Option<String>,
    /// True for the repository's main checkout.
    pub main: bool,
    /// Id of the workspace opened on this worktree, if any.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorktreeListResult {
    pub worktrees: Vec<WorktreeEntry>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct WorktreeRemoveParams {
    /// Remove the worktree behind this workspace, and close the workspace.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
    /// Or name the worktree by its path.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub path: Option<String>,
    #[serde(default)]
    pub force: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WorktreeRemoveResult {
    pub path: String,
    pub closed_panes: u32,
}

// ---------------------------------------------------------------------------
// tab
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct TabCreateParams {
    /// Workspace id or name. Defaults to the focused workspace.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    /// Command for the tab's first pane. Defaults to the shell.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cwd: Option<String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    #[serde(default)]
    pub focus: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct TabRef {
    /// Tab id, or `<workspace>/<tab name>`.
    pub tab: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct TabListParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct TabListResult {
    pub tabs: Vec<TabInfo>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct TabRenameParams {
    pub tab: String,
    pub name: String,
}

// ---------------------------------------------------------------------------
// pane
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneSplitParams {
    /// The pane to split. Defaults to the focused pane.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    pub direction: Direction,
    /// Share of the space the existing pane keeps. Defaults to 0.5.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ratio: Option<f32>,
    /// Command for the new pane. Defaults to the shell.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command: Option<Vec<String>>,
    /// Defaults to the working directory of the pane being split.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cwd: Option<String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
    /// Move the UI's focus to the new pane.
    #[serde(default)]
    pub focus: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct PaneRef {
    /// Pane id. Defaults to the focused pane.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct PaneListParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tab: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneListResult {
    pub panes: Vec<PaneInfo>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneResizeParams {
    pub pane: String,
    pub rows: u16,
    pub cols: u16,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneAdjustParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    /// Which split to change: `right` moves a vertical divider, `down` a
    /// horizontal one.
    pub direction: Direction,
    /// Added to the split's ratio. Positive grows the left or upper side.
    pub delta: f32,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneRenameParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    pub title: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneSendTextParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    pub text: String,
    /// Press Enter after the text.
    #[serde(default)]
    pub enter: bool,
    /// Wrap the text in bracketed-paste markers. Defaults to doing so when
    /// the program in the pane has asked for bracketed paste.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub paste: Option<bool>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneSendKeysParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    /// Key names such as `Enter`, `Escape`, `Tab`, `Up`, `C-c`, `M-x`, `F5`,
    /// or literal text. See `paddock_proto::keys`.
    pub keys: Vec<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneWriteParams {
    pub pane: String,
    /// Raw bytes for the pane's terminal, base64-encoded.
    pub data: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct WriteResult {
    pub bytes: u32,
}

/// Which text `pane.read` and `agent.read` return.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq, Default)]
#[serde(rename_all = "kebab-case")]
pub enum ReadSource {
    /// Scrollback plus screen, with soft-wrapped rows joined back into the
    /// lines the program printed. The default.
    #[default]
    RecentUnwrapped,
    /// Scrollback plus screen, one line per terminal row.
    Recent,
    /// Only what is on the screen now.
    Visible,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct PaneReadParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    /// How many lines from the end. Defaults to 100.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub lines: Option<u32>,
    #[serde(default)]
    pub source: ReadSource,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct ReadResult {
    pub pane: String,
    pub source: ReadSource,
    pub lines: u32,
    pub text: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneSnapshotParams {
    pub pane: String,
    /// Rows to scroll back from the live screen. 0 or absent is the live screen.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scrollback: Option<u32>,
}

/// Enough to redraw a pane from nothing: used by a UI when it attaches.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneSnapshot {
    pub pane: String,
    pub rows: u16,
    pub cols: u16,
    /// Escape sequences that paint the screen and restore the terminal's
    /// input modes, base64-encoded. Feed them to a fresh terminal emulator.
    pub data: String,
    /// Sequence number of the last `pane.output` event already contained in
    /// `data`. Skip events up to and including it.
    pub seq: u64,
    pub alternate_screen: bool,
    pub cursor_row: u16,
    pub cursor_col: u16,
    pub hide_cursor: bool,
    /// Rows available above the live screen.
    pub scrollback_len: u32,
    /// Offset actually used for this snapshot (clamped to `scrollback_len`).
    pub scrollback: u32,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneRunParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    /// A shell command line. It is typed into the pane followed by Enter.
    pub command: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneWaitOutputParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    /// Regular expression, matched against each unwrapped line.
    pub regex: String,
    /// Defaults to 60000. 0 waits without limit.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout_ms: Option<u64>,
    /// How many recent lines to search. Defaults to 200.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub lines: Option<u32>,
    /// Also accept a line that was already on screen. Off by default: only
    /// lines that appeared after the last command was sent to the pane with
    /// `pane.run`, `pane.send_text` (with `enter`) or `agent.prompt` count,
    /// or after this call started if there was none. That way a result left
    /// over from an earlier run is not mistaken for the new one.
    #[serde(default)]
    pub include_existing: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WaitOutputResult {
    pub pane: String,
    pub matched: bool,
    pub timed_out: bool,
    /// The line that matched.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub line: Option<String>,
    pub elapsed_ms: u64,
}

/// The socket form of the status protocol, for agent hooks that would rather
/// run `agent-ctl status set blocked` than print an escape sequence.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct PaneReportStateParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    pub state: AgentState,
    /// Agent kind, if the reporter knows it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<String>,
    /// Forget the report after this long and fall back to detection.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ttl_ms: Option<u64>,
    /// Forget the report as soon as something is typed into the pane. For
    /// "blocked": agents have a hook for asking, but none for being answered.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub until_input: bool,
    /// Process id of the program making the call, when it runs inside the
    /// pane. A report holds for as long as the program in the pane's
    /// foreground stays the same. A reporter that is itself that program
    /// (`agent-ctl status set` typed at a prompt) is about to exit, so the
    /// daemon then ties the report to whatever has the foreground next.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reporter_pid: Option<u32>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct PaneClearStateParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
}

// ---------------------------------------------------------------------------
// layout
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct LayoutExportParams {
    pub workspace: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct LayoutApplyParams {
    /// Workspace to add the layout's tabs to.
    pub workspace: String,
    /// Name of a file in `layouts/`, without `.json`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    /// Or the layout itself.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub spec: Option<LayoutSpec>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct LayoutSaveParams {
    pub workspace: String,
    /// Written to `layouts/<name>.json` in the config directory.
    pub name: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct LayoutSaveResult {
    pub path: String,
    pub spec: LayoutSpec,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct LayoutListResult {
    pub layouts: Vec<String>,
}

// ---------------------------------------------------------------------------
// agent
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentStartParams {
    /// Unique name: lowercase letter, then up to 31 of `a-z 0-9 _ -`.
    pub name: String,
    /// A key of `agents.json` (`claude`, `codex`, `opencode`, `aider`, ...),
    /// or any label when `command` is given.
    pub kind: String,
    /// Pane to start in. Its shell must be idle at the prompt. Without it a
    /// new pane is split off `from_pane`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
    /// Pane to split when `pane` is absent. Defaults to the focused pane.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub from_pane: Option<String>,
    /// Direction of that split. Defaults to `right`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub split: Option<Direction>,
    /// Extra arguments appended to the kind's launch command.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub args: Vec<String>,
    /// Replaces the kind's launch command.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cwd: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentRef {
    /// Agent name or pane id.
    pub agent: String,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct AgentListParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentListResult {
    pub agents: Vec<AgentEntry>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentPromptParams {
    pub agent: String,
    /// The instruction. It is pasted into the agent's terminal.
    pub text: String,
    /// Block until the agent stops working: it reaches one of `until`.
    #[serde(default)]
    pub wait: bool,
    /// States that end the wait. Defaults to `blocked`, `done` and `idle`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub until: Option<Vec<AgentState>>,
    /// Defaults to 600000 (ten minutes). 0 waits without limit.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout_ms: Option<u64>,
    /// Press Enter after pasting. On by default.
    #[serde(default = "yes")]
    pub submit: bool,
    /// Inject even when the agent is blocked on a question.
    #[serde(default)]
    pub force: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct WaitResult {
    pub agent: String,
    pub pane: String,
    pub state: StateInfo,
    pub timed_out: bool,
    /// Whether the agent was seen in `working` during the wait. False with
    /// `timed_out: false` means it was already at rest.
    pub observed_working: bool,
    pub elapsed_ms: u64,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentPromptResult {
    pub agent: String,
    pub pane: String,
    pub state: StateInfo,
    /// Present when `wait` was set.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub wait: Option<WaitResult>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentReadParams {
    pub agent: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub lines: Option<u32>,
    #[serde(default)]
    pub source: ReadSource,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentWaitParams {
    pub agent: String,
    /// The wait ends when the agent is in any of these states. `done` and
    /// `idle` both mean "at rest" and each satisfies the other.
    pub until: Vec<AgentState>,
    /// Defaults to 600000. 0 waits without limit.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout_ms: Option<u64>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentSendKeysParams {
    pub agent: String,
    pub keys: Vec<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentStopParams {
    pub agent: String,
    /// Close the pane instead of sending Ctrl-C.
    #[serde(default)]
    pub kill: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentRenameParams {
    pub agent: String,
    pub name: String,
}

/// Why a pane is in the state it is in. For debugging detection rules.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct AgentExplain {
    pub pane: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent: Option<AgentInfo>,
    pub state: StateInfo,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub foreground: Option<ProcessInfo>,
    /// True when the pane's own shell is in the foreground (nothing running).
    pub shell_idle: bool,
    /// The last explicit report (OSC or socket), if one is in force.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reported: Option<StateInfo>,
    pub last_output_ms_ago: Option<u64>,
    pub last_input_ms_ago: Option<u64>,
    /// The screen text the rules were matched against.
    pub region: Vec<String>,
    /// One line per decision the engine took.
    pub notes: Vec<String>,
}

// ---------------------------------------------------------------------------
// events
// ---------------------------------------------------------------------------

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq, Hash)]
#[serde(rename_all = "lowercase")]
pub enum Topic {
    /// Structure: things created, closed, renamed, focused, exited.
    Tree,
    /// Agent state changes and agent detection.
    State,
    /// Raw terminal output of panes. High volume.
    Output,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Default)]
pub struct SubscribeParams {
    /// Defaults to `tree` and `state`.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub topics: Vec<Topic>,
    /// Limit `state` and `output` events to these panes.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub panes: Option<Vec<String>>,
    /// Set by interactive UIs. While one is attached, a pane that finishes
    /// in the focused tab goes straight to `idle` instead of `done`.
    #[serde(default)]
    pub ui: bool,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct SubscribeResult {
    pub subscription: String,
    /// Tree revision at the moment the subscription started.
    pub rev: u64,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
pub struct FocusParams {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workspace: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tab: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pane: Option<String>,
}

// ---------------------------------------------------------------------------
// The method table
// ---------------------------------------------------------------------------

/// One row of the generated API reference.
pub struct MethodDoc {
    pub name: &'static str,
    pub summary: &'static str,
    pub params: schemars::Schema,
    pub result: schemars::Schema,
}

macro_rules! methods {
    ($( $ty:ident = $name:literal ($params:ty) -> $result:ty : $summary:literal ; )+) => {
        $(
            #[doc = $summary]
            pub struct $ty;
            impl Method for $ty {
                const NAME: &'static str = $name;
                const SUMMARY: &'static str = $summary;
                type Params = $params;
                type Result = $result;
            }
        )+

        /// Names of all methods, in documentation order.
        pub const METHOD_NAMES: &[&str] = &[$($name),+];

        /// Every method with JSON Schemas for its params and result. Shared
        /// definitions accumulate in `generator`.
        pub fn catalog(generator: &mut schemars::SchemaGenerator) -> Vec<MethodDoc> {
            vec![$(
                MethodDoc {
                    name: $name,
                    summary: $summary,
                    params: generator.subschema_for::<$params>(),
                    result: generator.subschema_for::<$result>(),
                }
            ),+]
        }
    };
}

methods! {
    // server
    Ping = "server.ping" (Empty) -> PingResult
        : "Liveness check. Also returns the daemon's version and uptime.";
    ServerInfoMethod = "server.info" (Empty) -> ServerInfo
        : "Where the daemon keeps its socket, config and state, and how much it is running.";
    ServerShutdown = "server.shutdown" (ShutdownParams) -> Empty
        : "Stop the daemon. Every pane's process ends with it, so `force` is required while panes are alive.";
    ServerReloadConfig = "server.reload_config" (Empty) -> ReloadConfigResult
        : "Re-read the config directory (agents.json, config.json, mods, layouts).";
    ApiSchema = "api.schema" (Empty) -> serde_json::Value
        : "This API as an OpenRPC document.";
    TreeGet = "tree.get" (Empty) -> Tree
        : "The whole hierarchy with states and rollups, in one call.";
    FocusSet = "focus.set" (FocusParams) -> Focus
        : "Point the UI at a session, workspace, tab or pane. The most specific field given wins.";

    // session
    SessionCreate = "session.create" (SessionCreateParams) -> SessionInfo
        : "Create a session, the top-level namespace.";
    SessionList = "session.list" (Empty) -> SessionListResult
        : "List sessions with everything in them.";
    SessionGet = "session.get" (SessionRef) -> SessionInfo
        : "One session.";
    SessionRename = "session.rename" (SessionRenameParams) -> SessionInfo
        : "Rename a session.";
    SessionClose = "session.close" (SessionRef) -> CloseResult
        : "Close a session and every pane in it.";

    // workspace
    WorkspaceCreate = "workspace.create" (WorkspaceCreateParams) -> WorkspaceInfo
        : "Open a workspace on a project directory, optionally in a new git worktree and with a saved layout.";
    WorkspaceList = "workspace.list" (WorkspaceListParams) -> WorkspaceListResult
        : "List workspaces.";
    WorkspaceGet = "workspace.get" (WorkspaceRef) -> WorkspaceInfo
        : "One workspace.";
    WorkspaceRename = "workspace.rename" (WorkspaceRenameParams) -> WorkspaceInfo
        : "Rename a workspace.";
    WorkspaceClose = "workspace.close" (WorkspaceCloseParams) -> CloseResult
        : "Close a workspace and its panes, optionally removing its git worktree.";

    // worktree
    WorktreeCreate = "worktree.create" (WorktreeCreateParams) -> WorktreeCreateResult
        : "Run `git worktree add` so an agent gets its own checkout, and open a workspace on it.";
    WorktreeList = "worktree.list" (WorktreeListParams) -> WorktreeListResult
        : "List a repository's worktrees and which workspaces are open on them.";
    WorktreeRemove = "worktree.remove" (WorktreeRemoveParams) -> WorktreeRemoveResult
        : "Run `git worktree remove` and close the workspace that was open on it.";

    // tab
    TabCreate = "tab.create" (TabCreateParams) -> TabInfo
        : "Add a tab with one pane to a workspace.";
    TabList = "tab.list" (TabListParams) -> TabListResult
        : "List tabs.";
    TabGet = "tab.get" (TabRef) -> TabInfo
        : "One tab.";
    TabRename = "tab.rename" (TabRenameParams) -> TabInfo
        : "Rename a tab.";
    TabClose = "tab.close" (TabRef) -> CloseResult
        : "Close a tab and its panes.";

    // pane
    PaneSplit = "pane.split" (PaneSplitParams) -> PaneInfo
        : "Create a new PTY pane beside (`right`) or below (`down`) an existing one.";
    PaneList = "pane.list" (PaneListParams) -> PaneListResult
        : "List panes, optionally limited to a session, workspace or tab.";
    PaneGet = "pane.get" (PaneRef) -> PaneInfo
        : "One pane.";
    PaneClose = "pane.close" (PaneRef) -> CloseResult
        : "Close a pane. Its process gets SIGHUP.";
    PaneResize = "pane.resize" (PaneResizeParams) -> Empty
        : "Set a pane's terminal size in rows and columns.";
    PaneAdjust = "pane.adjust" (PaneAdjustParams) -> TabInfo
        : "Move the divider of the split that contains a pane.";
    PaneRename = "pane.rename" (PaneRenameParams) -> PaneInfo
        : "Set a pane's title.";
    PaneSendText = "pane.send_text" (PaneSendTextParams) -> WriteResult
        : "Type text into a pane, optionally followed by Enter.";
    PaneSendKeys = "pane.send_keys" (PaneSendKeysParams) -> WriteResult
        : "Press named keys in a pane.";
    PaneWrite = "pane.write" (PaneWriteParams) -> WriteResult
        : "Write raw bytes to a pane's terminal. What a UI sends for keystrokes.";
    PaneRun = "pane.run" (PaneRunParams) -> WriteResult
        : "Type a shell command into a pane and press Enter.";
    PaneRead = "pane.read" (PaneReadParams) -> ReadResult
        : "Recent terminal output of a pane as plain text.";
    PaneSnapshotMethod = "pane.snapshot" (PaneSnapshotParams) -> PaneSnapshot
        : "The pane's screen as escape sequences, for a UI that is attaching.";
    PaneWaitOutput = "pane.wait_output" (PaneWaitOutputParams) -> WaitOutputResult
        : "Block until a line of the pane's output matches a regular expression.";
    PaneReportState = "pane.report_state" (PaneReportStateParams) -> StateInfo
        : "Report an agent's state from a hook. Overrides detection until the next report or until the program exits.";
    PaneClearState = "pane.clear_state" (PaneClearStateParams) -> StateInfo
        : "Drop the reported state and go back to detection.";

    // layout
    LayoutList = "layout.list" (Empty) -> LayoutListResult
        : "Names of the saved layouts in the config directory.";
    LayoutExport = "layout.export" (LayoutExportParams) -> LayoutSpec
        : "A workspace's current tabs and splits as a layout.";
    LayoutSave = "layout.save" (LayoutSaveParams) -> LayoutSaveResult
        : "Export a workspace's arrangement to `layouts/<name>.json`.";
    LayoutApply = "layout.apply" (LayoutApplyParams) -> WorkspaceInfo
        : "Add a layout's tabs and panes to a workspace.";

    // agent
    AgentStart = "agent.start" (AgentStartParams) -> AgentEntry
        : "Launch a named agent CLI in a pane.";
    AgentList = "agent.list" (AgentListParams) -> AgentListResult
        : "Named agents and their states.";
    AgentGet = "agent.get" (AgentRef) -> AgentEntry
        : "One agent, by name or pane id.";
    AgentPrompt = "agent.prompt" (AgentPromptParams) -> AgentPromptResult
        : "Inject a prompt into an agent's terminal, optionally blocking until it leaves `working`.";
    AgentRead = "agent.read" (AgentReadParams) -> ReadResult
        : "Recent unwrapped terminal output of an agent.";
    AgentWait = "agent.wait" (AgentWaitParams) -> WaitResult
        : "Block until an agent reaches one of the given states.";
    AgentSendKeys = "agent.send_keys" (AgentSendKeysParams) -> WriteResult
        : "Press named keys in an agent's pane, for example to answer a permission prompt.";
    AgentStop = "agent.stop" (AgentStopParams) -> AgentEntry
        : "Interrupt an agent with Ctrl-C, or close its pane with `kill`.";
    AgentRename = "agent.rename" (AgentRenameParams) -> AgentEntry
        : "Rename an agent.";
    AgentExplainMethod = "agent.explain" (AgentRef) -> AgentExplain
        : "Why the agent is in its current state: the process seen, the rule matched, the screen text used.";

    // events
    EventsSubscribe = "events.subscribe" (SubscribeParams) -> SubscribeResult
        : "Turn this connection into an event stream. After the response, the daemon sends `event` notifications.";
}
