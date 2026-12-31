//! The UI's state and behaviour: what a key does, what an event changes.
//!
//! The UI holds no truth of its own. The hierarchy, the focus and every
//! pane's contents live in the daemon; this is a view that can be closed and
//! reopened at any time.

use crate::geometry::{self, Side};
use crate::input;
use crate::notify;
use crate::select::{self, Clicks, Selection};
use crate::theme::Palette;
use crate::view::PaneView;
use base64::Engine as _;
use paddock_client::{Client, ClientError};
use paddock_config::{parse_key, parse_sequence, Binding, CustomBinding, Key, Loaded, SidebarCommand};
use paddock_proto::*;
use ratatui::crossterm::event::{Event as TermEvent, KeyEvent, KeyModifiers, MouseButton, MouseEvent, MouseEventKind};
use ratatui::layout::Rect;
use serde_json::{json, Value};
use std::collections::HashMap;
use std::sync::mpsc::Sender;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime};

pub enum AppEvent {
    Term(TermEvent),
    Daemon(Event),
    /// The event stream ended.
    Disconnected(String),
    /// A sidebar command produced new output.
    Redraw,
}

pub enum PromptKind {
    NewWorkspace,
    NewWorktree,
    NewSession,
    StartAgent,
    RenameTab(String),
    RenameWorkspace(String),
    RenamePane(String),
}

pub struct Prompt {
    pub title: String,
    pub hint: String,
    pub value: String,
    pub kind: PromptKind,
}

pub enum ConfirmAction {
    ClosePane(String),
    CloseTab(String),
    CloseWorkspace(String),
    Shutdown,
}

pub struct ScrollState {
    pub pane: String,
    pub offset: u32,
    pub max: u32,
    pub view: PaneView,
}

#[allow(clippy::large_enum_variant)]
pub enum Mode {
    Normal,
    Sidebar { selected: usize },
    Prompt(Prompt),
    Confirm { question: String, action: ConfirmAction },
    Help { scroll: u16 },
    Scroll(ScrollState),
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Target {
    Workspace(String),
    Tab(String),
    Pane(String),
}

/// Where things were drawn in the last frame, for mouse hit-testing and for
/// moving focus by direction.
#[derive(Default)]
pub struct Regions {
    pub sidebar: Option<Rect>,
    pub tab_bar: Rect,
    pub main: Rect,
    pub status: Option<Rect>,
    pub panes: Vec<(String, Rect)>,
    /// Screen row to sidebar target.
    pub sidebar_rows: Vec<(u16, Target)>,
    /// Column ranges of the tabs in the tab bar.
    pub tabs: Vec<(u16, u16, String)>,
}

/// Output of the sidebar sections that mods contribute.
#[derive(Default)]
pub struct ModSections {
    pub commands: Vec<SidebarCommand>,
    pub outputs: Vec<Vec<String>>,
    pub context: HashMap<&'static str, String>,
    pub generation: u64,
}

pub struct App {
    client: Client,
    pub cfg: Loaded,
    pub palette: Palette,
    keymap: HashMap<Vec<Key>, Binding>,
    prefix: Key,
    pub tree: Tree,
    pub views: HashMap<String, PaneView>,
    pub mode: Mode,
    /// Keys typed so far of a multi-key binding.
    pub pending: Vec<Key>,
    pub zoomed: Option<String>,
    pub sidebar_visible: bool,
    pub message: Option<(String, bool, Instant)>,
    pub regions: Regions,
    pub selection: Option<Selection>,
    clicks: Clicks,
    /// Whether the terminal window has the focus. Terminals that do not say
    /// are taken to have it.
    terminal_focused: bool,
    pub mods: Arc<Mutex<ModSections>>,
    need_tree: bool,
    pub dirty: bool,
    pub quit: Option<String>,
    config_stamp: Vec<(std::path::PathBuf, SystemTime)>,
    last_config_check: Instant,
}

const DIR_HINT: &str = "Project directory. Tab completes it.";

/// Completes the last part of a directory path as far as it is unambiguous,
/// and lists the choices when it is not.
fn complete_dir(typed: &str) -> (String, Vec<String>) {
    let split = typed.rfind('/').map(|i| i + 1).unwrap_or(0);
    let (parent, start) = typed.split_at(split);
    if typed == "~" {
        return ("~/".into(), Vec::new());
    }
    let dir = if parent.is_empty() { ".".into() } else { paddock_config::expand_tilde(parent) };
    let Ok(entries) = std::fs::read_dir(dir) else { return (typed.into(), Vec::new()) };
    let mut names: Vec<String> = entries
        .flatten()
        .filter(|e| e.path().is_dir())
        .filter_map(|e| e.file_name().into_string().ok())
        .filter(|n| n.starts_with(start) && (start.starts_with('.') || !n.starts_with('.')))
        .collect();
    names.sort();
    match names.as_slice() {
        [] => (typed.into(), Vec::new()),
        [only] => (format!("{parent}{only}/"), Vec::new()),
        [first, rest @ ..] => {
            let common = first
                .char_indices()
                .map(|(i, c)| i + c.len_utf8())
                .take_while(|end| rest.iter().all(|n| n.starts_with(&first[..*end])))
                .last()
                .unwrap_or(0);
            let value = format!("{parent}{}", &first[..common]);
            names.truncate(24);
            (value, names)
        }
    }
}

fn encode_b64(bytes: &[u8]) -> String {
    base64::engine::general_purpose::STANDARD.encode(bytes)
}

fn build_keymap(cfg: &Loaded) -> (Key, HashMap<Vec<Key>, Binding>) {
    let prefix = parse_key(&cfg.keybindings.prefix).unwrap_or_else(|_| parse_key("ctrl+b").expect("ctrl+b parses"));
    let mut map = HashMap::new();
    for (sequence, binding) in &cfg.keybindings.bindings {
        if matches!(binding, Binding::Disabled(())) {
            continue;
        }
        if let Ok(keys) = parse_sequence(sequence, prefix) {
            map.insert(keys, binding.clone());
        }
    }
    (prefix, map)
}

fn config_stamp(dir: &std::path::Path) -> Vec<(std::path::PathBuf, SystemTime)> {
    let mut files = vec![dir.join("config.json"), dir.join("keybindings.json"), dir.join("theme.json")];
    files.extend(paddock_config::mod_files(&dir.join("mods")));
    files.sort();
    files.into_iter().filter_map(|p| std::fs::metadata(&p).and_then(|m| m.modified()).ok().map(|t| (p, t))).collect()
}

impl App {
    pub fn new(client: Client, cfg: Loaded) -> App {
        let (prefix, keymap) = build_keymap(&cfg);
        let mods = Arc::new(Mutex::new(ModSections::default()));
        let mut app = App {
            client,
            palette: Palette::new(&cfg.theme),
            sidebar_visible: cfg.config.ui.sidebar.visible,
            config_stamp: config_stamp(&cfg.dir),
            cfg,
            keymap,
            prefix,
            tree: Tree { rev: 0, sessions: Vec::new(), agents: Vec::new(), focus: Focus::default() },
            views: HashMap::new(),
            mode: Mode::Normal,
            pending: Vec::new(),
            zoomed: None,
            message: None,
            regions: Regions::default(),
            selection: None,
            clicks: Clicks::default(),
            terminal_focused: true,
            mods,
            need_tree: true,
            dirty: true,
            quit: None,
            last_config_check: Instant::now(),
        };
        app.sync_mod_commands();
        if !app.cfg.warnings.is_empty() {
            app.error(format!("config: {} problem(s); run `agent-ctl config check`", app.cfg.warnings.len()));
        }
        app
    }

    // -- small helpers ------------------------------------------------------

    pub fn info(&mut self, text: impl Into<String>) {
        self.message = Some((text.into(), false, Instant::now()));
        self.dirty = true;
    }

    pub fn error(&mut self, text: impl Into<String>) {
        self.message = Some((text.into(), true, Instant::now()));
        self.dirty = true;
    }

    fn call<M: Method>(&mut self, params: M::Params) -> Option<M::Result> {
        match self.client.call::<M>(&params) {
            Ok(result) => {
                self.need_tree = true;
                Some(result)
            }
            Err(ClientError::Rpc(e)) => {
                self.error(e.message);
                None
            }
            Err(e) => {
                self.quit = Some(format!("lost the daemon: {e}"));
                None
            }
        }
    }

    pub fn focused_workspace(&self) -> Option<&WorkspaceInfo> {
        self.tree.focus.workspace.as_deref().and_then(|id| self.tree.workspace(id))
    }

    pub fn focused_tab(&self) -> Option<&TabInfo> {
        self.tree.focus.tab.as_deref().and_then(|id| self.tree.tab(id))
    }

    pub fn focused_pane(&self) -> Option<String> {
        self.tree.focus.pane.clone()
    }

    fn pane_cwd(&self) -> String {
        self.focused_pane()
            .and_then(|id| self.tree.pane(&id).map(|p| p.cwd.clone()))
            .or_else(|| self.focused_workspace().map(|w| w.path.clone()))
            .unwrap_or_default()
    }

    /// Values for `${...}` placeholders in custom bindings and sidebar commands.
    fn context(&self) -> HashMap<&'static str, String> {
        let focus = &self.tree.focus;
        let mut ctx = HashMap::new();
        ctx.insert("pane", focus.pane.clone().unwrap_or_default());
        ctx.insert("tab", focus.tab.clone().unwrap_or_default());
        ctx.insert("workspace", focus.workspace.clone().unwrap_or_default());
        ctx.insert("session", focus.session.clone().unwrap_or_default());
        ctx.insert("cwd", self.focused_workspace().map(|w| w.path.clone()).unwrap_or_else(|| self.pane_cwd()));
        ctx
    }

    fn sync_mod_commands(&mut self) {
        let commands: Vec<SidebarCommand> = self.cfg.mods.iter().flat_map(|m| m.sidebar.iter().cloned()).collect();
        let mut mods = self.mods.lock().unwrap();
        if mods.commands != commands {
            mods.outputs = vec![Vec::new(); commands.len()];
            mods.commands = commands;
            mods.generation += 1;
        }
        mods.context = self.context();
    }

    // -- data from the daemon ----------------------------------------------

    pub fn refresh_tree(&mut self) {
        if !self.need_tree {
            return;
        }
        self.need_tree = false;
        match self.client.call::<TreeGet>(&Empty {}) {
            Ok(tree) => {
                // Forget panes that no longer exist.
                let alive: std::collections::HashSet<&str> = tree.panes().map(|p| p.id.as_str()).collect();
                self.views.retain(|id, _| alive.contains(id.as_str()));
                if self.zoomed.as_deref().is_some_and(|z| !alive.contains(z)) {
                    self.zoomed = None;
                }
                if self.selection.as_ref().is_some_and(|s| !alive.contains(s.pane.as_str())) {
                    self.selection = None;
                }
                let before = notify::states(&self.tree);
                self.tree = tree;
                self.notify(&before);
                self.mods.lock().unwrap().context = self.context();
                self.dirty = true;
            }
            Err(e) => self.quit = Some(format!("lost the daemon: {e}")),
        }
    }

    fn notify(&mut self, before: &HashMap<String, AgentState>) {
        let config = self.cfg.config.ui.notify.clone();
        let in_tab: Vec<String> =
            self.focused_tab().map(|t| t.panes.iter().map(|p| p.id.clone()).collect()).unwrap_or_default();
        let on_screen: Vec<String> = match &self.zoomed {
            Some(pane) if in_tab.contains(pane) => vec![pane.clone()],
            _ => in_tab,
        };
        for notice in notify::news(before, &self.tree, &on_screen, self.terminal_focused, &config) {
            if let Err(e) = notify::send(&notice, &config) {
                self.error(e);
            } else {
                self.info(notice.text);
            }
        }
    }

    /// Makes sure every pane on screen has an emulator and the size it is
    /// drawn at.
    pub fn sync_panes(&mut self) {
        let panes = self.regions.panes.clone();
        for (id, rect) in panes {
            if !self.views.contains_key(&id) {
                match self.client.call::<PaneSnapshotMethod>(&PaneSnapshotParams { pane: id.clone(), scrollback: None })
                {
                    Ok(snapshot) => {
                        self.views.insert(id.clone(), PaneView::from_snapshot(&snapshot));
                        self.dirty = true;
                    }
                    Err(_) => continue,
                }
            }
            let rows = rect.height.saturating_sub(2);
            let cols = rect.width.saturating_sub(2);
            if rows < 1 || cols < 1 {
                continue;
            }
            let Some(view) = self.views.get_mut(&id) else { continue };
            if view.requested != Some((rows, cols)) {
                view.requested = Some((rows, cols));
                if view.parser.screen().size() != (rows, cols) {
                    let _ = self.client.notify(PaneResize::NAME, json!({ "pane": id, "rows": rows, "cols": cols }));
                }
            }
        }
    }

    pub fn on_daemon_event(&mut self, event: Event) {
        match event {
            Event::PaneOutput { pane, seq, data } => {
                if let Some(view) = self.views.get_mut(&pane) {
                    view.feed(seq, &data);
                    if self.regions.panes.iter().any(|(id, _)| *id == pane) {
                        self.dirty = true;
                    }
                }
            }
            Event::PaneResized { pane, rows, cols } => {
                // The daemon laid the text out again: take its version.
                if self.views.get(&pane).is_some_and(|v| v.parser.screen().size() != (rows, cols)) {
                    self.views.remove(&pane);
                    self.dirty = true;
                }
            }
            Event::ConfigReloaded { .. } => self.reload_config(false),
            Event::ServerShutdown {} => self.quit = Some("the daemon was stopped".into()),
            Event::EventsLost {} => {
                self.quit = Some("fell behind the daemon's event stream; start paddock again".into())
            }
            _ => self.need_tree = true,
        }
    }

    /// Re-reads the config directory if a file in it changed.
    pub fn periodic(&mut self) {
        if let Some((_, _, since)) = &self.message {
            if since.elapsed() > Duration::from_secs(6) {
                self.message = None;
                self.dirty = true;
            }
        }
        if self.last_config_check.elapsed() < Duration::from_millis(1000) {
            return;
        }
        self.last_config_check = Instant::now();
        let stamp = config_stamp(&self.cfg.dir);
        if stamp != self.config_stamp {
            self.config_stamp = stamp;
            self.reload_config(true);
        }
    }

    fn reload_config(&mut self, announce: bool) {
        let loaded = paddock_config::load(&self.cfg.dir, Some(&self.cfg));
        let problems = loaded.warnings.clone();
        let sidebar_default_changed = loaded.config.ui.sidebar.visible != self.cfg.config.ui.sidebar.visible;
        if sidebar_default_changed {
            self.sidebar_visible = loaded.config.ui.sidebar.visible;
        }
        self.cfg = loaded;
        self.palette = Palette::new(&self.cfg.theme);
        let (prefix, keymap) = build_keymap(&self.cfg);
        self.prefix = prefix;
        self.keymap = keymap;
        self.config_stamp = config_stamp(&self.cfg.dir);
        self.sync_mod_commands();
        if let Some(first) = problems.first() {
            self.error(format!("config: {first}"));
        } else if announce {
            self.info("config reloaded");
        }
        self.dirty = true;
    }

    // -- input --------------------------------------------------------------

    pub fn on_term_event(&mut self, event: TermEvent) {
        match event {
            TermEvent::Key(key) => self.on_key(key),
            TermEvent::Paste(text) => self.on_paste(text),
            TermEvent::Mouse(mouse) => self.on_mouse(mouse),
            TermEvent::Resize(_, _) => {
                self.selection = None;
                self.dirty = true;
            }
            TermEvent::FocusGained => self.terminal_focused = true,
            TermEvent::FocusLost => self.terminal_focused = false,
        }
    }

    fn on_paste(&mut self, text: String) {
        match &mut self.mode {
            Mode::Prompt(prompt) => {
                prompt.value.push_str(text.lines().next().unwrap_or(""));
                self.dirty = true;
            }
            Mode::Normal => {
                let Some(pane) = self.focused_pane() else { return };
                let bracketed = self.views.get(&pane).is_some_and(|v| v.parser.screen().bracketed_paste());
                let bytes = if bracketed { keys::bracketed_paste(&text) } else { text.into_bytes() };
                self.write(&pane, &bytes);
            }
            _ => {}
        }
    }

    fn write(&mut self, pane: &str, bytes: &[u8]) {
        if bytes.is_empty() {
            return;
        }
        if let Err(e) = self.client.notify(PaneWrite::NAME, json!({ "pane": pane, "data": encode_b64(bytes) })) {
            self.quit = Some(format!("lost the daemon: {e}"));
        }
    }

    fn on_key(&mut self, event: KeyEvent) {
        let Some(key) = input::to_key(&event) else { return };
        if self.selection.take().is_some() {
            self.dirty = true;
        }
        match &mut self.mode {
            Mode::Normal => self.key_normal(key),
            Mode::Sidebar { .. } => self.key_sidebar(key),
            Mode::Prompt(_) => self.key_prompt(key),
            Mode::Confirm { .. } => self.key_confirm(key),
            Mode::Help { scroll } => {
                use paddock_config::KeyName::*;
                match key.name {
                    Down | Char('j') => *scroll = scroll.saturating_add(1),
                    Up | Char('k') => *scroll = scroll.saturating_sub(1),
                    PageDown => *scroll = scroll.saturating_add(10),
                    PageUp => *scroll = scroll.saturating_sub(10),
                    _ => self.mode = Mode::Normal,
                }
                self.dirty = true;
            }
            Mode::Scroll(_) => self.key_scroll(key),
        }
    }

    fn key_normal(&mut self, key: Key) {
        let mut sequence = self.pending.clone();
        sequence.push(key);
        if let Some(binding) = self.keymap.get(&sequence).cloned() {
            self.pending.clear();
            self.dirty = true;
            self.run_binding(&binding);
            return;
        }
        let is_prefix_of_binding = self.keymap.keys().any(|k| k.len() > sequence.len() && k.starts_with(&sequence));
        if is_prefix_of_binding {
            self.pending = sequence;
            self.dirty = true;
            return;
        }
        if !self.pending.is_empty() {
            // A command was started and this key does not finish one.
            let typed = sequence.iter().map(|k| k.to_string()).collect::<Vec<_>>().join(" ");
            self.pending.clear();
            self.info(format!("{typed} is not bound (prefix ? lists the keys)"));
            return;
        }
        if let Some(pane) = self.focused_pane() {
            let app_cursor = self.views.get(&pane).is_some_and(|v| v.parser.screen().application_cursor());
            let bytes = input::encode(&key, app_cursor);
            self.write(&pane, &bytes);
        }
    }

    fn run_binding(&mut self, binding: &Binding) {
        match binding {
            Binding::Action(name) => self.action(name, &Value::Null),
            Binding::Custom(custom) => self.run_custom(custom),
            Binding::Disabled(()) => {}
        }
    }

    fn substitute(&self, text: &str) -> String {
        let mut out = text.to_string();
        for (key, value) in self.context() {
            out = out.replace(&format!("${{{key}}}"), &value);
        }
        out
    }

    fn substitute_value(&self, value: &Value) -> Value {
        match value {
            Value::String(s) => Value::String(self.substitute(s)),
            Value::Array(items) => Value::Array(items.iter().map(|v| self.substitute_value(v)).collect()),
            Value::Object(map) => {
                Value::Object(map.iter().map(|(k, v)| (k.clone(), self.substitute_value(v))).collect())
            }
            other => other.clone(),
        }
    }

    fn run_custom(&mut self, custom: &CustomBinding) {
        if let Some(action) = &custom.action {
            let args = custom.args.clone().unwrap_or(Value::Null);
            self.action(action, &args);
        } else if let Some(command) = &custom.run {
            let line = self.substitute(command);
            let mut cmd = if cfg!(windows) {
                let mut c = std::process::Command::new("cmd");
                c.arg("/C").arg(&line);
                c
            } else {
                let mut c = std::process::Command::new("sh");
                c.arg("-c").arg(&line);
                c
            };
            cmd.stdin(std::process::Stdio::null())
                .stdout(std::process::Stdio::null())
                .stderr(std::process::Stdio::null())
                .env(env::SOCKET, self.client.socket());
            match cmd.spawn() {
                Ok(mut child) => {
                    std::thread::spawn(move || {
                        let _ = child.wait();
                    });
                    self.info(custom.description.clone().unwrap_or(format!("ran: {line}")));
                }
                Err(e) => self.error(format!("{line}: {e}")),
            }
        } else if let Some(rpc) = &custom.rpc {
            let params = self.substitute_value(&rpc.params);
            match self.client.call_raw(&rpc.method, params) {
                Ok(_) => self.need_tree = true,
                Err(ClientError::Rpc(e)) => self.error(format!("{}: {}", rpc.method, e.message)),
                Err(e) => self.quit = Some(format!("lost the daemon: {e}")),
            }
        }
    }

    fn key_prompt(&mut self, key: Key) {
        use paddock_config::KeyName::*;
        let Mode::Prompt(prompt) = &mut self.mode else { return };
        self.dirty = true;
        match key.name {
            Esc => self.mode = Mode::Normal,
            Char('c') | Char('g') if key.ctrl => self.mode = Mode::Normal,
            Char('u') if key.ctrl => prompt.value.clear(),
            Char('w') if key.ctrl => {
                let trimmed = prompt.value.trim_end();
                let cut = trimmed.rfind([' ', '/']).map(|i| i + 1).unwrap_or(0);
                prompt.value.truncate(cut);
            }
            Backspace => {
                prompt.value.pop();
            }
            Tab if matches!(prompt.kind, PromptKind::NewWorkspace) => {
                let (value, choices) = complete_dir(&prompt.value);
                prompt.value = value;
                prompt.hint = if choices.is_empty() { DIR_HINT.into() } else { choices.join("  ") };
            }
            Char(c) if !key.ctrl && !key.alt => prompt.value.push(c),
            Enter => {
                let Mode::Prompt(prompt) = std::mem::replace(&mut self.mode, Mode::Normal) else { return };
                self.submit_prompt(prompt);
            }
            _ => {}
        }
    }

    fn submit_prompt(&mut self, prompt: Prompt) {
        let value = prompt.value.trim().to_string();
        match prompt.kind {
            PromptKind::NewWorkspace => {
                if value.is_empty() {
                    return;
                }
                self.call::<WorkspaceCreate>(WorkspaceCreateParams {
                    path: Some(value),
                    focus: true,
                    ..Default::default()
                });
            }
            PromptKind::NewWorktree => {
                let Some(repo) = self.focused_workspace().map(|w| w.path.clone()) else { return };
                if value.is_empty() {
                    return;
                }
                self.call::<WorktreeCreate>(WorktreeCreateParams {
                    repo,
                    branch: value,
                    base: None,
                    path: None,
                    open: true,
                    session: None,
                    name: None,
                    layout: None,
                    focus: true,
                });
            }
            PromptKind::NewSession => {
                let name = (!value.is_empty()).then_some(value);
                if let Some(session) = self.call::<SessionCreate>(SessionCreateParams { name }) {
                    self.call::<FocusSet>(FocusParams {
                        session: Some(session.id),
                        workspace: None,
                        tab: None,
                        pane: None,
                    });
                }
            }
            PromptKind::StartAgent => {
                let mut words = value.split_whitespace();
                let Some(kind) = words.next() else { return };
                let name = match words.next() {
                    Some(name) => name.to_string(),
                    None => {
                        let taken: Vec<&str> = self.tree.agents.iter().map(|a| a.name.as_str()).collect();
                        (1..).map(|i| format!("{kind}-{i}")).find(|n| !taken.contains(&n.as_str())).expect("unbounded")
                    }
                };
                self.zoomed = None;
                let started = self.call::<AgentStart>(AgentStartParams {
                    name,
                    kind: kind.to_string(),
                    pane: None,
                    from_pane: self.focused_pane(),
                    split: Some(Direction::Right),
                    args: Vec::new(),
                    command: None,
                    cwd: None,
                });
                // Whoever starts an agent here wants to talk to it.
                if let Some(agent) = started {
                    self.go(Target::Pane(agent.pane));
                }
            }
            PromptKind::RenameTab(tab) => {
                if !value.is_empty() {
                    self.call::<TabRename>(TabRenameParams { tab, name: value });
                }
            }
            PromptKind::RenameWorkspace(workspace) => {
                if !value.is_empty() {
                    self.call::<WorkspaceRename>(WorkspaceRenameParams { workspace, name: value });
                }
            }
            PromptKind::RenamePane(pane) => {
                self.call::<PaneRename>(PaneRenameParams { pane: Some(pane), title: value });
            }
        }
    }

    fn key_confirm(&mut self, key: Key) {
        use paddock_config::KeyName::*;
        let yes = matches!(key.name, Char('y') | Char('Y') | Enter);
        let Mode::Confirm { action, .. } = std::mem::replace(&mut self.mode, Mode::Normal) else { return };
        self.dirty = true;
        if !yes {
            return;
        }
        match action {
            ConfirmAction::ClosePane(pane) => {
                self.call::<PaneClose>(PaneRef { pane: Some(pane) });
            }
            ConfirmAction::CloseTab(tab) => {
                self.call::<TabClose>(TabRef { tab });
            }
            ConfirmAction::CloseWorkspace(workspace) => {
                self.call::<WorkspaceClose>(WorkspaceCloseParams { workspace, remove_worktree: false, force: false });
            }
            ConfirmAction::Shutdown => {
                if self.call::<ServerShutdown>(ShutdownParams { force: true, forget: false }).is_some() {
                    self.quit = Some("stopped the daemon and every pane".into());
                }
            }
        }
    }

    // -- sidebar ------------------------------------------------------------

    /// Everything selectable in the sidebar, top to bottom.
    pub fn sidebar_targets(&self) -> Vec<Target> {
        let show_panes = self.cfg.config.ui.sidebar.show_panes;
        let mut targets = Vec::new();
        for session in &self.tree.sessions {
            for workspace in &session.workspaces {
                targets.push(Target::Workspace(workspace.id.clone()));
                for tab in &workspace.tabs {
                    targets.push(Target::Tab(tab.id.clone()));
                    if show_panes {
                        targets.extend(tab.panes.iter().map(|p| Target::Pane(p.id.clone())));
                    }
                }
            }
        }
        targets
    }

    fn key_sidebar(&mut self, key: Key) {
        use paddock_config::KeyName::*;
        let targets = self.sidebar_targets();
        let Mode::Sidebar { selected } = &mut self.mode else { return };
        self.dirty = true;
        let last = targets.len().saturating_sub(1);
        match key.name {
            Down | Char('j') => *selected = (*selected + 1).min(last),
            Up | Char('k') => *selected = selected.saturating_sub(1),
            Home | Char('g') => *selected = 0,
            End | Char('G') => *selected = last,
            Enter | Right | Char('l') => {
                let target = targets.get(*selected).cloned();
                self.mode = Mode::Normal;
                if let Some(target) = target {
                    self.go(target);
                }
            }
            Esc | Char('q') | Left | Char('h') => self.mode = Mode::Normal,
            _ => {}
        }
    }

    pub fn go(&mut self, target: Target) {
        let params = match target {
            Target::Workspace(id) => FocusParams { session: None, workspace: Some(id), tab: None, pane: None },
            Target::Tab(id) => FocusParams { session: None, workspace: None, tab: Some(id), pane: None },
            Target::Pane(id) => FocusParams { session: None, workspace: None, tab: None, pane: Some(id) },
        };
        if let Some(focus) = self.call::<FocusSet>(params) {
            self.tree.focus = focus;
            self.zoomed = None;
        }
    }

    // -- scrollback ---------------------------------------------------------

    fn load_scroll(&mut self, pane: &str, offset: u32) -> Option<ScrollState> {
        let snapshot = self
            .client
            .call::<PaneSnapshotMethod>(&PaneSnapshotParams { pane: pane.to_string(), scrollback: Some(offset) })
            .ok()?;
        Some(ScrollState {
            pane: pane.to_string(),
            offset: snapshot.scrollback,
            max: snapshot.scrollback_len,
            view: PaneView::from_snapshot(&snapshot),
        })
    }

    fn scroll_by(&mut self, pane: &str, delta: i64) {
        let current = match &self.mode {
            Mode::Scroll(s) if s.pane == pane => s.offset as i64,
            _ => 0,
        };
        let wanted = (current + delta).max(0) as u32;
        if wanted == 0 {
            self.mode = Mode::Normal;
            self.dirty = true;
            return;
        }
        match self.load_scroll(pane, wanted) {
            Some(state) if state.offset > 0 => self.mode = Mode::Scroll(state),
            Some(_) => {
                self.mode = Mode::Normal;
                self.info("nothing has scrolled off this pane yet");
            }
            None => self.mode = Mode::Normal,
        }
        self.dirty = true;
    }

    fn key_scroll(&mut self, key: Key) {
        use paddock_config::KeyName::*;
        let Mode::Scroll(state) = &self.mode else { return };
        let pane = state.pane.clone();
        let page = state.view.parser.screen().size().0.max(2) as i64 / 2;
        let max = state.max as i64;
        let offset = state.offset as i64;
        match key.name {
            Up | Char('k') => self.scroll_by(&pane, 1),
            Down | Char('j') => self.scroll_by(&pane, -1),
            PageUp | Char('u') | Char('b') => self.scroll_by(&pane, page),
            PageDown | Char('d') | Char('f') | Char(' ') => self.scroll_by(&pane, -page),
            Home | Char('g') => self.scroll_by(&pane, max - offset),
            _ => {
                self.mode = Mode::Normal;
                self.dirty = true;
            }
        }
    }

    // -- mouse --------------------------------------------------------------

    fn on_mouse(&mut self, event: MouseEvent) {
        if !self.cfg.config.ui.mouse || !matches!(self.mode, Mode::Normal | Mode::Scroll(_) | Mode::Sidebar { .. }) {
            return;
        }
        let (x, y) = (event.column, event.row);
        if self.selection.is_some() {
            match event.kind {
                MouseEventKind::Drag(MouseButton::Left) => self.extend_selection(x, y),
                MouseEventKind::Up(MouseButton::Left) => self.finish_selection(),
                // The wheel would move the text away from under the drag.
                _ => {}
            }
            if !matches!(event.kind, MouseEventKind::Down(_)) {
                return;
            }
            self.selection = None;
        }
        let inside = |r: &Rect| x >= r.x && x < r.right() && y >= r.y && y < r.bottom();
        let pressed = matches!(event.kind, MouseEventKind::Down(MouseButton::Left));

        if self.regions.sidebar.as_ref().is_some_and(inside) {
            if pressed {
                if let Some((_, target)) = self.regions.sidebar_rows.iter().find(|(row, _)| *row == y).cloned() {
                    self.mode = Mode::Normal;
                    self.go(target);
                }
            }
            return;
        }
        if inside(&self.regions.tab_bar) {
            if pressed {
                if let Some((_, _, tab)) = self.regions.tabs.iter().find(|(x0, x1, _)| x >= *x0 && x < *x1).cloned() {
                    self.go(Target::Tab(tab));
                }
            }
            return;
        }
        let Some((pane, rect)) = self.regions.panes.iter().find(|(_, r)| inside(r)).cloned() else { return };
        let inner = Rect::new(rect.x + 1, rect.y + 1, rect.width.saturating_sub(2), rect.height.saturating_sub(2));
        let in_inner = inside(&inner);
        let (reports_mouse, alternate) = self
            .views
            .get(&pane)
            .map(|v| {
                let screen = v.parser.screen();
                (
                    screen.mouse_protocol_mode() != vt100::MouseProtocolMode::None
                        && screen.mouse_protocol_encoding() == vt100::MouseProtocolEncoding::Sgr,
                    screen.alternate_screen(),
                )
            })
            .unwrap_or((false, false));
        let focused = self.focused_pane().as_deref() == Some(pane.as_str());
        // A program that uses the mouse gets it; alt takes it back.
        let selects = in_inner && (!reports_mouse || event.modifiers.contains(KeyModifiers::ALT));

        match event.kind {
            MouseEventKind::Down(MouseButton::Left) if !focused || selects => {
                let scrolled_here = matches!(&self.mode, Mode::Scroll(s) if s.pane == pane);
                if !scrolled_here {
                    self.mode = Mode::Normal;
                }
                if !focused {
                    self.go(Target::Pane(pane.clone()));
                }
                if selects {
                    self.start_selection(pane, x, y, x - inner.x, y - inner.y);
                }
            }
            MouseEventKind::ScrollUp | MouseEventKind::ScrollDown if !reports_mouse => {
                let up = event.kind == MouseEventKind::ScrollUp;
                if alternate {
                    // Full-screen programs get arrow keys, as terminals do.
                    let key = parse_key(if up { "up" } else { "down" }).expect("arrow key parses");
                    let app_cursor = self.views.get(&pane).is_some_and(|v| v.parser.screen().application_cursor());
                    let bytes = input::encode(&key, app_cursor).repeat(3);
                    self.write(&pane, &bytes);
                } else {
                    self.scroll_by(&pane, if up { 3 } else { -3 });
                }
            }
            _ if reports_mouse && in_inner && matches!(self.mode, Mode::Normal) => {
                if let Some(bytes) = input::encode_mouse_sgr(&event, x - inner.x, y - inner.y) {
                    self.write(&pane, &bytes);
                }
            }
            _ => {}
        }
    }

    fn start_selection(&mut self, pane: String, x: u16, y: u16, col: u16, row: u16) {
        let view = match &self.mode {
            Mode::Scroll(s) if s.pane == pane => Some(&s.view),
            _ => self.views.get(&pane),
        };
        let Some(screen) = view.map(|v| v.parser.screen().clone()) else { return };
        let mut selection = Selection::new(pane, screen, (row, col));
        match self.clicks.press(x, y) {
            2 => selection.word(),
            3 => selection.line(),
            _ => {}
        }
        self.selection = Some(selection);
        self.dirty = true;
    }

    fn extend_selection(&mut self, x: u16, y: u16) {
        let Some(selection) = &mut self.selection else { return };
        let Some((_, rect)) = self.regions.panes.iter().find(|(id, _)| *id == selection.pane) else { return };
        // Outside the pane the selection stops at its edge.
        let (rows, cols) = selection.screen.size();
        let col = x.saturating_sub(rect.x + 1).min(cols.min(rect.width.saturating_sub(2)).saturating_sub(1));
        let row = y.saturating_sub(rect.y + 1).min(rows.min(rect.height.saturating_sub(2)).saturating_sub(1));
        selection.drag_to((row, col));
        self.dirty = true;
    }

    fn finish_selection(&mut self) {
        let Some(selection) = self.selection.take() else { return };
        self.dirty = true;
        if !selection.dragged {
            return;
        }
        let text = selection.text();
        if text.trim().is_empty() {
            return;
        }
        match select::copy(&text, self.cfg.config.ui.copy_command.as_deref()) {
            Ok(()) => match text.lines().count() {
                1 => self.info(format!("copied {} characters", text.chars().count())),
                lines => self.info(format!("copied {lines} lines")),
            },
            Err(e) => self.error(format!("copy: {e}")),
        }
    }

    // -- actions ------------------------------------------------------------

    fn prompt(&mut self, title: &str, hint: &str, value: String, kind: PromptKind) {
        self.mode = Mode::Prompt(Prompt { title: title.into(), hint: hint.into(), value, kind });
    }

    fn confirm(&mut self, question: String, action: ConfirmAction) {
        self.mode = Mode::Confirm { question, action };
    }

    fn cycle_tab(&mut self, step: i64) {
        let Some(workspace) = self.focused_workspace() else { return };
        let tabs: Vec<String> = workspace.tabs.iter().map(|t| t.id.clone()).collect();
        let Some(current) = self.tree.focus.tab.as_ref().and_then(|id| tabs.iter().position(|t| t == id)) else {
            return;
        };
        let next = (current as i64 + step).rem_euclid(tabs.len() as i64) as usize;
        self.go(Target::Tab(tabs[next].clone()));
    }

    fn cycle_workspace(&mut self, step: i64) {
        let workspaces: Vec<String> = self.tree.workspaces().map(|w| w.id.clone()).collect();
        if workspaces.is_empty() {
            return;
        }
        let current =
            self.tree.focus.workspace.as_ref().and_then(|id| workspaces.iter().position(|w| w == id)).unwrap_or(0);
        let next = (current as i64 + step).rem_euclid(workspaces.len() as i64) as usize;
        self.go(Target::Workspace(workspaces[next].clone()));
    }

    fn cycle_pane(&mut self, step: i64) {
        let Some(tab) = self.focused_tab() else { return };
        let panes: Vec<String> = tab.panes.iter().map(|p| p.id.clone()).collect();
        let Some(current) = self.focused_pane().and_then(|id| panes.iter().position(|p| *p == id)) else { return };
        let next = (current as i64 + step).rem_euclid(panes.len() as i64) as usize;
        self.go(Target::Pane(panes[next].clone()));
    }

    fn focus_side(&mut self, side: Side) {
        let Some(pane) = self.focused_pane() else { return };
        if let Some(next) = geometry::neighbour(&self.regions.panes, &pane, side) {
            self.go(Target::Pane(next));
        }
    }

    fn attention_next(&mut self) {
        let panes: Vec<(String, AgentState)> = self.tree.panes().map(|p| (p.id.clone(), p.state.state)).collect();
        if panes.is_empty() {
            return;
        }
        let start =
            self.focused_pane().and_then(|id| panes.iter().position(|(p, _)| *p == id)).map(|i| i + 1).unwrap_or(0);
        // Blocked panes first, then finished ones, each in tree order after
        // the current pane.
        for wanted in [AgentState::Blocked, AgentState::Done] {
            for i in 0..panes.len() {
                let (id, state) = &panes[(start + i) % panes.len()];
                if *state == wanted {
                    self.go(Target::Pane(id.clone()));
                    return;
                }
            }
        }
        self.info("nothing is blocked or waiting to be looked at");
    }

    pub fn action(&mut self, name: &str, args: &Value) {
        self.dirty = true;
        let pane = self.focused_pane();
        match name {
            "pane.split_right" | "pane.split_down" => {
                let Some(pane) = pane else {
                    self.info("open a workspace first (prefix W)");
                    return;
                };
                let direction = if name == "pane.split_right" { Direction::Right } else { Direction::Down };
                self.zoomed = None;
                self.call::<PaneSplit>(PaneSplitParams {
                    pane: Some(pane),
                    direction,
                    ratio: None,
                    command: None,
                    cwd: None,
                    env: Default::default(),
                    title: None,
                    focus: true,
                });
            }
            "pane.close" => {
                if let Some(pane) = pane {
                    self.confirm(
                        format!("Close pane {pane}? Its process will be ended."),
                        ConfirmAction::ClosePane(pane),
                    );
                }
            }
            "pane.zoom" => {
                self.zoomed = if self.zoomed.is_some() { None } else { pane };
            }
            "pane.next" => self.cycle_pane(1),
            "pane.prev" => self.cycle_pane(-1),
            "pane.focus_left" => self.focus_side(Side::Left),
            "pane.focus_right" => self.focus_side(Side::Right),
            "pane.focus_up" => self.focus_side(Side::Up),
            "pane.focus_down" => self.focus_side(Side::Down),
            "pane.grow_right" | "pane.shrink_right" | "pane.grow_down" | "pane.shrink_down" => {
                let direction = if name.ends_with("right") { Direction::Right } else { Direction::Down };
                let delta = if name.starts_with("pane.grow") { 0.05 } else { -0.05 };
                self.call::<PaneAdjust>(PaneAdjustParams { pane, direction, delta });
            }
            "pane.rename" => {
                if let Some(pane) = pane {
                    let title = self.tree.pane(&pane).map(|p| p.title.clone()).unwrap_or_default();
                    self.prompt(
                        "Rename pane",
                        "empty goes back to the program's own title",
                        title,
                        PromptKind::RenamePane(pane),
                    );
                }
            }
            "tab.new" => {
                let Some(workspace) = self.tree.focus.workspace.clone() else {
                    self.info("open a workspace first (prefix W)");
                    return;
                };
                self.zoomed = None;
                self.call::<TabCreate>(TabCreateParams {
                    workspace: Some(workspace),
                    focus: true,
                    ..Default::default()
                });
            }
            "tab.next" => self.cycle_tab(1),
            "tab.prev" => self.cycle_tab(-1),
            "tab.select" => {
                let index = args.get("index").and_then(Value::as_u64).unwrap_or(1).max(1) as usize - 1;
                let tab = self.focused_workspace().and_then(|w| w.tabs.get(index)).map(|t| t.id.clone());
                if let Some(tab) = tab {
                    self.go(Target::Tab(tab));
                }
            }
            "tab.rename" => {
                if let Some(tab) = self.focused_tab() {
                    let (id, name) = (tab.id.clone(), tab.name.clone());
                    self.prompt("Rename tab", "", name, PromptKind::RenameTab(id));
                }
            }
            "tab.close" => {
                if let Some(tab) = self.focused_tab() {
                    let (id, name, count) = (tab.id.clone(), tab.name.clone(), tab.panes.len());
                    self.confirm(format!("Close tab {name} and its {count} pane(s)?"), ConfirmAction::CloseTab(id));
                }
            }
            "workspace.new" => {
                let start = std::env::current_dir().map(|p| p.to_string_lossy().into_owned()).unwrap_or_default();
                self.prompt("New workspace", DIR_HINT, start, PromptKind::NewWorkspace);
            }
            "workspace.next" => self.cycle_workspace(1),
            "workspace.prev" => self.cycle_workspace(-1),
            "workspace.rename" => {
                if let Some(w) = self.focused_workspace() {
                    let (id, name) = (w.id.clone(), w.name.clone());
                    self.prompt("Rename workspace", "", name, PromptKind::RenameWorkspace(id));
                }
            }
            "workspace.close" => {
                if let Some(w) = self.focused_workspace() {
                    let (id, name, count) = (w.id.clone(), w.name.clone(), w.rollup.total());
                    self.confirm(
                        format!("Close workspace {name} and its {count} pane(s)?"),
                        ConfirmAction::CloseWorkspace(id),
                    );
                }
            }
            "worktree.new" => {
                if self.focused_workspace().is_some() {
                    self.prompt(
                        "New git worktree",
                        "branch name (created if it does not exist)",
                        String::new(),
                        PromptKind::NewWorktree,
                    );
                } else {
                    self.info("open a workspace on the repository first (prefix W)");
                }
            }
            "session.new" => self.prompt("New session", "name", String::new(), PromptKind::NewSession),
            "agent.start" => {
                if pane.is_some() {
                    let kinds = self.cfg.agents.kinds.keys().cloned().collect::<Vec<_>>().join(", ");
                    self.prompt(
                        "Start agent",
                        &format!("Type a kind, and a name if you like. Kinds: {kinds}"),
                        String::new(),
                        PromptKind::StartAgent,
                    );
                } else {
                    self.info("open a workspace first (prefix W)");
                }
            }
            "attention.next" => self.attention_next(),
            "sidebar.toggle" => self.sidebar_visible = !self.sidebar_visible,
            "sidebar.focus" => {
                self.sidebar_visible = true;
                let targets = self.sidebar_targets();
                let current = self
                    .tree
                    .focus
                    .tab
                    .as_ref()
                    .and_then(|tab| targets.iter().position(|t| *t == Target::Tab(tab.clone())))
                    .unwrap_or(0);
                self.mode = Mode::Sidebar { selected: current };
            }
            "scroll.enter" => {
                if let Some(pane) = pane {
                    let page = self.views.get(&pane).map(|v| v.parser.screen().size().0 as i64 / 2).unwrap_or(5).max(1);
                    self.scroll_by(&pane, page);
                }
            }
            "config.reload" => {
                if let Some(result) = self.call::<ServerReloadConfig>(Empty {}) {
                    self.reload_config(result.warnings.is_empty());
                }
            }
            "help.toggle" => {
                self.mode =
                    if matches!(self.mode, Mode::Help { .. }) { Mode::Normal } else { Mode::Help { scroll: 0 } };
            }
            "prefix.send" => {
                if let Some(pane) = pane {
                    let bytes = input::encode(&self.prefix, false);
                    self.write(&pane, &bytes);
                }
            }
            "client.detach" => {
                self.quit = Some("detached; everything keeps running. Run `paddock` to come back.".into())
            }
            "server.shutdown" => {
                let count = self.tree.panes().count();
                self.confirm(format!("Stop the daemon and end all {count} pane(s)?"), ConfirmAction::Shutdown);
            }
            other => self.error(format!("unknown action `{other}`")),
        }
    }

    /// Bindings for the help overlay: key sequence and what it does.
    /// The key bindings for the help overlay: grouped the way the actions
    /// are, keys that do the same thing on one line, the nine tab keys as
    /// one entry, and bindings that run commands at the end. A line with an
    /// empty second part is a group heading.
    pub fn help_lines(&self) -> Vec<(String, String)> {
        let prefix = &self.cfg.keybindings.prefix;
        let show = |sequence: &str| sequence.replace("prefix", prefix);
        let mut by_action: std::collections::BTreeMap<String, Vec<String>> = std::collections::BTreeMap::new();
        let mut tab_keys: Vec<(u64, String)> = Vec::new();
        let mut custom: Vec<(String, String)> = Vec::new();
        for (sequence, binding) in &self.cfg.keybindings.bindings {
            let (action, args) = match binding {
                Binding::Action(name) => (Some(name.clone()), Value::Null),
                Binding::Custom(c) if c.action.is_some() => (c.action.clone(), c.args.clone().unwrap_or(Value::Null)),
                Binding::Custom(c) => {
                    let what = match (&c.description, &c.run, &c.rpc) {
                        (Some(d), ..) => d.clone(),
                        (None, Some(run), _) => format!("run: {run}"),
                        (None, None, Some(rpc)) => format!("call {}", rpc.method),
                        _ => String::new(),
                    };
                    custom.push((show(sequence), what));
                    continue;
                }
                Binding::Disabled(()) => continue,
            };
            let Some(action) = action else { continue };
            match args.get("index").and_then(Value::as_u64) {
                Some(index) if action == "tab.select" => tab_keys.push((index, show(sequence))),
                _ => by_action.entry(action).or_default().push(show(sequence)),
            }
        }

        let group_of = |action: &str| match action.split('.').next().unwrap_or("") {
            "pane" | "scroll" => "Panes",
            "tab" => "Tabs",
            "workspace" | "worktree" | "session" => "Workspaces",
            "agent" | "attention" => "Agents",
            _ => "paddock",
        };
        let mut groups: Vec<(&str, Vec<(String, String)>)> =
            ["Panes", "Tabs", "Workspaces", "Agents", "paddock"].into_iter().map(|g| (g, Vec::new())).collect();
        let mut push = |group: &str, keys: String, what: String| {
            if let Some((_, lines)) = groups.iter_mut().find(|(g, _)| *g == group) {
                lines.push((keys, what));
            }
        };
        for (action, what) in paddock_config::ACTIONS {
            if *action == "tab.select" {
                tab_keys.sort();
                if let (Some(first), Some(last)) = (tab_keys.first(), tab_keys.last()) {
                    let keys = if tab_keys.len() > 2 {
                        format!("{} … {}", first.1, last.1.rsplit(' ').next().unwrap_or(&last.1))
                    } else {
                        tab_keys.iter().map(|(_, k)| k.as_str()).collect::<Vec<_>>().join(", ")
                    };
                    push("Tabs", keys, format!("Go to tab {} to {}", first.0, last.0));
                }
                continue;
            }
            if let Some(mut keys) = by_action.remove(*action) {
                // Shortest first: `ctrl+b h` before `ctrl+b left`.
                keys.sort_by_key(|k| (k.chars().count(), k.clone()));
                push(group_of(action), keys.join(", "), what.to_string());
            }
        }

        if self.cfg.config.ui.mouse {
            groups.push((
                "Mouse",
                [
                    ("click", "Focus a pane, open a tab or a sidebar row"),
                    ("wheel", "Scroll back"),
                    ("drag", "Copy text (with alt, in programs that use the mouse)"),
                    ("double, triple click", "Copy a word or path, a whole line"),
                ]
                .map(|(k, w)| (k.to_string(), w.to_string()))
                .to_vec(),
            ));
        }
        let mut lines = Vec::new();
        for (group, entries) in groups {
            if entries.is_empty() {
                continue;
            }
            if !lines.is_empty() {
                lines.push((String::new(), String::new()));
            }
            lines.push((group.to_string(), String::new()));
            lines.extend(entries);
        }
        if !custom.is_empty() {
            custom.sort();
            lines.push((String::new(), String::new()));
            lines.push(("From your config and mods".to_string(), String::new()));
            lines.extend(custom);
        }
        lines
    }

    pub fn prefix_label(&self) -> String {
        self.prefix.to_string()
    }
}

/// Runs the shell commands behind mod sidebar sections, each at its own
/// interval, and wakes the UI when their output changes.
pub fn run_mod_sections(shared: Arc<Mutex<ModSections>>, wake: Sender<AppEvent>) {
    let mut last_run: Vec<Option<Instant>> = Vec::new();
    let mut generation = 0;
    loop {
        std::thread::sleep(Duration::from_millis(250));
        let (commands, context, current) = {
            let mods = shared.lock().unwrap();
            (mods.commands.clone(), mods.context.clone(), mods.generation)
        };
        if current != generation {
            generation = current;
            last_run = vec![None; commands.len()];
        }
        for (i, command) in commands.iter().enumerate() {
            let due = last_run
                .get(i)
                .copied()
                .flatten()
                .is_none_or(|t| t.elapsed() >= Duration::from_millis(command.interval_ms.max(500)));
            if !due {
                continue;
            }
            if let Some(slot) = last_run.get_mut(i) {
                *slot = Some(Instant::now());
            }
            let mut line = command.command.clone();
            for (key, value) in &context {
                line = line.replace(&format!("${{{key}}}"), value);
            }
            let output = if cfg!(windows) {
                std::process::Command::new("cmd").arg("/C").arg(&line).stdin(std::process::Stdio::null()).output()
            } else {
                std::process::Command::new("sh").arg("-c").arg(&line).stdin(std::process::Stdio::null()).output()
            };
            let lines: Vec<String> = match output {
                Ok(out) => String::from_utf8_lossy(&out.stdout)
                    .lines()
                    .take(command.max_lines.max(1) as usize)
                    .map(|l| l.trim_end().to_string())
                    .collect(),
                Err(e) => vec![e.to_string()],
            };
            let mut mods = shared.lock().unwrap();
            if mods.generation == generation && mods.outputs.get(i) != Some(&lines) {
                if let Some(slot) = mods.outputs.get_mut(i) {
                    *slot = lines;
                }
                drop(mods);
                if wake.send(AppEvent::Redraw).is_err() {
                    return;
                }
            }
        }
    }
}
