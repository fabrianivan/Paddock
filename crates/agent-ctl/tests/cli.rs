//! Tests of the `agent-ctl` binary against a real daemon, including the
//! case the whole design is for: a program inside a pane using `agent-ctl`
//! to start, prompt and read a helper agent.

use std::path::{Path, PathBuf};
use std::process::{Command, Output};
use std::time::Duration;

const FAKE_AGENT: &str = concat!(env!("CARGO_MANIFEST_DIR"), "/../../tests/fixtures/fake_agent.py");
const SCHEMA_DIR: &str = concat!(env!("CARGO_MANIFEST_DIR"), "/../../schema");

struct Env {
    dir: PathBuf,
}

impl Env {
    fn new(name: &str) -> Env {
        let dir = std::env::temp_dir().join(format!("pdc-{}-{name}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(dir.join("config")).unwrap();
        std::fs::create_dir_all(dir.join("work")).unwrap();
        std::fs::write(
            dir.join("config/config.json"),
            r#"{"detection":{"poll_ms":50,"process_poll_ms":100,"activity_window_ms":600,"rest_debounce_ms":200,"prompt_grace_ms":1500,"input_echo_ms":200}}"#,
        )
        .unwrap();
        let agents = serde_json::json!({
            "kinds": { "fake": {
                "launch": ["python3", FAKE_AGENT],
                "detect": { "argv_patterns": ["fake_agent\\.py$"] },
                "screen": { "region_lines": 6, "rules": [
                    { "name": "permission", "state": "blocked", "lines": 3, "pattern": "Do you want to proceed\\?" },
                    { "name": "thinking", "state": "working", "lines": 1, "pattern": "esc to interrupt" },
                    { "name": "prompt", "state": "idle", "lines": 1, "pattern": "^fake>\\s*$" }
                ]},
                "activity": false
            }}
        });
        std::fs::write(dir.join("config/agents.json"), agents.to_string()).unwrap();
        ensure_daemon_binary();
        Env { dir }
    }

    fn command(&self) -> Command {
        let bin = Path::new(env!("CARGO_BIN_EXE_agent-ctl"));
        let mut command = Command::new(bin);
        command
            .env("PADDOCK_SOCKET", self.dir.join("s.sock"))
            .env("PADDOCK_CONFIG_DIR", self.dir.join("config"))
            .env("PADDOCK_STATE_DIR", self.dir.join("state"))
            .env("SHELL", "/bin/sh")
            .env("PS1", "$ ")
            .env("PATH", format!("{}:{}", bin.parent().unwrap().display(), std::env::var("PATH").unwrap_or_default()))
            .env_remove("ENV")
            .env_remove("PADDOCK_PANE_ID")
            .env_remove("PADDOCK_WORKSPACE_ID")
            .current_dir(self.dir.join("work"));
        command
    }

    fn run(&self, args: &[&str]) -> Output {
        self.command().args(args).output().expect("run agent-ctl")
    }

    /// Runs a command that must succeed and returns its trimmed stdout.
    fn ok(&self, args: &[&str]) -> String {
        let output = self.run(args);
        assert!(
            output.status.success(),
            "agent-ctl {args:?} failed ({:?}):\n{}{}",
            output.status.code(),
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
        String::from_utf8_lossy(&output.stdout).trim_end().to_string()
    }

    fn json(&self, args: &[&str]) -> serde_json::Value {
        let mut full = vec!["--json"];
        full.extend_from_slice(args);
        let text = self.ok(&full);
        serde_json::from_str(&text).unwrap_or_else(|e| panic!("not JSON ({e}): {text}"))
    }
}

impl Drop for Env {
    fn drop(&mut self) {
        let _ = self.run(&["server", "stop", "--force"]);
        if std::thread::panicking() {
            if let Ok(log) = std::fs::read_to_string(self.dir.join("state/core-server.log")) {
                eprintln!("--- daemon log ---\n{log}");
            }
        }
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

/// `agent-ctl` starts `core-server` from its own directory. When only this
/// package was built, build the daemon too.
fn ensure_daemon_binary() {
    let daemon = Path::new(env!("CARGO_BIN_EXE_agent-ctl")).with_file_name("core-server");
    if !daemon.exists() {
        let status = Command::new(env!("CARGO")).args(["build", "-p", "core-server"]).status().unwrap();
        assert!(status.success() && daemon.exists(), "could not build core-server for the CLI tests");
    }
}

#[test]
fn the_daemon_starts_on_demand_and_the_basics_work() {
    let env = Env::new("basics");
    let status = env.run(&["server", "status"]);
    assert_eq!(status.status.code(), Some(1), "not running yet");
    assert!(String::from_utf8_lossy(&status.stdout).contains("not running"));

    // The first real command starts the daemon in the background.
    let workspace = env.ok(&["workspace", "create", "--name", "demo"]);
    assert_eq!(workspace, "w1");
    assert!(env.ok(&["server", "status"]).contains("1 pane(s)"));
    let info = env.json(&["workspace", "get", "w1"]);
    assert_eq!(info["path"], env.dir.join("work").canonicalize().unwrap().to_string_lossy().as_ref());

    let pane = env.ok(&["pane", "split", "--direction", "down", "--pane", "p1", "--title", "tests"]);
    assert_eq!(pane, "p2");
    env.ok(&["pane", "run", "--pane", "p2", "echo result=$((6*7))"]);
    let line = env.ok(&["pane", "wait-output", "--pane", "p2", "--regex", "^result=\\d+$", "--timeout", "10000"]);
    assert_eq!(line, "result=42");
    assert!(env.ok(&["pane", "read", "--pane", "p2", "-n", "5"]).contains("result=42"));

    env.ok(&["tab", "create", "--workspace", "demo", "--name", "Servers", "--", "sleep", "30"]);
    let tree = env.ok(&["tree"]);
    for needle in ["◆ main (s1)", "▸ demo (w1)", "Servers (t2)", "p2    tests"] {
        assert!(tree.contains(needle), "`{needle}` missing from:\n{tree}");
    }
    let tabs = env.json(&["tab", "list"]);
    assert_eq!(tabs["tabs"].as_array().unwrap().len(), 2);

    // Errors: message on stderr, exit code 1; with --json a JSON error.
    let missing = env.run(&["pane", "get", "p99"]);
    assert_eq!(missing.status.code(), Some(1));
    assert!(String::from_utf8_lossy(&missing.stderr).contains("pane not found: p99"));
    let missing = env.run(&["--json", "pane", "get", "p99"]);
    let error: serde_json::Value = serde_json::from_slice(&missing.stderr).unwrap();
    assert_eq!(error["error"]["data"]["kind"], "not_found");

    // A wait that times out exits with 124.
    let timed_out = env.run(&["agent", "wait", "p1", "--until", "blocked", "--timeout", "200"]);
    assert_eq!(timed_out.status.code(), Some(124));

    // Stopping needs --force while panes run.
    assert_eq!(env.run(&["server", "stop"]).status.code(), Some(1));
    env.ok(&["server", "stop", "--force"]);
    assert_eq!(env.run(&["server", "status"]).status.code(), Some(1));
}

#[test]
fn workspaces_come_back_at_the_next_start_unless_forgotten() {
    let env = Env::new("restart");
    env.ok(&["workspace", "create", "--name", "keep"]);
    env.ok(&["tab", "create", "--workspace", "keep", "--name", "Servers"]);
    env.ok(&["pane", "split", "--pane", "p1", "--direction", "right", "--title", "tests"]);
    env.ok(&["server", "stop", "--force"]);
    assert_eq!(env.run(&["server", "status"]).status.code(), Some(1));

    // Any command starts the daemon again, and the arrangement with it.
    let tree = env.ok(&["tree"]);
    for needle in ["▸ keep (w1)", "main (t1)", "Servers (t2)", "tests"] {
        assert!(tree.contains(needle), "`{needle}` missing from:\n{tree}");
    }
    assert_eq!(tree.matches("○ idle").count(), 3, "three fresh shells:\n{tree}");

    // --forget gives a clean slate.
    env.ok(&["server", "stop", "--force", "--forget"]);
    let tree = env.ok(&["tree"]);
    assert!(tree.contains("no workspaces"), "{tree}");
    env.ok(&["server", "stop"]);
}

#[test]
fn a_program_in_a_pane_orchestrates_a_helper_agent() {
    let env = Env::new("orchestrate");
    env.ok(&["workspace", "create", "--name", "proj"]);
    // What an implementation agent would run. No socket, no pane ids from
    // outside: everything comes from the pane's own environment.
    let script = r#"set -e
pane=$(agent-ctl pane split --direction right)
test "$(agent-ctl pane current)" = "$PADDOCK_PANE_ID"
agent-ctl agent start reviewer --kind fake --pane "$pane" > started.txt
agent-ctl pane wait-output --pane "$pane" --regex 'fake agent ready' --include-existing --timeout 15000 > /dev/null
agent-ctl agent prompt reviewer "work 1 review the diff" --wait --timeout 20000 > first.txt
agent-ctl agent read reviewer --lines 3 > review.txt
agent-ctl agent prompt reviewer "ask merge it" --wait --timeout 20000 > second.txt
agent-ctl agent send-keys reviewer y Enter
agent-ctl agent wait reviewer --until done --timeout 20000 > third.txt
agent-ctl agent read reviewer --lines 2 > final.txt
echo ORCHESTRATION-COMPLETE
"#;
    std::fs::write(env.dir.join("work/orchestrate.sh"), script).unwrap();
    env.ok(&["pane", "run", "--pane", "p1", "sh orchestrate.sh || echo ORCHESTRATION-FAILED"]);
    let outcome = env.ok(&[
        "pane",
        "wait-output",
        "--pane",
        "p1",
        "--regex",
        "^ORCHESTRATION-(COMPLETE|FAILED)$",
        "--timeout",
        "60000",
    ]);
    let read = |name: &str| std::fs::read_to_string(env.dir.join("work").join(name)).unwrap_or_default();
    assert_eq!(
        outcome,
        "ORCHESTRATION-COMPLETE",
        "pane output:\n{}",
        env.ok(&["pane", "read", "--pane", "p1", "-n", "40"])
    );

    assert_eq!(read("started.txt").trim(), "reviewer p2");
    assert_eq!(read("first.txt").trim(), "done");
    assert!(read("review.txt").contains("Result: review the diff"), "{}", read("review.txt"));
    assert_eq!(read("second.txt").trim(), "blocked");
    assert!(matches!(read("third.txt").trim(), "done" | "idle"));
    assert!(read("final.txt").contains("Result: approved, did merge it"), "{}", read("final.txt"));

    // The helper was split off the orchestrator's own pane, in the same tab.
    let agent = env.json(&["agent", "get", "reviewer"]);
    let (p1, p2) = (env.json(&["pane", "get", "p1"]), env.json(&["pane", "get", "p2"]));
    assert_eq!(agent["pane"], "p2");
    assert_eq!(p1["tab"], p2["tab"]);
    assert!(env.ok(&["agent", "explain", "reviewer"]).contains("agent: fake `reviewer`"));
}

#[test]
fn status_commands_cover_both_forms_of_the_protocol() {
    let env = Env::new("status");
    // `emit` only prints the escape sequence; it needs no daemon.
    let emitted = env.run(&["status", "emit", "blocked", "--agent", "mybot", "--message", "ok; go?"]);
    assert_eq!(emitted.stdout, b"\x1b]7501;blocked;agent=mybot;message=ok%3B go?\x07");
    assert_eq!(env.run(&["server", "status"]).status.code(), Some(1), "emit did not start a daemon");

    // A hook that reports from outside a pane does nothing, and succeeds.
    let outside = env.run(&["status", "set", "working"]);
    assert_eq!(outside.status.code(), Some(0));
    assert!(outside.stdout.is_empty() && outside.stderr.is_empty());
    assert_eq!(env.run(&["status", "clear"]).status.code(), Some(0));
    assert_eq!(env.run(&["server", "status"]).status.code(), Some(1), "a report did not start a daemon");
    // Naming a pane is a real request, so then a missing daemon is an error.
    assert_eq!(env.run(&["status", "set", "working", "--pane", "p1"]).status.code(), Some(1));

    // Inside a pane the same command reports for that pane. A hook runs as
    // a child of the agent; here a script stands in for the agent.
    env.ok(&["workspace", "create", "--name", "hooks"]);
    let report_of = |env: &Env| {
        let deadline = std::time::Instant::now() + Duration::from_secs(10);
        loop {
            let state = env.json(&["pane", "get", "p1"])["state"].clone();
            if state["source"] == "report" || std::time::Instant::now() >= deadline {
                return state;
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    };
    env.ok(&["pane", "run", "--pane", "p1", "sh -c 'agent-ctl status set working --message from-a-hook; sleep 3'"]);
    let state = report_of(&env);
    assert_eq!((state["state"].as_str(), state["message"].as_str()), (Some("working"), Some("from-a-hook")), "{state}");
    // When the program that reported is gone, so is its report.
    let rested = env.run(&["agent", "wait", "p1", "--until", "done", "--until", "idle", "--timeout", "15000"]);
    assert_eq!(rested.status.code(), Some(0));
    assert_ne!(env.json(&["pane", "get", "p1"])["state"]["source"], "report");

    // Typed at the prompt, the command is itself the foreground program for
    // a moment. Its report must not vanish with it: it stays with the shell.
    env.ok(&["pane", "run", "--pane", "p1", "agent-ctl status set blocked --message typed-by-hand"]);
    let state = report_of(&env);
    assert_eq!(
        (state["state"].as_str(), state["message"].as_str()),
        (Some("blocked"), Some("typed-by-hand")),
        "{state}"
    );
    std::thread::sleep(Duration::from_millis(700));
    assert_eq!(
        env.json(&["pane", "get", "p1"])["state"]["message"],
        "typed-by-hand",
        "still there after the command exited"
    );
    env.ok(&["status", "clear", "--pane", "p1"]);

    assert_eq!(env.ok(&["status", "set", "blocked", "--pane", "p1", "--message", "approve the plan"]), "blocked");
    let pane = env.json(&["pane", "get", "p1"]);
    assert_eq!(pane["state"]["source"], "report");
    assert_eq!(pane["state"]["message"], "approve the plan");
    assert!(env.ok(&["tree"]).contains("▲ blocked  approve the plan"));
    assert_eq!(env.ok(&["status", "get", "--pane", "p1"]), "blocked");
    assert_ne!(env.ok(&["status", "clear", "--pane", "p1"]), "blocked");

    // From inside the pane the escape sequence does the same, with no socket call.
    env.ok(&["pane", "run", "--pane", "p1", "agent-ctl status emit working; sleep 5"]);
    let reached = env.run(&["agent", "wait", "p1", "--until", "working", "--timeout", "10000"]);
    assert_eq!(reached.status.code(), Some(0));
    assert_eq!(env.json(&["pane", "get", "p1"])["state"]["source"], "osc");
}

#[test]
fn config_commands_write_check_and_show_the_plain_text_config() {
    let env = Env::new("config");
    let dir = env.dir.join("config");
    assert_eq!(env.ok(&["config", "path"]), dir.to_string_lossy());
    let written = env.ok(&["config", "init"]);
    for file in [
        "AGENTS.md",
        "keybindings.json",
        "theme.json",
        "schema/config.schema.json",
        "layouts/agents.json",
        "mods/example.json",
    ] {
        assert!(written.contains(file), "config init should write {file}:\n{written}");
        assert!(dir.join(file).exists());
    }
    assert!(env.ok(&["config", "init"]).contains("up to date"));
    assert!(env.ok(&["config", "check"]).starts_with("ok"));
    assert_eq!(env.run(&["server", "status"]).status.code(), Some(1), "none of this needs the daemon");

    let keys: serde_json::Value = serde_json::from_str(&env.ok(&["config", "show", "keybindings"])).unwrap();
    assert_eq!(keys["prefix"], "ctrl+b");
    assert_eq!(keys["bindings"]["prefix v"], "pane.split_right");

    // An agent edits a file badly: check says exactly what is wrong.
    std::fs::write(
        dir.join("keybindings.json"),
        r#"{"prefix":"ctrl+a","bindings":{"prefix v":"pane.split_sideways"}}"#,
    )
    .unwrap();
    let check = env.run(&["config", "check"]);
    assert_eq!(check.status.code(), Some(1));
    assert!(String::from_utf8_lossy(&check.stdout).contains("unknown action `pane.split_sideways`"));
    // Fixed: check passes and a running daemon picks it up.
    std::fs::write(dir.join("keybindings.json"), r#"{"prefix":"ctrl+a","bindings":{"alt+v":"pane.split_right"}}"#)
        .unwrap();
    assert!(env.ok(&["config", "check"]).starts_with("ok"));
    env.ok(&["server", "start"]);
    assert_eq!(env.ok(&["config", "reload"]), "reloaded");
    let keys: serde_json::Value = serde_json::from_str(&env.ok(&["config", "show", "keybindings"])).unwrap();
    assert_eq!(
        (keys["prefix"].as_str(), keys["bindings"]["alt+v"].as_str()),
        (Some("ctrl+a"), Some("pane.split_right"))
    );
    assert_eq!(keys["bindings"]["prefix -"], "pane.split_down", "built-in bindings remain");
}

#[test]
fn the_checked_in_schema_matches_the_code() {
    let env = Env::new("schema");
    let generated = env.ok(&["api", "schema"]);
    let doc: serde_json::Value = serde_json::from_str(&generated).unwrap();
    assert_eq!(doc["openrpc"], "1.3.2");
    let methods: Vec<&str> = doc["methods"].as_array().unwrap().iter().map(|m| m["name"].as_str().unwrap()).collect();
    for name in
        ["pane.split", "agent.start", "agent.prompt", "agent.read", "agent.wait", "worktree.create", "events.subscribe"]
    {
        assert!(methods.contains(&name), "{name} missing");
    }
    assert_eq!(env.ok(&["api", "methods"]).lines().count(), methods.len());

    let hint = "run: cargo run -p agent-ctl -- api schema > schema/openrpc.json && cargo run -p agent-ctl -- api schema --markdown > schema/API.md";
    let on_disk = std::fs::read_to_string(Path::new(SCHEMA_DIR).join("openrpc.json")).unwrap_or_default();
    assert!(on_disk.trim_end() == generated, "schema/openrpc.json is stale; {hint}");
    let markdown = std::fs::read_to_string(Path::new(SCHEMA_DIR).join("API.md")).unwrap_or_default();
    assert!(markdown.trim_end() == env.ok(&["api", "schema", "--markdown"]), "schema/API.md is stale; {hint}");

    // `api call` reaches any method by name.
    let pong: serde_json::Value = serde_json::from_str(&env.ok(&["api", "call", "server.ping"])).unwrap();
    assert_eq!(pong["pong"], true);
}

#[test]
fn installed_hooks_report_for_the_agent_that_runs_them() {
    let env = Env::new("hooks");
    let home = env.dir.join("claude");
    std::fs::create_dir_all(&home).unwrap();
    let file = home.join("settings.json");
    let theirs = "{\n  \"theme\": \"dark\",\n  \"env\": {\n    \"B\": \"1\",\n    \"A\": \"2\"\n  }\n}\n";
    std::fs::write(&file, theirs).unwrap();
    let integration = |args: &[&str]| {
        let output =
            env.command().env("CLAUDE_CONFIG_DIR", &home).env("CODEX_HOME", &home).args(args).output().unwrap();
        (output.status.success(), String::from_utf8_lossy(&output.stdout).to_string())
    };
    assert!(integration(&["integration", "install", "claude"]).1.contains("added Claude Code hooks"));
    assert!(integration(&["integration", "install", "claude"]).1.contains("already"));
    let status = integration(&["integration", "status"]).1;
    assert!(status.contains("claude  installed") && status.contains("codex   not installed"), "{status}");
    let settings: serde_json::Value = serde_json::from_str(&std::fs::read_to_string(&file).unwrap()).unwrap();
    let command = settings["hooks"]["PermissionRequest"][0]["hooks"][0]["command"].as_str().unwrap().to_string();

    // Run the installed command the way an agent does: from a program that
    // holds the pane's foreground.
    env.ok(&["workspace", "create", "--name", "demo"]);
    let hook = |event: &str| {
        let event = event.replace('"', "\\\"");
        std::fs::write(
            env.dir.join("work/agent.sh"),
            format!("printf '%s' \"{event}\" | sh -c '{command}' > out.txt; echo hook-ran; sleep 30\n"),
        )
        .unwrap();
        env.ok(&["pane", "send-keys", "--pane", "p1", "C-c"]);
        env.ok(&["pane", "run", "--pane", "p1", "sh agent.sh"]);
        env.ok(&["pane", "wait-output", "--pane", "p1", "--regex", "^hook-ran$", "--timeout", "10000"]);
        assert_eq!(std::fs::read_to_string(env.dir.join("work/out.txt")).unwrap(), "", "a hook prints nothing");
        env.json(&["pane", "get", "p1"])
    };
    let pane = hook(
        r#"{"hook_event_name":"PermissionRequest","permission_mode":"default","tool_name":"Bash","tool_input":{"command":"npm test"}}"#,
    );
    assert_eq!((&pane["state"]["state"], &pane["state"]["message"]), (&"blocked".into(), &"Bash: npm test".into()));
    assert_eq!(pane["agent"]["kind"], "claude");
    let pane = hook(r#"{"hook_event_name":"Stop"}"#);
    assert_eq!(pane["state"]["state"], "done");

    // Outside paddock the same command does nothing at all.
    let outside = Command::new("sh").arg("-c").arg(&command).env_remove("PADDOCK_CTL").output().unwrap();
    assert!(outside.status.success() && outside.stdout.is_empty() && outside.stderr.is_empty());

    assert!(integration(&["integration", "uninstall", "claude"]).1.contains("removed"));
    assert_eq!(std::fs::read_to_string(&file).unwrap(), theirs, "the file is as it was");

    // A file that cannot be understood is not touched.
    std::fs::write(&file, "{ // mine\n}").unwrap();
    assert!(!integration(&["integration", "install", "claude"]).0);
    assert_eq!(std::fs::read_to_string(&file).unwrap(), "{ // mine\n}");
}
