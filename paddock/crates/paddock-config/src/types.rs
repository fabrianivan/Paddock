//! The shape of each config file.
//!
//! Unknown keys are rejected so that a typo is reported instead of silently
//! ignored. Every key is optional and falls back to its default.

use paddock_proto::AgentState;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::BTreeMap;

// ---------------------------------------------------------------------------
// config.json
// ---------------------------------------------------------------------------

/// `config.json`: general settings for the daemon and the UI.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct Config {
    #[serde(rename = "$schema", skip_serializing_if = "Option::is_none")]
    pub schema: Option<String>,
    /// Program for new panes. `null` uses `$SHELL`.
    pub shell: Option<String>,
    /// Rows of scrollback kept per pane.
    pub scrollback_lines: u32,
    pub worktrees: WorktreesConfig,
    pub restore: RestoreConfig,
    pub detection: DetectionConfig,
    pub ui: UiConfig,
}

impl Default for Config {
    fn default() -> Self {
        Config {
            schema: None,
            shell: None,
            scrollback_lines: 5000,
            worktrees: WorktreesConfig::default(),
            restore: RestoreConfig::default(),
            detection: DetectionConfig::default(),
            ui: UiConfig::default(),
        }
    }
}

/// What comes back when the daemon starts again after a stop, a crash or a
/// reboot. The processes themselves cannot survive that; the arrangement can.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct RestoreConfig {
    /// Remember sessions, workspaces, tabs and pane layouts, and reopen them
    /// with fresh shells in the same directories.
    pub enabled: bool,
    /// Also start named agents again in their panes (a new conversation).
    pub agents: bool,
    /// Also run the commands of command panes again.
    pub commands: bool,
}

impl Default for RestoreConfig {
    fn default() -> Self {
        RestoreConfig { enabled: true, agents: false, commands: false }
    }
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct WorktreesConfig {
    /// New worktrees go to `<directory>/<repo name>/<branch>`.
    pub directory: String,
}

impl Default for WorktreesConfig {
    fn default() -> Self {
        WorktreesConfig { directory: "~/.paddock/worktrees".into() }
    }
}

/// Timings of the state-detection engine, in milliseconds.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct DetectionConfig {
    /// How often pane states are re-evaluated.
    pub poll_ms: u64,
    /// How often the foreground process of each pane is inspected.
    pub process_poll_ms: u64,
    /// A pane with output this recent counts as `working` when its agent's
    /// manifest has `activity: true` and no screen rule matched.
    pub activity_window_ms: u64,
    /// A pane must look at rest for this long before it leaves `working`.
    pub rest_debounce_ms: u64,
    /// After `agent.prompt`, how long to wait for the agent to start working
    /// before an at-rest state is believed.
    pub prompt_grace_ms: u64,
    /// Output this soon after a keystroke is taken for echo, not activity.
    pub input_echo_ms: u64,
}

impl Default for DetectionConfig {
    fn default() -> Self {
        DetectionConfig {
            poll_ms: 200,
            process_poll_ms: 750,
            activity_window_ms: 1500,
            rest_debounce_ms: 600,
            prompt_grace_ms: 3000,
            input_echo_ms: 400,
        }
    }
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct UiConfig {
    /// Click to focus, wheel to scroll, drag to copy. Hold shift for the
    /// terminal's own selection.
    pub mouse: bool,
    pub status_bar: bool,
    /// Shell command that takes copied text on stdin. `null` copies through
    /// the terminal and the system clipboard.
    pub copy_command: Option<String>,
    pub notify: NotifyConfig,
    pub sidebar: SidebarConfig,
}

impl Default for UiConfig {
    fn default() -> Self {
        UiConfig {
            mouse: true,
            status_bar: true,
            copy_command: None,
            notify: NotifyConfig::default(),
            sidebar: SidebarConfig::default(),
        }
    }
}

/// Notices about agents that are out of sight: in another tab, or with the
/// terminal window in the background.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct NotifyConfig {
    /// States worth a notice.
    pub on: Vec<AgentState>,
    pub method: NotifyMethod,
    /// Shell command to run as well, with `PADDOCK_TEXT` and `PADDOCK_STATE`
    /// in its environment.
    pub command: Option<String>,
}

impl Default for NotifyConfig {
    fn default() -> Self {
        NotifyConfig { on: vec![AgentState::Blocked, AgentState::Done], method: NotifyMethod::Desktop, command: None }
    }
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum NotifyMethod {
    /// Ask the terminal for a desktop notification (OSC 9: iTerm2, Ghostty,
    /// WezTerm, kitty) and ring its bell.
    Desktop,
    /// Ring the terminal's bell only.
    Bell,
    Off,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct SidebarConfig {
    pub visible: bool,
    /// Width in columns.
    pub width: u16,
    /// List each pane under its tab.
    pub show_panes: bool,
    /// Which sections to show, top to bottom: `tree`, `agents`, `mods`.
    pub sections: Vec<SidebarSection>,
}

impl Default for SidebarConfig {
    fn default() -> Self {
        SidebarConfig {
            visible: true,
            width: 30,
            show_panes: true,
            sections: vec![SidebarSection::Tree, SidebarSection::Agents, SidebarSection::Mods],
        }
    }
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum SidebarSection {
    /// Sessions, workspaces, tabs and panes with status badges.
    Tree,
    /// Named agents across all workspaces.
    Agents,
    /// Sections contributed by `mods/*.json`.
    Mods,
}

// ---------------------------------------------------------------------------
// keybindings.json
// ---------------------------------------------------------------------------

/// `keybindings.json`: the prefix key and what each key does.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct Keybindings {
    #[serde(rename = "$schema", default, skip_serializing_if = "Option::is_none")]
    pub schema: Option<String>,
    /// The key that starts a command, tmux-style.
    #[serde(default = "default_prefix")]
    pub prefix: String,
    /// Key sequence to binding. Merged over the built-in bindings; map a
    /// sequence to `null` to remove a built-in.
    #[serde(default)]
    pub bindings: BTreeMap<String, Binding>,
}

fn default_prefix() -> String {
    "ctrl+b".into()
}

impl Default for Keybindings {
    fn default() -> Self {
        serde_json::from_str(crate::load::DEFAULT_KEYBINDINGS).expect("built-in keybindings parse")
    }
}

/// What a key does: the name of a built-in action, an object for an action
/// with arguments, a shell command or a raw JSON-RPC call, or `null`.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(untagged)]
#[allow(clippy::large_enum_variant)]
pub enum Binding {
    /// Name of a built-in action, such as `pane.split_right`.
    Action(String),
    Custom(CustomBinding),
    /// `null` removes the binding.
    Disabled(()),
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Default)]
#[serde(deny_unknown_fields)]
pub struct CustomBinding {
    /// A built-in action.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub action: Option<String>,
    /// Arguments for the action, for example `{"index": 2}` for `tab.select`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub args: Option<Value>,
    /// A shell command, run detached with `sh -c`. `${pane}`, `${tab}`,
    /// `${workspace}`, `${session}` and `${cwd}` are filled in.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub run: Option<String>,
    /// A JSON-RPC call to the daemon, with the same placeholders.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub rpc: Option<RpcCall>,
    /// Shown in the help overlay.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct RpcCall {
    pub method: String,
    #[serde(default)]
    pub params: Value,
}

/// The built-in UI actions a key can be bound to.
pub const ACTIONS: &[(&str, &str)] = &[
    ("pane.split_right", "Split the focused pane; new pane on the right"),
    ("pane.split_down", "Split the focused pane; new pane below"),
    ("pane.close", "Close the focused pane (asks first)"),
    ("pane.zoom", "Show only the focused pane, or bring the others back"),
    ("pane.next", "Focus the next pane in the tab"),
    ("pane.prev", "Focus the previous pane in the tab"),
    ("pane.focus_left", "Focus the pane to the left"),
    ("pane.focus_right", "Focus the pane to the right"),
    ("pane.focus_up", "Focus the pane above"),
    ("pane.focus_down", "Focus the pane below"),
    ("pane.grow_right", "Move the vertical divider right"),
    ("pane.shrink_right", "Move the vertical divider left"),
    ("pane.grow_down", "Move the horizontal divider down"),
    ("pane.shrink_down", "Move the horizontal divider up"),
    ("pane.rename", "Rename the focused pane"),
    ("tab.new", "New tab in the current workspace"),
    ("tab.next", "Next tab"),
    ("tab.prev", "Previous tab"),
    ("tab.select", "Go to tab number `args.index` (1-based)"),
    ("tab.rename", "Rename the current tab"),
    ("tab.close", "Close the current tab (asks first)"),
    ("workspace.new", "New workspace (asks for a directory)"),
    ("workspace.next", "Next workspace"),
    ("workspace.prev", "Previous workspace"),
    ("workspace.rename", "Rename the current workspace"),
    ("workspace.close", "Close the current workspace (asks first)"),
    ("worktree.new", "New git worktree of this workspace (asks for a branch)"),
    ("session.new", "New session (asks for a name)"),
    ("agent.start", "Start an agent in a new pane (asks for `kind` or `kind name`)"),
    ("attention.next", "Jump to the next pane that is blocked or done"),
    ("sidebar.toggle", "Show or hide the sidebar"),
    ("sidebar.focus", "Move the keyboard to the sidebar (enter to open, esc to leave)"),
    ("scroll.enter", "Scroll back through the focused pane (q or esc to leave)"),
    ("config.reload", "Re-read the config directory now"),
    ("help.toggle", "Show or hide the list of key bindings"),
    ("prefix.send", "Send the prefix key itself to the pane"),
    ("client.detach", "Leave the UI; everything keeps running in the daemon"),
    ("server.shutdown", "Stop the daemon and every pane (asks first)"),
];

pub fn is_action(name: &str) -> bool {
    ACTIONS.iter().any(|(n, _)| *n == name)
}

// ---------------------------------------------------------------------------
// theme.json
// ---------------------------------------------------------------------------

/// `theme.json`: colours, glyphs and border style of the UI.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct Theme {
    #[serde(rename = "$schema", default, skip_serializing_if = "Option::is_none")]
    pub schema: Option<String>,
    #[serde(default = "default_theme_name")]
    pub name: String,
    #[serde(default)]
    pub border: BorderStyle,
    /// Colour names (`red`, `lightblue`, `darkgray`, `reset`, ...), `#rrggbb`,
    /// or a 256-colour index as a string (`"208"`).
    #[serde(default)]
    pub colors: BTreeMap<String, String>,
    /// Text drawn for each state badge and tree marker.
    #[serde(default)]
    pub glyphs: BTreeMap<String, String>,
}

fn default_theme_name() -> String {
    "default".into()
}

impl Default for Theme {
    fn default() -> Self {
        serde_json::from_str(crate::load::DEFAULT_THEME).expect("built-in theme parses")
    }
}

impl Theme {
    /// Overlays another theme's colours and glyphs on this one.
    pub fn apply(&mut self, patch: &ThemePatch) {
        if let Some(border) = patch.border {
            self.border = border;
        }
        for (k, v) in &patch.colors {
            self.colors.insert(k.clone(), v.clone());
        }
        for (k, v) in &patch.glyphs {
            self.glyphs.insert(k.clone(), v.clone());
        }
    }
}

/// The colour keys the UI looks up.
pub const COLOR_KEYS: &[(&str, &str)] = &[
    ("working", "Badge of a working pane"),
    ("blocked", "Badge of a blocked pane"),
    ("done", "Badge of a done pane"),
    ("idle", "Badge of an idle pane"),
    ("accent", "Titles and highlights"),
    ("dim", "Secondary text"),
    ("text", "Normal text"),
    ("border", "Pane and sidebar borders"),
    ("border_focused", "Border of the focused pane"),
    ("sidebar_selected_fg", "Selected sidebar row, text"),
    ("sidebar_selected_bg", "Selected sidebar row, background"),
    ("tab_active_fg", "Current tab, text"),
    ("tab_active_bg", "Current tab, background"),
    ("tab_inactive_fg", "Other tabs, text"),
    ("status_bar_fg", "Bottom line, text"),
    ("status_bar_bg", "Bottom line, background"),
];

/// The glyph keys the UI looks up.
pub const GLYPH_KEYS: &[&str] = &["working", "blocked", "done", "idle", "session", "workspace", "worktree"];

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, Copy, PartialEq, Eq, Default)]
#[serde(rename_all = "lowercase")]
pub enum BorderStyle {
    Plain,
    #[default]
    Rounded,
    Double,
    Thick,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Default)]
#[serde(deny_unknown_fields, default)]
pub struct ThemePatch {
    pub border: Option<BorderStyle>,
    pub colors: BTreeMap<String, String>,
    pub glyphs: BTreeMap<String, String>,
}

// ---------------------------------------------------------------------------
// agents.json
// ---------------------------------------------------------------------------

/// `agents.json`: agent kinds. Entries here replace or add to the built-in
/// kinds, which are written to `schema/agents.builtin.json` for reference.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Default)]
#[serde(deny_unknown_fields, default)]
pub struct AgentsFile {
    #[serde(rename = "$schema", skip_serializing_if = "Option::is_none")]
    pub schema: Option<String>,
    /// Kind name to manifest.
    pub kinds: BTreeMap<String, AgentKind>,
    /// Screen rules applied to any program when no kind-specific rule matched.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub generic: Option<ScreenRules>,
}

/// How to launch, recognise and read one agent CLI.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Default)]
#[serde(deny_unknown_fields, default)]
pub struct AgentKind {
    /// Name shown in the UI.
    pub label: Option<String>,
    /// Command line `agent.start` types into the pane.
    pub launch: Vec<String>,
    pub detect: DetectRules,
    pub screen: ScreenRules,
    /// When no screen rule matches, treat recent output as `working`.
    pub activity: bool,
    pub prompt: PromptRules,
}

/// How foreground process inspection recognises the agent.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq, Default)]
#[serde(deny_unknown_fields, default)]
pub struct DetectRules {
    /// Executable names (without directory) that identify the agent.
    pub process_names: Vec<String>,
    /// Regular expressions tried against each argument of the foreground
    /// processes, for agents that run under `node` or `python`.
    pub argv_patterns: Vec<String>,
}

/// Rules matched against the text at the bottom of the pane.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct ScreenRules {
    /// How many non-empty lines from the bottom of the screen to look at.
    pub region_lines: u16,
    /// Tried in order; the first match decides the state.
    pub rules: Vec<ScreenRule>,
}

impl Default for ScreenRules {
    fn default() -> Self {
        ScreenRules { region_lines: 12, rules: Vec::new() }
    }
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct ScreenRule {
    /// Reported as `rule` in the pane's state and by `agent.explain`.
    pub name: String,
    /// `working`, `blocked` or `idle`. (`done` is derived: it is `idle`
    /// right after work that nobody has looked at.)
    pub state: AgentState,
    /// Regular expression (Rust `regex` syntax, multi-line mode: `^` and `$`
    /// match at line ends).
    pub pattern: String,
    /// Look only at this many lines from the bottom instead of the whole
    /// region. Use it for programs that print line by line, where an old
    /// question stays on screen above the new prompt.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub lines: Option<u16>,
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct PromptRules {
    /// Wrap prompts in bracketed-paste markers. `null` does so when the
    /// agent has asked the terminal for bracketed paste.
    pub paste: Option<bool>,
    /// Key that submits the prompt.
    pub submit_key: String,
    /// Pause between pasting and submitting. Some agents drop the Enter
    /// when it arrives in the same read as the paste.
    pub submit_delay_ms: u64,
}

impl Default for PromptRules {
    fn default() -> Self {
        PromptRules { paste: None, submit_key: "Enter".into(), submit_delay_ms: 150 }
    }
}

// ---------------------------------------------------------------------------
// mods/*.json
// ---------------------------------------------------------------------------

/// `mods/<name>.json`: a bundle of behaviour changes.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields, default)]
pub struct ModFile {
    #[serde(rename = "$schema", skip_serializing_if = "Option::is_none")]
    pub schema: Option<String>,
    pub name: Option<String>,
    pub description: Option<String>,
    pub enabled: bool,
    /// Commands the daemon runs when events happen.
    pub hooks: Vec<Hook>,
    /// Extra key bindings for the UI, same format as `keybindings.json`.
    pub keybindings: BTreeMap<String, Binding>,
    /// Extra sidebar sections fed by shell commands.
    pub sidebar: Vec<SidebarCommand>,
    /// Colour, glyph and border overrides.
    pub theme: ThemePatch,
}

impl Default for ModFile {
    fn default() -> Self {
        ModFile {
            schema: None,
            name: None,
            description: None,
            enabled: true,
            hooks: Vec::new(),
            keybindings: BTreeMap::new(),
            sidebar: Vec::new(),
            theme: ThemePatch::default(),
        }
    }
}

/// Run a command when an event happens. The command gets the event as JSON
/// on stdin and these environment variables: `PADDOCK_EVENT` (the type),
/// `PADDOCK_SOCKET`, and where they apply `PADDOCK_PANE_ID`,
/// `PADDOCK_TAB_ID`, `PADDOCK_WORKSPACE_ID`, `PADDOCK_SESSION_ID`. A script
/// in any language works: `"run": ["node", "~/.config/paddock/mods/x.js"]`.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct Hook {
    /// Event type, such as `pane.state_changed`, or `*` for every event
    /// except `pane.output`.
    pub on: String,
    /// Only run when these fields match. Keys: `new` and `old` (states),
    /// `pane`, `tab`, `workspace`, `session`, `agent`, `kind`.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub when: BTreeMap<String, String>,
    pub run: Command,
}

/// A string is run with `sh -c`; an array is run directly.
#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(untagged)]
pub enum Command {
    Shell(String),
    Argv(Vec<String>),
}

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct SidebarCommand {
    pub title: String,
    /// Shell command whose output is shown. `${cwd}`, `${pane}`, `${tab}`,
    /// `${workspace}` and `${session}` refer to what is focused.
    pub command: String,
    #[serde(default = "default_interval")]
    pub interval_ms: u64,
    #[serde(default = "default_max_lines")]
    pub max_lines: u16,
}

fn default_interval() -> u64 {
    5000
}

fn default_max_lines() -> u16 {
    5
}
