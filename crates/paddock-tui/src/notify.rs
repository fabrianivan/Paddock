//! Telling the user that an agent needs them while they look elsewhere.

use paddock_config::{NotifyConfig, NotifyMethod};
use paddock_proto::{AgentState, PaneInfo, StateSource, Tree};
use std::collections::HashMap;
use std::io::Write;
use std::process::{Command, Stdio};

pub struct Notice {
    pub state: AgentState,
    pub pane: String,
    pub text: String,
}

/// The one to name in a notice: an agent, or any program that reports its own
/// state. Ordinary commands come and go without one.
fn who(pane: &PaneInfo) -> Option<String> {
    match &pane.agent {
        Some(agent) => Some(agent.name.clone().unwrap_or_else(|| agent.kind.clone())),
        None if matches!(pane.state.source, StateSource::Osc | StateSource::Report) => Some(pane.label()),
        None => None,
    }
}

/// Which agents just came to need the user, given the states seen before.
/// `on_screen` lists the panes in view; with the terminal itself in the
/// background nothing counts as seen.
pub fn news(
    before: &HashMap<String, AgentState>,
    tree: &Tree,
    on_screen: &[String],
    terminal_focused: bool,
    config: &NotifyConfig,
) -> Vec<Notice> {
    let mut notices = Vec::new();
    for workspace in tree.workspaces() {
        for pane in workspace.tabs.iter().flat_map(|t| t.panes.iter()) {
            let (Some(old), Some(who)) = (before.get(&pane.id), who(pane)) else { continue };
            if terminal_focused && on_screen.contains(&pane.id) {
                continue;
            }
            // In the tab in front, the daemon goes from working straight to
            // idle: it cannot know that the window is in the background.
            let state = match (old, pane.state.state) {
                (AgentState::Working | AgentState::Blocked, AgentState::Idle) if !terminal_focused => AgentState::Done,
                (_, state) => state,
            };
            let changed = *old != state && *old != pane.state.state;
            if !changed || !config.on.contains(&state) {
                continue;
            }
            let what = match state {
                AgentState::Blocked => "needs you",
                AgentState::Done => "is done",
                AgentState::Working => "started working",
                AgentState::Idle => "is idle",
            };
            let mut text = format!("{who} {what} in {}", workspace.name);
            if let Some(message) = &pane.state.message {
                text.push_str(&format!(": {message}"));
            }
            notices.push(Notice { state, pane: pane.id.clone(), text });
        }
    }
    notices
}

pub fn states(tree: &Tree) -> HashMap<String, AgentState> {
    tree.panes().map(|p| (p.id.clone(), p.state.state)).collect()
}

/// The escape sequences for one notice. The text comes from programs in the
/// panes, so nothing in it may end or start a sequence.
fn sequence(text: &str, method: NotifyMethod) -> String {
    let clean: String = text.chars().filter(|c| !c.is_control()).take(200).collect();
    match method {
        NotifyMethod::Desktop => format!("\x1b]9;{clean}\x07\x07"),
        NotifyMethod::Bell => "\x07".into(),
        NotifyMethod::Off => String::new(),
    }
}

pub fn send(notice: &Notice, config: &NotifyConfig) -> Result<(), String> {
    let mut out = std::io::stdout();
    let _ = out.write_all(sequence(&notice.text, config.method).as_bytes()).and_then(|_| out.flush());
    let Some(command) = &config.command else { return Ok(()) };
    // The text goes in the environment, never into the command line.
    let child = Command::new("sh")
        .args(["-c", command])
        .env("PADDOCK_TEXT", &notice.text)
        .env("PADDOCK_STATE", notice.state.to_string())
        .env("PADDOCK_NOTICE_PANE", &notice.pane)
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn();
    match child {
        Ok(mut child) => {
            std::thread::spawn(move || child.wait());
            Ok(())
        }
        Err(e) => Err(format!("ui.notify.command: {e}")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn tree(state: &str, message: Option<&str>) -> Tree {
        let state = json!({ "state": state, "source": "report", "since_ms": 0, "message": message });
        let rollup = json!({ "state": "idle", "working": 0, "blocked": 0, "done": 0, "idle": 1 });
        let agent = json!({ "kind": "claude", "name": "impl", "detected_by": "process", "running": true });
        let mut pane =
            json!({ "id": "p1", "tab": "t1", "workspace": "w1", "session": "s1", "title": "x", "cwd": "/x" });
        for (key, value) in [("command", json!(["sh"])), ("rows", json!(2)), ("cols", json!(2)), ("alive", json!(true))]
        {
            pane[key] = value;
        }
        for (key, value) in [("created_at_ms", json!(0)), ("state", state), ("agent", agent)] {
            pane[key] = value;
        }
        let tab = json!({ "id": "t1", "workspace": "w1", "session": "s1", "name": "main", "rollup": rollup, "panes": [pane] });
        let workspace = json!({ "id": "w1", "session": "s1", "name": "api", "path": "/x", "created_at_ms": 0, "rollup": rollup, "tabs": [tab] });
        let session =
            json!({ "id": "s1", "name": "main", "created_at_ms": 0, "rollup": rollup, "workspaces": [workspace] });
        serde_json::from_value(json!({ "rev": 1, "agents": [], "focus": {}, "sessions": [session] })).unwrap()
    }

    #[test]
    fn only_news_from_out_of_sight_is_worth_a_notice() {
        let config = NotifyConfig::default();
        let working = HashMap::from([("p1".to_string(), AgentState::Working)]);
        let here = vec!["p1".to_string()];
        let blocked = tree("blocked", Some("Bash: npm test"));
        let texts = |b: &HashMap<_, _>, t: &Tree, on: &[String], focused| {
            news(b, t, on, focused, &config).into_iter().map(|n| n.text).collect::<Vec<_>>()
        };
        assert_eq!(texts(&working, &blocked, &[], true), ["impl needs you in api: Bash: npm test"]);
        assert!(texts(&working, &blocked, &here, true).is_empty(), "the user is looking at it");
        assert_eq!(texts(&working, &blocked, &here, false).len(), 1, "the window is in the background");
        assert!(texts(&states(&blocked), &blocked, &[], true).is_empty(), "said once");
        assert!(texts(&HashMap::new(), &blocked, &[], true).is_empty(), "nothing at start");
        assert_eq!(texts(&working, &tree("idle", None), &here, false), ["impl is done in api"]);
        assert!(texts(&working, &tree("idle", None), &here, true).is_empty());
    }

    #[test]
    fn program_text_cannot_break_out_of_the_sequence() {
        assert_eq!(sequence("a\x07\x1b]52;c;x\x07b", NotifyMethod::Desktop), "\x1b]9;a]52;c;xb\x07\x07");
        assert_eq!(sequence("a", NotifyMethod::Off), "");
    }
}
