//! Command-line grammar.

use clap::{Parser, Subcommand, ValueEnum};
use paddock_proto::{AgentState, Direction, ReadSource, Topic};

#[derive(Parser)]
#[command(
    name = "agent-ctl",
    version,
    about = "Control the paddock daemon: workspaces, panes and agents",
    after_help = "Inside a pane, commands default to that pane ($PADDOCK_PANE_ID).\nExit codes: 0 ok, 1 error, 124 a wait timed out."
)]
pub struct Cli {
    /// Daemon socket. Defaults to $PADDOCK_SOCKET, then the per-user default.
    #[arg(long, global = true, value_name = "PATH")]
    pub socket: Option<String>,

    /// Print results as JSON.
    #[arg(long, global = true)]
    pub json: bool,

    #[command(subcommand)]
    pub command: Command,
}

#[derive(Subcommand)]
pub enum Command {
    /// Start, stop and inspect the daemon
    #[command(subcommand)]
    Server(ServerCmd),
    /// Show everything: sessions, workspaces, tabs, panes and their states
    Tree,
    /// Sessions: top-level namespaces
    #[command(subcommand)]
    Session(SessionCmd),
    /// Workspaces: one per project directory or git worktree
    #[command(subcommand)]
    Workspace(WorkspaceCmd),
    /// Git worktrees, so agents do not edit the same files
    #[command(subcommand)]
    Worktree(WorktreeCmd),
    /// Tabs: named groups of panes in a workspace
    #[command(subcommand)]
    Tab(TabCmd),
    /// Panes: terminals running a shell, a command or an agent
    #[command(subcommand)]
    Pane(PaneCmd),
    /// Agents: start, prompt, read and wait on agent CLIs in panes
    #[command(subcommand)]
    Agent(AgentCmd),
    /// Report this pane's state (for agent hooks)
    #[command(subcommand)]
    Status(StatusCmd),
    /// Let an agent CLI report its own state, through its hooks
    #[command(subcommand)]
    Integration(IntegrationCmd),
    /// Called by the hooks `integration install` writes; reads the hook's JSON
    /// from stdin
    #[command(hide = true)]
    Hook { kind: String },
    /// Saved arrangements of tabs and panes
    #[command(subcommand)]
    Layout(LayoutCmd),
    /// The plain-text config directory
    #[command(subcommand)]
    Config(ConfigCmd),
    /// Print events as they happen
    Events {
        /// tree, state or output (repeatable). Default: tree and state
        #[arg(long = "topic", value_enum)]
        topics: Vec<TopicArg>,
        /// Only events about these panes (repeatable)
        #[arg(long = "pane")]
        panes: Vec<String>,
    },
    /// The JSON-RPC API itself
    #[command(subcommand)]
    Api(ApiCmd),
}

#[derive(Subcommand)]
pub enum ServerCmd {
    /// Start the daemon in the background if it is not running
    Start,
    /// Say whether the daemon is running and what it holds
    Status,
    /// Stop the daemon. Ends every pane, so --force is needed while any run.
    /// The workspaces are reopened at the next start unless --forget is given
    Stop {
        #[arg(long)]
        force: bool,
        /// Do not bring the workspaces back at the next start
        #[arg(long)]
        forget: bool,
    },
    /// Print the daemon's log
    Log,
}

#[derive(Subcommand)]
pub enum SessionCmd {
    Create {
        name: Option<String>,
    },
    List,
    Rename {
        session: String,
        name: String,
    },
    /// Close a session and every pane in it
    Close {
        session: String,
    },
    Focus {
        session: String,
    },
}

#[derive(Subcommand)]
pub enum WorkspaceCmd {
    /// Open a workspace on a directory (default: the current one)
    Create {
        #[arg(long)]
        path: Option<String>,
        #[arg(long)]
        name: Option<String>,
        #[arg(long)]
        session: Option<String>,
        /// Put the workspace in a new git worktree on this branch
        #[arg(long, value_name = "BRANCH")]
        worktree: Option<String>,
        /// Start a new branch from this commit or branch (default HEAD)
        #[arg(long, requires = "worktree")]
        base: Option<String>,
        /// Repository for the worktree (default: --path)
        #[arg(long, requires = "worktree")]
        repo: Option<String>,
        /// Where to check the worktree out
        #[arg(long, requires = "worktree")]
        worktree_path: Option<String>,
        /// Open a saved layout instead of one tab with a shell
        #[arg(long)]
        layout: Option<String>,
        /// Bring it in front in the UI
        #[arg(long)]
        focus: bool,
    },
    List {
        #[arg(long)]
        session: Option<String>,
    },
    Get {
        workspace: Option<String>,
    },
    Rename {
        workspace: String,
        name: String,
    },
    /// Close a workspace and its panes
    Close {
        workspace: String,
        /// Also remove its git worktree
        #[arg(long)]
        remove_worktree: bool,
        /// Remove the worktree even with uncommitted changes
        #[arg(long)]
        force: bool,
    },
    Focus {
        workspace: String,
    },
}

#[derive(Subcommand)]
pub enum WorktreeCmd {
    /// git worktree add, then open a workspace on it
    Create {
        #[arg(long)]
        branch: String,
        /// Any directory inside the repository (default: the current one)
        #[arg(long, alias = "cwd")]
        repo: Option<String>,
        #[arg(long)]
        base: Option<String>,
        #[arg(long)]
        path: Option<String>,
        /// Only create the worktree; do not open a workspace
        #[arg(long)]
        no_open: bool,
        #[arg(long)]
        session: Option<String>,
        #[arg(long)]
        name: Option<String>,
        #[arg(long)]
        layout: Option<String>,
        #[arg(long)]
        focus: bool,
    },
    List {
        #[arg(long, alias = "cwd")]
        repo: Option<String>,
    },
    /// git worktree remove, closing the workspace open on it
    Remove {
        #[arg(long)]
        workspace: Option<String>,
        #[arg(long, conflicts_with = "workspace")]
        path: Option<String>,
        #[arg(long)]
        force: bool,
    },
}

#[derive(Subcommand)]
pub enum TabCmd {
    /// Add a tab; give a command after `--` to run it instead of a shell
    Create {
        #[arg(long)]
        workspace: Option<String>,
        #[arg(long)]
        name: Option<String>,
        #[arg(long)]
        cwd: Option<String>,
        #[arg(long)]
        focus: bool,
        #[arg(last = true)]
        command: Vec<String>,
    },
    List {
        #[arg(long)]
        workspace: Option<String>,
    },
    Rename {
        tab: String,
        name: String,
    },
    Close {
        tab: String,
    },
    Focus {
        tab: String,
    },
}

#[derive(Subcommand)]
pub enum PaneCmd {
    /// Create a new pane beside or below another; prints its id
    Split {
        #[arg(long, value_enum)]
        direction: DirectionArg,
        /// Pane to split (default: the current pane)
        #[arg(long)]
        pane: Option<String>,
        /// Share of the space the existing pane keeps (default 0.5)
        #[arg(long)]
        ratio: Option<f32>,
        #[arg(long)]
        cwd: Option<String>,
        #[arg(long)]
        title: Option<String>,
        /// Move the UI's focus to the new pane
        #[arg(long)]
        focus: bool,
        /// Command to run instead of a shell
        #[arg(last = true)]
        command: Vec<String>,
    },
    List {
        #[arg(long)]
        session: Option<String>,
        #[arg(long)]
        workspace: Option<String>,
        #[arg(long)]
        tab: Option<String>,
    },
    Get {
        pane: Option<String>,
    },
    /// Print the id of the pane this command runs in
    Current,
    Close {
        pane: Option<String>,
    },
    Focus {
        pane: String,
    },
    Resize {
        pane: String,
        rows: u16,
        cols: u16,
    },
    Rename {
        title: String,
        #[arg(long)]
        pane: Option<String>,
    },
    /// Type text into a pane
    SendText {
        text: String,
        #[arg(long)]
        pane: Option<String>,
        /// Press Enter afterwards
        #[arg(long)]
        enter: bool,
    },
    /// Press keys: Enter, Escape, Tab, Up, C-c, M-x, F5, or literal text
    SendKeys {
        #[arg(long)]
        pane: Option<String>,
        #[arg(required = true)]
        keys: Vec<String>,
    },
    /// Type a shell command into a pane and press Enter
    Run {
        command: String,
        #[arg(long)]
        pane: Option<String>,
    },
    /// Print a pane's recent output
    Read {
        #[arg(long)]
        pane: Option<String>,
        #[arg(long, short = 'n')]
        lines: Option<u32>,
        #[arg(long, value_enum, default_value = "recent-unwrapped")]
        source: SourceArg,
    },
    /// Block until a new line of output matches a regular expression
    WaitOutput {
        #[arg(long)]
        regex: String,
        #[arg(long)]
        pane: Option<String>,
        /// Milliseconds (default 60000; 0 = no limit)
        #[arg(long)]
        timeout: Option<u64>,
        #[arg(long)]
        lines: Option<u32>,
        /// Accept a line that is already on screen
        #[arg(long)]
        include_existing: bool,
    },
}

#[derive(Subcommand)]
pub enum AgentCmd {
    /// Launch a named agent CLI in a pane
    Start {
        name: String,
        /// claude, codex, opencode, aider, gemini, ... (see agents.json)
        #[arg(long)]
        kind: String,
        /// Pane with an idle shell. Without it, a new pane is split off
        #[arg(long)]
        pane: Option<String>,
        /// Pane to split when --pane is absent (default: the current pane)
        #[arg(long, conflicts_with = "pane")]
        from_pane: Option<String>,
        #[arg(long, value_enum, conflicts_with = "pane")]
        split: Option<DirectionArg>,
        /// Run this command line instead of the kind's launch command
        #[arg(long)]
        command: Option<String>,
        #[arg(long)]
        cwd: Option<String>,
        /// Extra arguments for the agent CLI
        #[arg(last = true)]
        args: Vec<String>,
    },
    List {
        #[arg(long)]
        session: Option<String>,
        #[arg(long)]
        workspace: Option<String>,
    },
    Get {
        agent: String,
    },
    /// Inject a prompt into an agent's terminal ("-" reads it from stdin)
    Prompt {
        agent: String,
        text: String,
        /// Block until the agent leaves `working`
        #[arg(long)]
        wait: bool,
        /// States that end the wait (default: blocked, done, idle)
        #[arg(long, value_enum, requires = "wait")]
        until: Vec<StateArg>,
        /// Milliseconds (default 600000; 0 = no limit)
        #[arg(long)]
        timeout: Option<u64>,
        /// Paste the text but do not press Enter
        #[arg(long)]
        no_submit: bool,
        /// Send even if the agent is blocked on a question
        #[arg(long)]
        force: bool,
    },
    /// Print an agent's recent terminal output, soft wraps undone
    Read {
        agent: String,
        #[arg(long, short = 'n')]
        lines: Option<u32>,
        #[arg(long, value_enum, default_value = "recent-unwrapped")]
        source: SourceArg,
    },
    /// Block until an agent reaches a state
    Wait {
        agent: String,
        /// blocked, done, idle or working (repeatable)
        #[arg(long, value_enum, required = true)]
        until: Vec<StateArg>,
        /// Milliseconds (default 600000; 0 = no limit)
        #[arg(long)]
        timeout: Option<u64>,
    },
    /// Press keys in an agent's pane, e.g. to answer a permission prompt
    SendKeys {
        agent: String,
        #[arg(required = true)]
        keys: Vec<String>,
    },
    /// Interrupt an agent (Ctrl-C), or close its pane with --kill
    Stop {
        agent: String,
        #[arg(long)]
        kill: bool,
    },
    Rename {
        agent: String,
        name: String,
    },
    /// Show why an agent is in its current state
    Explain {
        agent: Option<String>,
    },
}

#[derive(Subcommand)]
pub enum StatusCmd {
    /// Report a state over the socket. Outside a pane this does nothing and
    /// succeeds, so the same agent hook is safe to keep everywhere
    Set {
        #[arg(value_enum)]
        state: StateArg,
        #[arg(long)]
        pane: Option<String>,
        /// Agent kind, if you know it
        #[arg(long)]
        agent: Option<String>,
        #[arg(long)]
        message: Option<String>,
        /// Forget the report after this many milliseconds
        #[arg(long)]
        ttl: Option<u64>,
        /// Forget the report as soon as something is typed into the pane
        #[arg(long)]
        until_input: bool,
    },
    /// Withdraw the report and go back to detection
    Clear {
        #[arg(long)]
        pane: Option<String>,
    },
    /// Print the OSC 7501 escape sequence instead of calling the daemon
    Emit {
        #[arg(value_enum)]
        state: StateArg,
        #[arg(long)]
        agent: Option<String>,
        #[arg(long)]
        message: Option<String>,
        #[arg(long)]
        ttl: Option<u64>,
    },
    /// Print a pane's current state
    Get {
        #[arg(long)]
        pane: Option<String>,
    },
}

#[derive(Subcommand)]
pub enum IntegrationCmd {
    /// Add paddock's hooks to the agent's own settings file. Everything else in
    /// the file stays, and a copy of the old file is kept beside it
    Install {
        #[arg(value_enum)]
        agent: HookAgent,
    },
    /// Take paddock's hooks out again
    Uninstall {
        #[arg(value_enum)]
        agent: HookAgent,
    },
    /// Say where the hooks are installed
    Status,
}

#[derive(Clone, Copy, ValueEnum, PartialEq, Eq, Debug)]
pub enum HookAgent {
    Claude,
    Codex,
}

#[derive(Subcommand)]
pub enum LayoutCmd {
    List,
    /// Save a workspace's tabs and splits as layouts/<NAME>.json
    Save {
        name: String,
        #[arg(long)]
        workspace: Option<String>,
    },
    /// Add a saved layout's tabs to a workspace
    Apply {
        name: String,
        #[arg(long)]
        workspace: Option<String>,
    },
    /// Print a workspace's arrangement as layout JSON
    Export {
        #[arg(long)]
        workspace: Option<String>,
    },
}

#[derive(Subcommand)]
pub enum ConfigCmd {
    /// Print the config directory
    Path,
    /// Create missing files and refresh AGENTS.md and the schemas
    Init,
    /// Report every problem in the config files; exit 1 if there is one
    Check,
    /// Tell the running daemon (and UIs) to re-read the directory
    Reload,
    /// Print the settings in effect: config, keybindings, theme, agents, mods or layouts
    Show { what: Option<String> },
}

#[derive(Subcommand)]
pub enum ApiCmd {
    /// Print the API as OpenRPC JSON (or Markdown)
    Schema {
        #[arg(long)]
        markdown: bool,
    },
    /// List method names
    Methods,
    /// Call any method with JSON params
    Call { method: String, params: Option<String> },
}

#[derive(Clone, Copy, ValueEnum)]
pub enum DirectionArg {
    Right,
    Down,
}

impl From<DirectionArg> for Direction {
    fn from(d: DirectionArg) -> Self {
        match d {
            DirectionArg::Right => Direction::Right,
            DirectionArg::Down => Direction::Down,
        }
    }
}

#[derive(Clone, Copy, ValueEnum)]
pub enum StateArg {
    Working,
    Blocked,
    Done,
    Idle,
}

impl From<StateArg> for AgentState {
    fn from(s: StateArg) -> Self {
        match s {
            StateArg::Working => AgentState::Working,
            StateArg::Blocked => AgentState::Blocked,
            StateArg::Done => AgentState::Done,
            StateArg::Idle => AgentState::Idle,
        }
    }
}

#[derive(Clone, Copy, ValueEnum)]
pub enum SourceArg {
    RecentUnwrapped,
    Recent,
    Visible,
}

impl From<SourceArg> for ReadSource {
    fn from(s: SourceArg) -> Self {
        match s {
            SourceArg::RecentUnwrapped => ReadSource::RecentUnwrapped,
            SourceArg::Recent => ReadSource::Recent,
            SourceArg::Visible => ReadSource::Visible,
        }
    }
}

#[derive(Clone, Copy, ValueEnum)]
pub enum TopicArg {
    Tree,
    State,
    Output,
}

impl From<TopicArg> for Topic {
    fn from(t: TopicArg) -> Self {
        match t {
            TopicArg::Tree => Topic::Tree,
            TopicArg::State => Topic::State,
            TopicArg::Output => Topic::Output,
        }
    }
}
