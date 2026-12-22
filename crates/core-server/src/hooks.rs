//! Hooks: commands from `mods/*.json` that run when events happen.

use crate::shared::Shared;
use paddock_config::{Command as HookCommand, Hook};
use paddock_proto::{env, Event};
use std::collections::BTreeMap;
use std::io::Write;
use std::process::{Command, Stdio};
use std::sync::mpsc::Receiver;
use std::sync::Arc;

/// The fields of an event a hook can filter on and use as `${name}`.
fn fields(event: &Event) -> BTreeMap<&'static str, String> {
    let mut f = BTreeMap::new();
    match event {
        Event::PaneStateChanged { pane, tab, workspace, session, agent, kind, old, new } => {
            f.insert("pane", pane.clone());
            f.insert("tab", tab.clone());
            f.insert("workspace", workspace.clone());
            f.insert("session", session.clone());
            f.insert("agent", agent.clone().unwrap_or_default());
            f.insert("kind", kind.clone().unwrap_or_default());
            f.insert("old", old.to_string());
            f.insert("new", new.state.to_string());
            f.insert("message", new.message.clone().unwrap_or_default());
        }
        Event::PaneCreated { pane, tab, workspace, session }
        | Event::PaneClosed { pane, tab, workspace, session } => {
            f.insert("pane", pane.clone());
            f.insert("tab", tab.clone());
            f.insert("workspace", workspace.clone());
            f.insert("session", session.clone());
        }
        Event::PaneExited { pane, exit_code } => {
            f.insert("pane", pane.clone());
            f.insert("exit_code", exit_code.map(|c| c.to_string()).unwrap_or_default());
        }
        Event::PaneResized { pane, .. } => {
            f.insert("pane", pane.clone());
        }
        Event::AgentDetected { pane, kind, name } | Event::AgentExited { pane, kind, name } => {
            f.insert("pane", pane.clone());
            f.insert("kind", kind.clone());
            f.insert("agent", name.clone().unwrap_or_default());
        }
        Event::FocusChanged { focus } => {
            f.insert("pane", focus.pane.clone().unwrap_or_default());
            f.insert("tab", focus.tab.clone().unwrap_or_default());
            f.insert("workspace", focus.workspace.clone().unwrap_or_default());
            f.insert("session", focus.session.clone().unwrap_or_default());
        }
        _ => {}
    }
    f
}

fn matches(hook: &Hook, event: &Event, fields: &BTreeMap<&'static str, String>) -> bool {
    if hook.on != "*" && hook.on != event.type_name() {
        return false;
    }
    hook.when.iter().all(|(key, wanted)| fields.get(key.as_str()).is_some_and(|v| v == wanted))
}

fn substitute(text: &str, fields: &BTreeMap<&'static str, String>) -> String {
    let mut out = text.to_string();
    for (key, value) in fields {
        out = out.replace(&format!("${{{key}}}"), value);
    }
    out
}

fn run(shared: &Shared, hook: &Hook, event: &Event, fields: &BTreeMap<&'static str, String>) {
    let mut command = match &hook.run {
        HookCommand::Shell(line) => {
            let mut c = if cfg!(windows) { Command::new("cmd") } else { Command::new("sh") };
            c.arg(if cfg!(windows) { "/C" } else { "-c" }).arg(line);
            // In a shell line the fields are ordinary variables: ${pane}.
            for (key, value) in fields {
                c.env(key, value);
            }
            c
        }
        HookCommand::Argv(argv) => {
            let Some((program, args)) = argv.split_first() else { return };
            let expand = |s: &str| {
                let s = substitute(s, fields);
                paddock_config::expand_tilde(&s).to_string_lossy().into_owned()
            };
            let mut c = Command::new(expand(program));
            c.args(args.iter().map(|a| expand(a)));
            c
        }
    };
    command
        .env("PADDOCK_EVENT", event.type_name())
        .env(env::SOCKET, &shared.socket)
        .env(env::CONFIG_DIR, &shared.config_dir)
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::inherit());
    for (key, var) in [("pane", env::PANE), ("tab", env::TAB), ("workspace", env::WORKSPACE), ("session", env::SESSION)] {
        if let Some(value) = fields.get(key).filter(|v| !v.is_empty()) {
            command.env(var, value);
        }
    }
    let payload = serde_json::to_vec(event).unwrap_or_default();
    match command.spawn() {
        Ok(mut child) => {
            std::thread::spawn(move || {
                if let Some(mut stdin) = child.stdin.take() {
                    let _ = stdin.write_all(&payload);
                }
                let _ = child.wait();
            });
        }
        Err(e) => eprintln!("hook for {} failed to start: {e}", event.type_name()),
    }
}

/// The hooks thread: receives every event except terminal output.
pub fn run_loop(shared: Arc<Shared>, events: Receiver<Event>) {
    for event in events {
        let cfg = shared.config();
        if cfg.loaded.mods.iter().all(|m| m.hooks.is_empty()) {
            continue;
        }
        let fields = fields(&event);
        for hook in cfg.loaded.mods.iter().flat_map(|m| m.hooks.iter()) {
            if matches(hook, &event, &fields) {
                run(&shared, hook, &event, &fields);
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use paddock_proto::{AgentState, StateInfo};

    #[test]
    fn when_filters_on_event_fields() {
        let event = Event::PaneStateChanged {
            pane: "p3".into(),
            tab: "t1".into(),
            workspace: "w1".into(),
            session: "s1".into(),
            agent: Some("reviewer".into()),
            kind: Some("codex".into()),
            old: AgentState::Working,
            new: StateInfo { state: AgentState::Blocked, ..StateInfo::idle() },
        };
        let f = fields(&event);
        let hook = |on: &str, when: &[(&str, &str)]| Hook {
            on: on.into(),
            when: when.iter().map(|(k, v)| (k.to_string(), v.to_string())).collect(),
            run: HookCommand::Shell("true".into()),
        };
        assert!(matches(&hook("pane.state_changed", &[("new", "blocked")]), &event, &f));
        assert!(matches(&hook("*", &[("agent", "reviewer"), ("kind", "codex")]), &event, &f));
        assert!(!matches(&hook("pane.state_changed", &[("new", "done")]), &event, &f));
        assert!(!matches(&hook("pane.exited", &[]), &event, &f));
        assert_eq!(substitute("${agent} in ${pane}: ${new}", &f), "reviewer in p3: blocked");
    }
}
