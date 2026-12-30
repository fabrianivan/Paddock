//! Hooks for agent CLIs: the agent itself says when it works, asks or is done.
//!
//! Claude Code and Codex call their hooks the same way: a command per event,
//! listed in a JSON file, that gets the event as JSON on stdin. `install`
//! writes one entry per event into that file; each runs `agent-ctl hook
//! <kind>`, which turns the event into a state report for the pane.
//!
//! A hook must never get in the agent's way. It prints nothing (some events
//! feed stdout to the model), always succeeds, and outside paddock does not
//! even start a process.

use crate::cli::{HookAgent, IntegrationCmd};
use crate::{env_var, Ctx, Outcome};
use paddock_client::ClientError;
use paddock_proto::*;
use serde_json::{json, Map, Value};
use std::io::{self, Read};
use std::path::{Path, PathBuf};

/// `working` is only a hint: hooks fire at every step, and if one is missed
/// (an interrupt in an older version, say) the screen decides soon after.
const WORKING_TTL_MS: u64 = 20_000;
const MESSAGE_CHARS: usize = 120;

impl HookAgent {
    const ALL: [HookAgent; 2] = [HookAgent::Claude, HookAgent::Codex];

    fn kind(self) -> &'static str {
        match self {
            HookAgent::Claude => "claude",
            HookAgent::Codex => "codex",
        }
    }

    fn label(self) -> &'static str {
        match self {
            HookAgent::Claude => "Claude Code",
            HookAgent::Codex => "Codex CLI",
        }
    }

    fn file(self) -> PathBuf {
        let (variable, default, name) = match self {
            HookAgent::Claude => ("CLAUDE_CONFIG_DIR", "~/.claude", "settings.json"),
            HookAgent::Codex => ("CODEX_HOME", "~/.codex", "hooks.json"),
        };
        env_var(variable).map(PathBuf::from).unwrap_or_else(|| paddock_config::expand_tilde(default)).join(name)
    }

    fn events(self) -> &'static [&'static str] {
        match self {
            HookAgent::Claude => &[
                "SessionStart",
                "UserPromptSubmit",
                "PreToolUse",
                "PermissionRequest",
                "PostToolUse",
                "PostToolUseFailure",
                "Notification",
                "Stop",
                "StopFailure",
                "Interrupt",
                "SessionEnd",
            ],
            HookAgent::Codex => &[
                "SessionStart",
                "UserPromptSubmit",
                "PreToolUse",
                "PermissionRequest",
                "PostToolUse",
                "Stop",
                "Interrupt",
                "SessionEnd",
            ],
        }
    }

    /// `$PADDOCK_CTL` is set in every pane and nowhere else.
    fn command(self) -> String {
        format!("[ -z \"$PADDOCK_CTL\" ] || \"$PADDOCK_CTL\" hook {} || true", self.kind())
    }
}

fn is_ours(command: &str) -> bool {
    command.contains("PADDOCK_CTL") && command.contains(" hook ")
}

// -- the hook ---------------------------------------------------------------

#[derive(Debug, PartialEq)]
enum Report {
    Working,
    Blocked(Option<String>),
    Done(Option<String>),
    /// Back to what the screen shows.
    Clear,
    Nothing,
}

fn one_line(text: &str) -> Option<String> {
    let text = text.split_whitespace().collect::<Vec<_>>().join(" ");
    if text.is_empty() {
        return None;
    }
    let mut out: String = text.chars().take(MESSAGE_CHARS).collect();
    if out.len() < text.len() {
        out.push('…');
    }
    Some(out)
}

/// What a tool call is about, in a few words: `Bash: npm test`.
fn describe_tool(event: &Value) -> Option<String> {
    let tool = event["tool_name"].as_str()?;
    let input = &event["tool_input"];
    let detail = match &input["command"] {
        // Codex may pass the command as a list of words.
        Value::Array(words) => Some(words.iter().filter_map(Value::as_str).collect::<Vec<_>>().join(" ")),
        Value::String(command) => Some(command.clone()),
        _ => ["file_path", "url", "path", "description"].iter().find_map(|k| input[k].as_str()).map(str::to_string),
    };
    one_line(&match detail {
        Some(detail) => format!("{tool}: {detail}"),
        None => tool.to_string(),
    })
}

fn interpret(event: &Value) -> Report {
    let tool = event["tool_name"].as_str().unwrap_or("");
    match event["hook_event_name"].as_str().unwrap_or("") {
        // These two tools are questions to the user, not work.
        "PreToolUse" if tool == "AskUserQuestion" => {
            let question = event["tool_input"]["questions"][0]["question"].as_str();
            Report::Blocked(question.and_then(one_line))
        }
        "PreToolUse" if tool == "ExitPlanMode" => Report::Blocked(Some("Approve the plan?".into())),
        "UserPromptSubmit" | "PreToolUse" | "PostToolUse" | "PostToolUseFailure" => Report::Working,
        // In these modes the agent settles the request by itself. If it asks
        // after all, the notification or the screen says so.
        "PermissionRequest"
            if matches!(event["permission_mode"].as_str(), Some("auto" | "dontAsk" | "bypassPermissions")) =>
        {
            Report::Nothing
        }
        "PermissionRequest" => Report::Blocked(describe_tool(event)),
        "Notification" => match event["notification_type"].as_str().unwrap_or("") {
            "permission_prompt" | "elicitation_dialog" | "elicitation_url_dialog" | "agent_needs_input" => {
                Report::Blocked(event["message"].as_str().and_then(one_line))
            }
            _ => Report::Nothing,
        },
        "Stop" => Report::Done(None),
        "StopFailure" => {
            let why = event["error"].as_str().and_then(one_line).unwrap_or_else(|| "error".into());
            Report::Done(Some(format!("stopped: {why}")))
        }
        "SessionStart" | "Interrupt" | "SessionEnd" => Report::Clear,
        _ => Report::Nothing,
    }
}

/// Handles one event. Nothing that goes wrong here is the agent's problem.
pub fn hook(ctx: &Ctx, kind: &str) {
    let mut text = String::new();
    if io::stdin().read_to_string(&mut text).is_err() {
        return;
    }
    let Some(pane) = env_var(env::PANE) else { return };
    let Ok(event) = serde_json::from_str::<Value>(&text) else { return };
    let (state, message, ttl_ms, until_input) = match interpret(&event) {
        Report::Nothing => return,
        Report::Clear => {
            if let Ok(mut client) = ctx.existing() {
                let _ = client.call::<PaneClearState>(&PaneClearStateParams { pane: Some(pane) });
            }
            return;
        }
        Report::Working => (AgentState::Working, None, Some(WORKING_TTL_MS), false),
        Report::Blocked(message) => (AgentState::Blocked, message, None, true),
        Report::Done(message) => (AgentState::Done, message, None, true),
    };
    let Ok(mut client) = ctx.existing() else { return };
    let _ = client.call::<PaneReportState>(&PaneReportStateParams {
        pane: Some(pane),
        state,
        agent: Some(kind.to_string()),
        message,
        ttl_ms,
        until_input,
        reporter_pid: Some(std::process::id()),
    });
}

// -- the settings file ------------------------------------------------------

fn failed(path: &Path, why: impl std::fmt::Display) -> ClientError {
    ClientError::Io(io::Error::other(format!("{}: {why}", path.display())))
}

fn read(path: &Path) -> Result<Map<String, Value>, ClientError> {
    let text = match std::fs::read_to_string(path) {
        Ok(text) => text,
        Err(e) if e.kind() == io::ErrorKind::NotFound => return Ok(Map::new()),
        Err(e) => return Err(failed(path, e)),
    };
    if text.trim().is_empty() {
        return Ok(Map::new());
    }
    match serde_json::from_str(&text) {
        Ok(Value::Object(map)) => Ok(map),
        Ok(_) => Err(failed(path, "not a JSON object; left as it is")),
        Err(e) => Err(failed(path, format!("not valid JSON ({e}); left as it is"))),
    }
}

/// Removes our entries, and whatever that leaves empty. Returns how many.
fn strip(settings: &mut Map<String, Value>) -> usize {
    let Some(hooks) = settings.get_mut("hooks").and_then(Value::as_object_mut) else { return 0 };
    let mut removed = 0;
    let mut emptied = Vec::new();
    for (event, groups) in hooks.iter_mut() {
        let Some(groups) = groups.as_array_mut() else { continue };
        let before = removed;
        groups.retain_mut(|group| {
            let Some(handlers) = group.get_mut("hooks").and_then(Value::as_array_mut) else { return true };
            let count = handlers.len();
            handlers.retain(|h| !h["command"].as_str().is_some_and(is_ours));
            removed += count - handlers.len();
            count == handlers.len() || !handlers.is_empty()
        });
        if groups.is_empty() && removed > before {
            emptied.push(event.clone());
        }
    }
    for event in emptied {
        hooks.shift_remove(&event);
    }
    if hooks.is_empty() && removed > 0 {
        settings.shift_remove("hooks");
    }
    removed
}

fn add(settings: &mut Map<String, Value>, agent: HookAgent) -> Result<(), &'static str> {
    strip(settings);
    let hooks = settings.entry("hooks").or_insert_with(|| json!({}));
    let hooks = hooks.as_object_mut().ok_or("`hooks` is not an object; left as it is")?;
    for event in agent.events() {
        let groups = hooks.entry(*event).or_insert_with(|| json!([]));
        let groups = groups.as_array_mut().ok_or("an entry under `hooks` is not a list; left as it is")?;
        // Codex caps these two at 3 seconds; a report takes milliseconds.
        let timeout = if matches!(*event, "SessionEnd" | "Interrupt") { 2 } else { 5 };
        groups.push(json!({ "hooks": [{ "type": "command", "command": agent.command(), "timeout": timeout }] }));
    }
    Ok(())
}

/// Replaces the file in one step, keeping its permissions and, when it is a
/// symlink into someone's dotfiles, the link.
fn write(path: &Path, settings: &Map<String, Value>) -> Result<Option<PathBuf>, ClientError> {
    let real = path.canonicalize().unwrap_or_else(|_| path.to_path_buf());
    if let Some(dir) = real.parent() {
        std::fs::create_dir_all(dir).map_err(|e| failed(dir, e))?;
    }
    let mut backup = None;
    let permissions = std::fs::metadata(&real).ok().map(|m| m.permissions());
    if permissions.is_some() {
        let copy = real.with_extension("json.before-paddock");
        std::fs::copy(&real, &copy).map_err(|e| failed(&copy, e))?;
        backup = Some(copy);
    }
    let text = serde_json::to_string_pretty(settings).map_err(|e| failed(path, e))? + "\n";
    let temporary = real.with_extension(format!("json.{}.tmp", std::process::id()));
    std::fs::write(&temporary, text).map_err(|e| failed(&temporary, e))?;
    if let Some(permissions) = permissions {
        let _ = std::fs::set_permissions(&temporary, permissions);
    }
    std::fs::rename(&temporary, &real).map_err(|e| failed(&real, e))?;
    Ok(backup)
}

fn installed(settings: &Map<String, Value>, agent: HookAgent) -> usize {
    let command = agent.command();
    agent
        .events()
        .iter()
        .filter(|event| {
            settings
                .get("hooks")
                .and_then(|h| h.get(**event))
                .and_then(Value::as_array)
                .into_iter()
                .flatten()
                .filter_map(|group| group["hooks"].as_array())
                .flatten()
                .any(|h| h["command"] == command.as_str())
        })
        .count()
}

pub fn run(ctx: &Ctx, command: IntegrationCmd) -> Outcome {
    match command {
        IntegrationCmd::Install { agent } => {
            let path = agent.file();
            let mut settings = read(&path)?;
            let already = installed(&settings, agent) == agent.events().len();
            let mut backup = None;
            if !already {
                add(&mut settings, agent).map_err(|why| failed(&path, why))?;
                backup = write(&path, &settings)?;
            }
            ctx.show(&json!({ "agent": agent.kind(), "file": path, "changed": !already, "backup": backup }), |_| {
                if already {
                    return format!("{} hooks are already in {}", agent.label(), path.display());
                }
                let mut text = format!("added {} hooks to {}", agent.label(), path.display());
                if let Some(backup) = &backup {
                    text += &format!("\nthe file as it was: {}", backup.display());
                }
                text += "\nrestart running agents to use them";
                if agent == HookAgent::Codex {
                    text += "\nCodex asks you to trust new hooks: open /hooks in it once";
                }
                text
            });
        }
        IntegrationCmd::Uninstall { agent } => {
            let path = agent.file();
            let mut settings = read(&path)?;
            let removed = strip(&mut settings);
            if removed > 0 {
                write(&path, &settings)?;
            }
            ctx.show(&json!({ "agent": agent.kind(), "file": path, "changed": removed > 0 }), |_| {
                if removed > 0 {
                    format!("removed {} hooks from {}", agent.label(), path.display())
                } else {
                    format!("no paddock hooks in {}", path.display())
                }
            });
        }
        IntegrationCmd::Status => {
            let rows: Vec<Value> = HookAgent::ALL
                .iter()
                .map(|agent| {
                    let path = agent.file();
                    let state = match read(&path).map(|s| installed(&s, *agent)) {
                        Ok(0) => "not installed",
                        Ok(n) if n == agent.events().len() => "installed",
                        Ok(_) => "incomplete, install again",
                        Err(_) => "unreadable",
                    };
                    json!({ "agent": agent.kind(), "file": path, "state": state })
                })
                .collect();
            ctx.show(&rows, |rows| {
                let line = |r: &Value| {
                    format!(
                        "{:<8}{:<27}{}",
                        r["agent"].as_str().unwrap_or(""),
                        r["state"].as_str().unwrap_or(""),
                        r["file"].as_str().unwrap_or("")
                    )
                };
                rows.iter().map(line).collect::<Vec<_>>().join("\n")
            });
        }
    }
    Ok(0)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn events_become_reports() {
        // Shapes as Claude Code 2.1.358 sent them.
        let ask = json!({"hook_event_name": "PermissionRequest", "permission_mode": "default", "tool_name": "Bash",
                         "tool_input": {"command": "touch a &&\n sleep 2", "description": "Create"}});
        assert_eq!(interpret(&ask), Report::Blocked(Some("Bash: touch a && sleep 2".into())));
        let mut auto = ask.clone();
        auto["permission_mode"] = json!("auto");
        assert_eq!(interpret(&auto), Report::Nothing, "auto mode answers by itself");
        assert_eq!(interpret(&json!({"hook_event_name": "Stop"})), Report::Done(None));
        assert_eq!(interpret(&json!({"hook_event_name": "Interrupt", "source": "user"})), Report::Clear);
        assert_eq!(interpret(&json!({"hook_event_name": "PreToolUse", "tool_name": "Read"})), Report::Working);
        let question = json!({"hook_event_name": "PreToolUse", "tool_name": "AskUserQuestion",
                              "tool_input": {"questions": [{"question": "Which one?"}]}});
        assert_eq!(interpret(&question), Report::Blocked(Some("Which one?".into())));
        let idle = json!({"hook_event_name": "Notification", "notification_type": "idle_prompt", "message": "waiting"});
        assert_eq!(interpret(&idle), Report::Nothing);
        assert_eq!(interpret(&json!({})), Report::Nothing);
        let words = json!({"tool_name": "shell", "tool_input": {"command": ["ls", "-l"]}});
        assert_eq!(describe_tool(&words).as_deref(), Some("shell: ls -l"));
    }

    #[test]
    fn install_and_uninstall_leave_the_rest_alone() {
        let original = json!({
            "zeta": 1,
            "hooks": {
                "Stop": [{ "hooks": [{ "type": "command", "command": "say done" }] }],
                "PreCompact": []
            },
            "alpha": { "b": 1, "a": 2 }
        });
        for agent in HookAgent::ALL {
            let mut settings = original.as_object().unwrap().clone();
            add(&mut settings, agent).unwrap();
            assert_eq!(installed(&settings, agent), agent.events().len());
            assert_eq!(settings["hooks"]["Stop"].as_array().unwrap().len(), 2, "theirs is still there");
            let once = settings.clone();
            add(&mut settings, agent).unwrap();
            assert_eq!(settings, once, "installing twice adds nothing");
            assert_eq!(strip(&mut settings), agent.events().len());
            assert_eq!(
                serde_json::to_string(&settings).unwrap(),
                serde_json::to_string(&original).unwrap(),
                "the same file again, key order included"
            );
        }
    }

    #[test]
    fn odd_settings_are_refused_not_overwritten() {
        let mut settings = json!({ "hooks": [] }).as_object().unwrap().clone();
        assert!(add(&mut settings, HookAgent::Claude).is_err());
    }
}
