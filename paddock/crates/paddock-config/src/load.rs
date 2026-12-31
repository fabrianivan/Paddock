//! Reading the config directory, and writing its defaults.

use crate::keys::{parse_key, parse_sequence};
use crate::types::*;
use paddock_proto::{AgentState, LayoutSpec, ProcessInfo};
use regex::{Regex, RegexBuilder};
use serde::de::DeserializeOwned;
use std::collections::BTreeMap;
use std::io;
use std::path::{Path, PathBuf};

pub const DEFAULT_CONFIG: &str = include_str!("../defaults/config.json");
pub const DEFAULT_KEYBINDINGS: &str = include_str!("../defaults/keybindings.json");
pub const DEFAULT_THEME: &str = include_str!("../defaults/theme.json");
pub const BUILTIN_AGENTS: &str = include_str!("../defaults/agents.builtin.json");
pub const USER_AGENTS: &str = include_str!("../defaults/agents.user.json");
pub const DEFAULT_LAYOUT: &str = include_str!("../defaults/layout-agents.json");
pub const EXAMPLE_MOD: &str = include_str!("../defaults/mod-example.json");
/// A sample JavaScript mod, shown in `AGENTS.md`.
pub const EXAMPLE_JS_MOD: &str = include_str!("../defaults/mod-example.js");
/// The Node script that loads and runs JavaScript mods.
pub const MOD_RUNTIME: &str = include_str!("../defaults/mod-runtime.mjs");

/// A layout file is a [`LayoutSpec`] that may also carry `$schema`.
#[derive(serde::Deserialize)]
struct LayoutFile {
    #[serde(rename = "$schema", default)]
    _schema: Option<String>,
    #[serde(flatten)]
    spec: LayoutSpec,
}

/// Everything in the config directory, parsed and merged.
#[derive(Debug, Clone)]
pub struct Loaded {
    pub dir: PathBuf,
    pub config: Config,
    /// Built-in bindings, overlaid by `keybindings.json`, overlaid by mods.
    pub keybindings: Keybindings,
    /// `theme.json` with the patches of enabled mods applied.
    pub theme: Theme,
    /// Built-in agent kinds overlaid by `agents.json`.
    pub agents: AgentsFile,
    /// Enabled mods, in file-name order.
    pub mods: Vec<ModFile>,
    pub layouts: BTreeMap<String, LayoutSpec>,
    /// Problems found while loading. Each names the file.
    pub warnings: Vec<String>,
}

impl Loaded {
    pub fn defaults(dir: &Path) -> Loaded {
        Loaded {
            dir: dir.to_path_buf(),
            config: Config::default(),
            keybindings: Keybindings::default(),
            theme: Theme::default(),
            agents: builtin_agents(),
            mods: Vec::new(),
            layouts: BTreeMap::new(),
            warnings: Vec::new(),
        }
    }

    pub fn compile_agents(&self) -> CompiledAgents {
        let mut ignored = Vec::new();
        CompiledAgents::compile(&self.agents, &mut ignored)
    }
}

pub fn builtin_agents() -> AgentsFile {
    serde_json::from_str(BUILTIN_AGENTS).expect("built-in agents parse")
}

fn read_json<T: DeserializeOwned>(path: &Path, warnings: &mut Vec<String>) -> Option<T> {
    let text = match std::fs::read_to_string(path) {
        Ok(text) => text,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return None,
        Err(e) => {
            warnings.push(format!("{}: {e}", path.display()));
            return None;
        }
    };
    match serde_json::from_str::<T>(&text) {
        Ok(value) => Some(value),
        Err(e) => {
            warnings.push(format!("{}: {e}", path.display()));
            None
        }
    }
}

fn json_files(dir: &Path) -> Vec<PathBuf> {
    let mut files: Vec<PathBuf> = std::fs::read_dir(dir)
        .into_iter()
        .flatten()
        .flatten()
        .map(|e| e.path())
        .filter(|p| p.extension().is_some_and(|e| e == "json"))
        .collect();
    files.sort();
    files
}

const SCRIPT_EXTENSIONS: [&str; 3] = ["js", "mjs", "cjs"];

fn is_script(path: &Path) -> bool {
    path.extension().and_then(|e| e.to_str()).is_some_and(|e| SCRIPT_EXTENSIONS.contains(&e))
}

/// Every mod file, JSON or JavaScript, sorted by name. Later files win where
/// two mods set the same thing.
pub fn mod_files(dir: &Path) -> Vec<PathBuf> {
    let mut files: Vec<PathBuf> = std::fs::read_dir(dir)
        .into_iter()
        .flatten()
        .flatten()
        .map(|e| e.path())
        .filter(|p| p.is_file() && (is_script(p) || p.extension().is_some_and(|e| e == "json")))
        .collect();
    files.sort();
    files
}

/// Where the script that runs JavaScript mods lives inside `dir`.
pub fn mod_runtime_path(dir: &Path) -> PathBuf {
    dir.join(".runtime").join("mod.mjs")
}

/// Writes that script if it is missing or out of date.
fn ensure_mod_runtime(dir: &Path) -> io::Result<PathBuf> {
    let path = mod_runtime_path(dir);
    if std::fs::read_to_string(&path).map(|old| old != MOD_RUNTIME).unwrap_or(true) {
        std::fs::create_dir_all(dir.join(".runtime"))?;
        std::fs::write(&path, MOD_RUNTIME)?;
    }
    Ok(path)
}

/// The Node.js program: `$PADDOCK_NODE`, else `node` from PATH.
fn node_program() -> String {
    std::env::var("PADDOCK_NODE").ok().filter(|v| !v.is_empty()).unwrap_or_else(|| "node".into())
}

/// Runs a command and collects its output, giving up after `limit`.
fn output_with_timeout(
    mut command: std::process::Command,
    limit: std::time::Duration,
) -> io::Result<std::process::Output> {
    use std::process::Stdio;
    let mut child = command.stdin(Stdio::null()).stdout(Stdio::piped()).stderr(Stdio::piped()).spawn()?;
    let started = std::time::Instant::now();
    loop {
        if child.try_wait()?.is_some() {
            return child.wait_with_output();
        }
        if started.elapsed() >= limit {
            let _ = child.kill();
            let _ = child.wait();
            return Err(io::Error::new(io::ErrorKind::TimedOut, format!("no answer after {} s", limit.as_secs())));
        }
        std::thread::sleep(std::time::Duration::from_millis(5));
    }
}

/// A JavaScript mod exports the same object a JSON mod holds, except that
/// hooks, key bindings and sidebar sections may be functions. Node evaluates
/// the file and hands back plain data in which each function has become a
/// command that calls it, so nothing else needs to know about JavaScript.
fn read_script_mod(dir: &Path, path: &Path, warnings: &mut Vec<String>) -> Option<ModFile> {
    read_script_mod_with(&node_program(), dir, path, warnings)
}

fn read_script_mod_with(node: &str, dir: &Path, path: &Path, warnings: &mut Vec<String>) -> Option<ModFile> {
    let runtime = match ensure_mod_runtime(dir) {
        Ok(runtime) => runtime,
        Err(e) => {
            warnings.push(format!("{}: cannot write the mod runtime: {e}", path.display()));
            return None;
        }
    };
    let mut command = std::process::Command::new(node);
    command.arg(&runtime).arg("load").arg(path).current_dir(dir);
    let output = match output_with_timeout(command, std::time::Duration::from_secs(10)) {
        Ok(output) => output,
        Err(e) if e.kind() == io::ErrorKind::NotFound => {
            warnings.push(format!(
                "{}: JavaScript mods need Node.js, and `{node}` was not found on PATH; the mod is skipped",
                path.display()
            ));
            return None;
        }
        Err(e) => {
            warnings.push(format!("{}: {e}", path.display()));
            return None;
        }
    };
    if !output.status.success() {
        let reason = String::from_utf8_lossy(&output.stderr);
        let reason =
            reason.lines().rev().find(|l| !l.trim().is_empty()).unwrap_or("it failed to load").trim().to_string();
        warnings.push(format!("{}: {reason}", path.display()));
        return None;
    }
    match serde_json::from_slice::<ModFile>(&output.stdout) {
        Ok(m) => Some(m),
        Err(e) => {
            warnings.push(format!("{}: {e}", path.display()));
            None
        }
    }
}

/// Reads the config directory. Never fails: a missing file means defaults,
/// and a file that does not parse is reported in `warnings` and replaced by
/// the value in `previous` (or the default when there is none), so a bad
/// edit never takes the app down.
pub fn load(dir: &Path, previous: Option<&Loaded>) -> Loaded {
    let mut warnings = Vec::new();
    let before = warnings.len();
    let failed = |warnings: &Vec<String>, before: usize| warnings.len() > before;

    // config.json
    let config = match read_json::<Config>(&dir.join("config.json"), &mut warnings) {
        Some(c) => c,
        None if failed(&warnings, before) => previous.map(|p| p.config.clone()).unwrap_or_default(),
        None => Config::default(),
    };

    // mods/*.json and mods/*.js, in file-name order
    let mut mods = Vec::new();
    for path in mod_files(&dir.join("mods")) {
        let read = if is_script(&path) {
            read_script_mod(dir, &path, &mut warnings)
        } else {
            read_json::<ModFile>(&path, &mut warnings)
        };
        if let Some(mut m) = read {
            if m.name.is_none() {
                m.name = path.file_stem().map(|s| s.to_string_lossy().into_owned());
            }
            if m.enabled {
                mods.push(m);
            }
        }
    }

    // keybindings.json
    let mark = warnings.len();
    let mut keybindings = Keybindings::default();
    match read_json::<Keybindings>(&dir.join("keybindings.json"), &mut warnings) {
        Some(file) => {
            keybindings.prefix = file.prefix;
            for (seq, binding) in file.bindings {
                keybindings.bindings.insert(seq, binding);
            }
        }
        None if failed(&warnings, mark) => {
            if let Some(p) = previous {
                keybindings = p.keybindings.clone();
            }
        }
        None => {}
    }
    for m in &mods {
        for (seq, binding) in &m.keybindings {
            keybindings.bindings.insert(seq.clone(), binding.clone());
        }
    }
    check_keybindings(&mut keybindings, &mut warnings);

    // theme.json
    let mark = warnings.len();
    let mut theme = Theme::default();
    match read_json::<Theme>(&dir.join("theme.json"), &mut warnings) {
        Some(file) => {
            theme.name = file.name;
            theme.border = file.border;
            theme.colors.extend(file.colors);
            theme.glyphs.extend(file.glyphs);
        }
        None if failed(&warnings, mark) => {
            if let Some(p) = previous {
                theme = p.theme.clone();
            }
        }
        None => {}
    }
    for m in &mods {
        theme.apply(&m.theme);
    }
    for (key, value) in &theme.colors {
        if crate::ColorSpec::parse(value).is_none() {
            warnings.push(format!("theme: colour `{key}` has unknown value `{value}`"));
        }
    }

    // agents.json over the built-ins
    let mark = warnings.len();
    let mut agents = builtin_agents();
    match read_json::<AgentsFile>(&dir.join("agents.json"), &mut warnings) {
        Some(file) => {
            agents.kinds.extend(file.kinds);
            if file.generic.is_some() {
                agents.generic = file.generic;
            }
        }
        None if failed(&warnings, mark) => {
            if let Some(p) = previous {
                agents = p.agents.clone();
            }
        }
        None => {}
    }
    CompiledAgents::compile(&agents, &mut warnings);

    // layouts/*.json
    let mut layouts = BTreeMap::new();
    for path in json_files(&dir.join("layouts")) {
        if let Some(file) = read_json::<LayoutFile>(&path, &mut warnings) {
            if let Some(name) = path.file_stem() {
                layouts.insert(name.to_string_lossy().into_owned(), file.spec);
            }
        }
    }

    // hooks
    for m in &mods {
        for hook in &m.hooks {
            let known = hook.on == "*" || EVENT_TYPES.contains(&hook.on.as_str());
            if !known {
                warnings.push(format!(
                    "mod `{}`: hook listens for unknown event `{}`",
                    m.name.as_deref().unwrap_or("?"),
                    hook.on
                ));
            }
        }
    }

    Loaded { dir: dir.to_path_buf(), config, keybindings, theme, agents, mods, layouts, warnings }
}

/// Event types a hook can listen for.
pub const EVENT_TYPES: &[&str] = &[
    "tree.changed",
    "focus.changed",
    "pane.created",
    "pane.closed",
    "pane.exited",
    "pane.resized",
    "pane.state_changed",
    "agent.detected",
    "agent.exited",
    "config.reloaded",
    "server.shutdown",
];

fn check_keybindings(keybindings: &mut Keybindings, warnings: &mut Vec<String>) {
    let prefix = match parse_key(&keybindings.prefix) {
        Ok(key) => key,
        Err(e) => {
            warnings.push(format!("keybindings: prefix: {e}; using ctrl+b"));
            keybindings.prefix = "ctrl+b".into();
            parse_key("ctrl+b").expect("ctrl+b parses")
        }
    };
    for (seq, binding) in &keybindings.bindings {
        if let Err(e) = parse_sequence(seq, prefix) {
            warnings.push(format!("keybindings: `{seq}`: {e}"));
        }
        let action = match binding {
            Binding::Action(name) => Some(name.as_str()),
            Binding::Custom(c) => {
                let set = [c.action.is_some(), c.run.is_some(), c.rpc.is_some()];
                if set.iter().filter(|s| **s).count() != 1 {
                    warnings.push(format!("keybindings: `{seq}` needs exactly one of `action`, `run`, `rpc`"));
                }
                c.action.as_deref()
            }
            Binding::Disabled(()) => None,
        };
        if let Some(name) = action {
            if !is_action(name) {
                warnings.push(format!("keybindings: `{seq}`: unknown action `{name}`"));
            }
        }
    }
}

// ---------------------------------------------------------------------------
// Colours
// ---------------------------------------------------------------------------

/// A colour from `theme.json`, independent of any UI library.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ColorSpec {
    Reset,
    /// One of the sixteen ANSI colours, 0 to 15.
    Ansi(u8),
    Indexed(u8),
    Rgb(u8, u8, u8),
}

impl ColorSpec {
    pub fn parse(text: &str) -> Option<ColorSpec> {
        let t = text.trim().to_ascii_lowercase().replace(['_', '-', ' '], "");
        if let Some(hex) = t.strip_prefix('#') {
            if hex.len() == 6 {
                let n = u32::from_str_radix(hex, 16).ok()?;
                return Some(ColorSpec::Rgb((n >> 16) as u8, (n >> 8) as u8, n as u8));
            }
            return None;
        }
        if let Ok(index) = t.parse::<u8>() {
            return Some(ColorSpec::Indexed(index));
        }
        let ansi = match t.as_str() {
            "reset" | "default" | "none" => return Some(ColorSpec::Reset),
            "black" => 0,
            "red" => 1,
            "green" => 2,
            "yellow" => 3,
            "blue" => 4,
            "magenta" => 5,
            "cyan" => 6,
            "gray" | "grey" => 7,
            "darkgray" | "darkgrey" => 8,
            "lightred" => 9,
            "lightgreen" => 10,
            "lightyellow" => 11,
            "lightblue" => 12,
            "lightmagenta" => 13,
            "lightcyan" => 14,
            "white" => 15,
            _ => return None,
        };
        Some(ColorSpec::Ansi(ansi))
    }
}

// ---------------------------------------------------------------------------
// Compiled agent manifests
// ---------------------------------------------------------------------------

#[derive(Debug, Clone)]
pub struct CompiledRule {
    pub name: String,
    pub state: AgentState,
    pub regex: Regex,
    /// Lines from the bottom this rule looks at; `None` means the region.
    pub lines: Option<u16>,
}

impl CompiledRule {
    /// Whether the rule matches the bottom of the screen. `region` holds the
    /// last non-empty lines, oldest first.
    pub fn matches(&self, region: &[String], default_lines: u16) -> bool {
        let lines = self.lines.unwrap_or(default_lines).max(1) as usize;
        let skip = region.len().saturating_sub(lines);
        self.regex.is_match(&region[skip..].join("\n"))
    }
}

#[derive(Debug, Clone)]
pub struct CompiledKind {
    pub name: String,
    pub label: String,
    pub launch: Vec<String>,
    pub process_names: Vec<String>,
    pub argv: Vec<Regex>,
    pub region_lines: u16,
    pub rules: Vec<CompiledRule>,
    pub activity: bool,
    pub prompt: PromptRules,
}

/// Agent manifests with their regular expressions compiled.
#[derive(Debug, Clone, Default)]
pub struct CompiledAgents {
    pub kinds: BTreeMap<String, CompiledKind>,
    pub generic_region_lines: u16,
    pub generic: Vec<CompiledRule>,
}

fn compile_rules(owner: &str, rules: &[ScreenRule], warnings: &mut Vec<String>) -> Vec<CompiledRule> {
    let mut out = Vec::new();
    for rule in rules {
        let state = if rule.state == AgentState::Done {
            warnings.push(format!(
                "agents: {owner}: rule `{}` says `done`; rules can only say working, blocked or idle (using idle)",
                rule.name
            ));
            AgentState::Idle
        } else {
            rule.state
        };
        match RegexBuilder::new(&rule.pattern).multi_line(true).build() {
            Ok(regex) => out.push(CompiledRule { name: rule.name.clone(), state, regex, lines: rule.lines }),
            Err(e) => warnings.push(format!("agents: {owner}: rule `{}`: {e}", rule.name)),
        }
    }
    out
}

impl CompiledAgents {
    pub fn compile(file: &AgentsFile, warnings: &mut Vec<String>) -> CompiledAgents {
        let mut kinds = BTreeMap::new();
        for (name, kind) in &file.kinds {
            let mut argv = Vec::new();
            for pattern in &kind.detect.argv_patterns {
                match Regex::new(pattern) {
                    Ok(r) => argv.push(r),
                    Err(e) => warnings.push(format!("agents: {name}: argv pattern: {e}")),
                }
            }
            kinds.insert(
                name.clone(),
                CompiledKind {
                    name: name.clone(),
                    label: kind.label.clone().unwrap_or_else(|| name.clone()),
                    launch: kind.launch.clone(),
                    process_names: kind.detect.process_names.clone(),
                    argv,
                    region_lines: kind.screen.region_lines.max(1),
                    rules: compile_rules(name, &kind.screen.rules, warnings),
                    activity: kind.activity,
                    prompt: kind.prompt.clone(),
                },
            );
        }
        let generic_rules = file.generic.clone().unwrap_or_default();
        CompiledAgents {
            kinds,
            generic_region_lines: generic_rules.region_lines.max(1),
            generic: compile_rules("generic", &generic_rules.rules, warnings),
        }
    }

    /// Which agent kind, if any, the given foreground processes belong to.
    pub fn detect(&self, processes: &[ProcessInfo]) -> Option<&CompiledKind> {
        // Executable names are checked across all kinds first: they are the
        // stronger signal than an argument that happens to mention an agent.
        for process in processes {
            let argv0 = process.argv.first().map(|a| base_name(a));
            for kind in self.kinds.values() {
                let hit = kind.process_names.iter().any(|n| *n == process.name || Some(n.as_str()) == argv0);
                if hit {
                    return Some(kind);
                }
            }
        }
        for process in processes {
            // Only interpreters carry the agent in their arguments.
            if !is_interpreter(&process.name) {
                continue;
            }
            for kind in self.kinds.values() {
                if process.argv.iter().skip(1).take(3).any(|arg| kind.argv.iter().any(|r| r.is_match(arg))) {
                    return Some(kind);
                }
            }
        }
        None
    }
}

fn base_name(path: &str) -> &str {
    path.rsplit(['/', '\\']).next().unwrap_or(path)
}

fn is_interpreter(name: &str) -> bool {
    let n = name.to_ascii_lowercase();
    ["node", "bun", "deno", "python", "ruby", "uv", "npx", "tsx"].iter().any(|i| n.starts_with(i))
}

// ---------------------------------------------------------------------------
// Writing the directory
// ---------------------------------------------------------------------------

fn write_if_missing(path: &Path, content: &str, written: &mut Vec<PathBuf>) -> io::Result<()> {
    if !path.exists() {
        std::fs::write(path, content)?;
        written.push(path.to_path_buf());
    }
    Ok(())
}

fn write_if_changed(path: &Path, content: &str, written: &mut Vec<PathBuf>) -> io::Result<()> {
    if std::fs::read_to_string(path).map(|old| old != content).unwrap_or(true) {
        std::fs::write(path, content)?;
        written.push(path.to_path_buf());
    }
    Ok(())
}

fn pretty<T: schemars::JsonSchema>() -> String {
    let schema = schemars::schema_for!(T);
    let mut text = serde_json::to_string_pretty(&schema).unwrap_or_default();
    text.push('\n');
    text
}

/// Makes sure the config directory exists and is documented.
///
/// Files a person edits (`config.json`, `keybindings.json`, `theme.json`,
/// `agents.json`, one sample layout and one disabled sample mod) are written
/// only if missing. Generated files (`AGENTS.md`, `schema/`) are rewritten
/// whenever their content is out of date. Returns the paths written.
pub fn init_dir(dir: &Path) -> io::Result<Vec<PathBuf>> {
    let mut written = Vec::new();
    std::fs::create_dir_all(dir.join("layouts"))?;
    std::fs::create_dir_all(dir.join("mods"))?;
    std::fs::create_dir_all(dir.join("schema"))?;
    // Kept current silently: it is an implementation detail of JavaScript
    // mods, not a file anyone needs to be told about.
    ensure_mod_runtime(dir)?;

    write_if_missing(&dir.join("config.json"), DEFAULT_CONFIG, &mut written)?;
    write_if_missing(&dir.join("keybindings.json"), DEFAULT_KEYBINDINGS, &mut written)?;
    write_if_missing(&dir.join("theme.json"), DEFAULT_THEME, &mut written)?;
    write_if_missing(&dir.join("agents.json"), USER_AGENTS, &mut written)?;
    if json_files(&dir.join("layouts")).is_empty() {
        write_if_missing(&dir.join("layouts").join("agents.json"), DEFAULT_LAYOUT, &mut written)?;
    }
    if json_files(&dir.join("mods")).is_empty() {
        write_if_missing(&dir.join("mods").join("example.json"), EXAMPLE_MOD, &mut written)?;
    }

    let schema = dir.join("schema");
    write_if_changed(&schema.join("config.schema.json"), &pretty::<Config>(), &mut written)?;
    write_if_changed(&schema.join("keybindings.schema.json"), &pretty::<Keybindings>(), &mut written)?;
    write_if_changed(&schema.join("theme.schema.json"), &pretty::<Theme>(), &mut written)?;
    write_if_changed(&schema.join("agents.schema.json"), &pretty::<AgentsFile>(), &mut written)?;
    write_if_changed(&schema.join("mod.schema.json"), &pretty::<ModFile>(), &mut written)?;
    write_if_changed(&schema.join("layout.schema.json"), &pretty::<LayoutSpec>(), &mut written)?;
    write_if_changed(&schema.join("agents.builtin.json"), BUILTIN_AGENTS, &mut written)?;
    write_if_changed(&dir.join("AGENTS.md"), &crate::agents_md::render(dir), &mut written)?;
    Ok(written)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn temp_dir(tag: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("paddock-config-test-{tag}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn shipped_defaults_load_without_warnings() {
        let dir = temp_dir("defaults");
        let written = init_dir(&dir).unwrap();
        assert!(written.iter().any(|p| p.ends_with("AGENTS.md")));
        let loaded = load(&dir, None);
        assert_eq!(loaded.warnings, Vec::<String>::new());
        let mut config = loaded.config.clone();
        config.schema = None;
        assert_eq!(config, Config::default(), "config.json on disk and the built-in defaults differ");
        assert!(loaded.layouts.contains_key("agents"));
        assert!(loaded.mods.is_empty(), "the example mod ships disabled");
        assert!(loaded.agents.kinds.contains_key("claude"));
        // A second run rewrites nothing.
        assert!(init_dir(&dir).unwrap().is_empty());
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn a_broken_file_keeps_the_previous_value_and_says_why() {
        let dir = temp_dir("broken");
        init_dir(&dir).unwrap();
        std::fs::write(dir.join("config.json"), r#"{"scrollback_lines": 123}"#).unwrap();
        let first = load(&dir, None);
        assert_eq!(first.config.scrollback_lines, 123);
        std::fs::write(dir.join("config.json"), r#"{"scrolback_lines": 9}"#).unwrap();
        let second = load(&dir, Some(&first));
        assert_eq!(second.config.scrollback_lines, 123);
        assert!(second.warnings.iter().any(|w| w.contains("scrolback_lines")), "{:?}", second.warnings);
        std::fs::remove_dir_all(&dir).unwrap();
    }

    fn node_available() -> bool {
        std::process::Command::new("node").arg("--version").output().is_ok()
    }

    #[test]
    fn the_sample_javascript_mod_loads_as_plain_data() {
        if !node_available() {
            eprintln!("skipped: needs node");
            return;
        }
        let dir = temp_dir("jsmod");
        std::fs::create_dir_all(dir.join("mods")).unwrap();
        let file = dir.join("mods").join("waiting.js");
        std::fs::write(&file, EXAMPLE_JS_MOD).unwrap();
        // An ES module works the same way.
        std::fs::write(
            dir.join("mods").join("zz-esm.mjs"),
            "export default { enabled: true, sidebar: [{ title: 'T', command: async () => 'hello' }] };",
        )
        .unwrap();
        let loaded = load(&dir, None);
        assert_eq!(loaded.warnings, Vec::<String>::new());
        assert_eq!(loaded.mods.len(), 2);
        let m = &loaded.mods[0];
        assert_eq!(m.name.as_deref(), Some("waiting"));
        let Command::Argv(argv) = &m.hooks[0].run else { panic!("a function hook becomes an argv command") };
        assert_eq!(&argv[2..], ["call", file.to_str().unwrap(), "hooks", "0", "run"]);
        assert!(Path::new(&argv[1]).ends_with(".runtime/mod.mjs") && Path::new(&argv[1]).is_file());
        let Binding::Custom(key) = &loaded.keybindings.bindings["prefix G"] else { panic!("a custom binding") };
        assert_eq!(key.description.as_deref(), Some("Open git log"));
        assert!(key.run.as_deref().unwrap().contains("'keybindings' 'prefix G' --pane '${pane}'"));
        assert!(m.sidebar[0].command.contains("'sidebar' '0' 'command'"));
        assert_eq!(loaded.theme.colors["accent"], "magenta");
        assert!(loaded.mods[1].sidebar[0].command.contains("zz-esm.mjs"));

        // A script that throws, or puts a function where none belongs, is
        // reported with its own message and skipped.
        std::fs::write(dir.join("mods").join("bad.js"), "module.exports = { theme: { colors: { accent: () => 1 } } };")
            .unwrap();
        std::fs::write(dir.join("mods").join("worse.js"), "throw new Error('boom at load');").unwrap();
        let loaded = load(&dir, None);
        assert_eq!(loaded.mods.len(), 2);
        assert_eq!(loaded.warnings.len(), 2, "{:?}", loaded.warnings);
        assert!(
            loaded.warnings[0].contains("bad.js") && loaded.warnings[0].contains("accent"),
            "{:?}",
            loaded.warnings
        );
        assert!(loaded.warnings[1].contains("worse.js") && loaded.warnings[1].contains("boom at load"));
    }

    #[test]
    fn without_node_a_javascript_mod_is_skipped_with_a_clear_warning() {
        let dir = temp_dir("nonode");
        std::fs::create_dir_all(dir.join("mods")).unwrap();
        let file = dir.join("mods").join("x.js");
        std::fs::write(&file, "module.exports = {};").unwrap();
        let mut warnings = Vec::new();
        assert!(read_script_mod_with("/nonexistent/bin/node", &dir, &file, &mut warnings).is_none());
        assert_eq!(warnings.len(), 1);
        assert!(warnings[0].contains("need Node.js") && warnings[0].contains("x.js"), "{warnings:?}");
    }

    #[test]
    fn user_bindings_mods_and_agents_merge_over_defaults() {
        let dir = temp_dir("merge");
        init_dir(&dir).unwrap();
        std::fs::write(
            dir.join("keybindings.json"),
            r#"{"prefix":"ctrl+a","bindings":{"prefix v":null,"alt+n":"tab.next","prefix y":"nope.nope"}}"#,
        )
        .unwrap();
        std::fs::write(
            dir.join("mods").join("m.json"),
            r##"{"keybindings":{"prefix t":{"run":"true"}},"theme":{"colors":{"accent":"#ff8800"}},
                "hooks":[{"on":"pane.state_changed","when":{"new":"blocked"},"run":["true"]}]}"##,
        )
        .unwrap();
        std::fs::write(
            dir.join("agents.json"),
            r#"{"kinds":{"mybot":{"launch":["mybot"],"detect":{"process_names":["mybot"]},
                "screen":{"rules":[{"name":"ask","state":"blocked","pattern":"\\?\\s*$"},{"name":"bad","state":"idle","pattern":"("}]}}}}"#,
        )
        .unwrap();
        let loaded = load(&dir, None);
        assert_eq!(loaded.keybindings.prefix, "ctrl+a");
        assert_eq!(loaded.keybindings.bindings.get("prefix v"), Some(&Binding::Disabled(())));
        assert_eq!(loaded.keybindings.bindings.get("prefix -"), Some(&Binding::Action("pane.split_down".into())));
        assert!(matches!(loaded.keybindings.bindings.get("prefix t"), Some(Binding::Custom(_))));
        assert_eq!(loaded.theme.colors["accent"], "#ff8800");
        assert_eq!(loaded.mods.len(), 1);
        assert!(loaded.warnings.iter().any(|w| w.contains("nope.nope")));
        assert!(loaded.warnings.iter().any(|w| w.contains("rule `bad`")));
        let compiled = loaded.compile_agents();
        assert_eq!(compiled.kinds["mybot"].rules.len(), 1);
        assert!(compiled.kinds.contains_key("claude"));
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn process_detection_matches_names_and_interpreter_arguments() {
        let agents = CompiledAgents::compile(&builtin_agents(), &mut Vec::new());
        let p = |name: &str, argv: &[&str]| ProcessInfo {
            pid: 1,
            name: name.into(),
            argv: argv.iter().map(|s| s.to_string()).collect(),
        };
        assert_eq!(agents.detect(&[p("claude", &["claude"])]).unwrap().name, "claude");
        assert_eq!(
            agents
                .detect(&[p("node", &["node", "/usr/lib/node_modules/@anthropic-ai/claude-code/cli.js"])])
                .unwrap()
                .name,
            "claude"
        );
        assert_eq!(
            agents.detect(&[p("python3", &["python3", "/usr/bin/aider", "--model", "x"])]).unwrap().name,
            "aider"
        );
        assert_eq!(agents.detect(&[p("codex", &["codex", "exec"])]).unwrap().name, "codex");
        assert!(agents.detect(&[p("vim", &["vim", "claude.md"])]).is_none());
        assert!(agents.detect(&[p("bash", &["bash"])]).is_none());
        assert!(agents.detect(&[p("cat", &["cat", "/usr/bin/aider"])]).is_none());
    }

    #[test]
    fn colours() {
        assert_eq!(ColorSpec::parse("#ff8800"), Some(ColorSpec::Rgb(255, 136, 0)));
        assert_eq!(ColorSpec::parse("Light_Red"), Some(ColorSpec::Ansi(9)));
        assert_eq!(ColorSpec::parse("208"), Some(ColorSpec::Indexed(208)));
        assert_eq!(ColorSpec::parse("reset"), Some(ColorSpec::Reset));
        assert_eq!(ColorSpec::parse("puce"), None);
    }
}
