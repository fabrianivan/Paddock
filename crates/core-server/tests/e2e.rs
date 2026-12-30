//! End-to-end tests: a real `core-server` process, real PTYs, real shells,
//! driven over the socket like any client would.

use base64::Engine as _;
use paddock_client::{Client, ClientError};
use paddock_proto::*;
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

const FAKE_AGENT: &str = concat!(env!("CARGO_MANIFEST_DIR"), "/../../tests/fixtures/fake_agent.py");

struct Daemon {
    child: Child,
    dir: PathBuf,
    socket: String,
}

impl Daemon {
    fn start(name: &str) -> Daemon {
        Daemon::launch(Daemon::fresh_dir(name))
    }

    /// A fresh set of directories with the test configuration in them.
    fn fresh_dir(name: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("pdt-{}-{name}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(dir.join("config/mods")).unwrap();
        std::fs::create_dir_all(dir.join("work")).unwrap();
        // Fast detection so the tests do not have to wait long.
        std::fs::write(
            dir.join("config/config.json"),
            r#"{"detection":{"poll_ms":50,"process_poll_ms":100,"activity_window_ms":600,"rest_debounce_ms":200,"prompt_grace_ms":1500,"input_echo_ms":200}}"#,
        )
        .unwrap();
        let agents = serde_json::json!({
            "kinds": { "fake": {
                "label": "Fake agent",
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
        dir
    }

    /// Starts a daemon on directories that already exist.
    fn launch(dir: PathBuf) -> Daemon {
        let socket = dir.join("s.sock").to_string_lossy().into_owned();
        let log = std::fs::File::create(dir.join("daemon.log")).unwrap();
        let bin_dir = Path::new(env!("CARGO_BIN_EXE_core-server")).parent().unwrap().to_path_buf();
        let path = format!("{}:{}", bin_dir.display(), std::env::var("PATH").unwrap_or_default());
        let child = Command::new(env!("CARGO_BIN_EXE_core-server"))
            .arg("--socket")
            .arg(&socket)
            .env("PADDOCK_CONFIG_DIR", dir.join("config"))
            .env("PADDOCK_STATE_DIR", dir.join("state"))
            .env("SHELL", "/bin/sh")
            .env("PS1", "$ ")
            .env("PATH", path)
            .env_remove("ENV")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(log)
            .spawn()
            .expect("start core-server");
        let daemon = Daemon { child, dir, socket };
        wait_until("the daemon to answer", 10_000, || Client::connect(&daemon.socket).is_ok());
        daemon
    }

    /// Stops the daemon the way `agent-ctl server stop --force` does and
    /// hands back its directories, so a new daemon can start on them.
    fn stop_keeping_dir(mut self, forget: bool) -> PathBuf {
        self.client().call::<ServerShutdown>(&ShutdownParams { force: true, forget }).unwrap();
        assert!(self.child.wait().unwrap().success());
        std::mem::take(&mut self.dir)
    }

    fn client(&self) -> Client {
        Client::connect(&self.socket).expect("connect")
    }

    fn work_dir(&self) -> String {
        self.dir.join("work").to_string_lossy().into_owned()
    }

    /// A workspace with one tab and one shell pane. Returns the pane id.
    fn workspace(&self, name: &str) -> (WorkspaceInfo, String) {
        let w = self
            .client()
            .call::<WorkspaceCreate>(&WorkspaceCreateParams {
                name: Some(name.into()),
                path: Some(self.work_dir()),
                ..Default::default()
            })
            .unwrap();
        let pane = w.tabs[0].panes[0].id.clone();
        self.wait_prompt(&pane);
        (w, pane)
    }

    /// Waits until the shell in `pane` has printed its prompt. Text typed
    /// earlier is echoed before the prompt, and the first line of output then
    /// lands behind the prompt, which upsets tests that compare whole lines.
    fn wait_prompt(&self, pane: &str) {
        wait_until(&format!("a shell prompt in {pane}"), 10_000, || {
            self.read(pane, ReadSource::Visible).trim_end().ends_with('$')
        });
    }

    fn pane(&self, id: &str) -> PaneInfo {
        self.client().call::<PaneGet>(&PaneRef { pane: Some(id.into()) }).unwrap()
    }

    fn state(&self, id: &str) -> AgentState {
        self.pane(id).state.state
    }

    fn run(&self, pane: &str, command: &str) {
        self.client().call::<PaneRun>(&PaneRunParams { pane: Some(pane.into()), command: command.into() }).unwrap();
    }

    fn read(&self, pane: &str, source: ReadSource) -> String {
        self.client()
            .call::<PaneRead>(&PaneReadParams { pane: Some(pane.into()), lines: Some(500), source })
            .unwrap()
            .text
    }

    fn wait_state(&self, pane: &str, state: AgentState) {
        wait_until(&format!("{pane} to be {state}"), 10_000, || self.state(pane) == state);
    }

    fn wait_text(&self, pane: &str, needle: &str) {
        wait_until(&format!("`{needle}` in {pane}"), 10_000, || {
            self.read(pane, ReadSource::RecentUnwrapped).contains(needle)
        });
    }

    fn start_fake(&self, pane: &str, name: &str, extra: &str) {
        self.client()
            .call::<AgentStart>(&AgentStartParams {
                name: name.into(),
                kind: "fake".into(),
                pane: Some(pane.into()),
                from_pane: None,
                split: None,
                args: extra.split_whitespace().map(str::to_string).collect(),
                command: None,
                cwd: None,
            })
            .unwrap();
        self.wait_text(pane, "fake agent ready");
        wait_until("the fake agent to be recognised", 10_000, || {
            self.pane(pane).agent.is_some_and(|a| a.running && a.kind == "fake")
        });
    }
}

impl Drop for Daemon {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
        if std::thread::panicking() {
            if let Ok(log) = std::fs::read_to_string(self.dir.join("daemon.log")) {
                eprintln!("--- daemon log ---\n{log}");
            }
        }
        if !self.dir.as_os_str().is_empty() {
            let _ = std::fs::remove_dir_all(&self.dir);
        }
    }
}

fn wait_until(what: &str, timeout_ms: u64, mut condition: impl FnMut() -> bool) {
    let deadline = Instant::now() + Duration::from_millis(timeout_ms);
    while Instant::now() < deadline {
        if condition() {
            return;
        }
        std::thread::sleep(Duration::from_millis(25));
    }
    panic!("timed out waiting for {what}");
}

fn rpc_kind(result: Result<impl Sized, ClientError>) -> ErrorKind {
    match result {
        Err(ClientError::Rpc(e)) => e.kind().expect("known error code"),
        Err(other) => panic!("expected an RPC error, got {other}"),
        Ok(_) => panic!("expected an error"),
    }
}

/// Whether a process with this id exists. `kill -0` asks without sending a
/// signal, and works the same on Linux and macOS.
fn process_alive(pid: u32) -> bool {
    Command::new("kill")
        .args(["-0", &pid.to_string()])
        .stderr(Stdio::null())
        .status()
        .is_ok_and(|status| status.success())
}

fn split(daemon: &Daemon, pane: &str, direction: Direction, command: Option<Vec<&str>>) -> PaneInfo {
    daemon
        .client()
        .call::<PaneSplit>(&PaneSplitParams {
            pane: Some(pane.into()),
            direction,
            ratio: None,
            command: command.map(|c| c.into_iter().map(str::to_string).collect()),
            cwd: None,
            env: BTreeMap::new(),
            title: None,
            focus: false,
        })
        .unwrap()
}

// ---------------------------------------------------------------------------
// Step 2: the daemon owns the processes
// ---------------------------------------------------------------------------

#[test]
fn processes_survive_the_client_and_can_be_reattached() {
    let daemon = Daemon::start("reattach");
    let (_, pane) = daemon.workspace("demo");
    daemon.run(&pane, "i=0; while true; do i=$((i+1)); echo tick-$i; sleep 0.1; done");

    let last_tick = |text: &str| -> u32 {
        text.split("tick-")
            .skip(1)
            .filter_map(|rest| rest.chars().take_while(char::is_ascii_digit).collect::<String>().parse().ok())
            .max()
            .unwrap_or(0)
    };

    // A UI attaches: it subscribes to output, then asks for a snapshot.
    let (_, mut events) =
        daemon.client().subscribe(SubscribeParams { topics: vec![Topic::Output], panes: None, ui: true }).unwrap();
    let mut seen = String::new();
    while !seen.contains("tick-3") {
        if let Some(Event::PaneOutput { data, .. }) = events.next_event().unwrap() {
            seen.push_str(&String::from_utf8_lossy(&base64::engine::general_purpose::STANDARD.decode(data).unwrap()));
        }
    }
    let pid = daemon.pane(&pane).pid.expect("the pane has a process");
    assert_eq!(daemon.client().call::<ServerInfoMethod>(&Empty {}).unwrap().ui_clients, 1);

    // The UI goes away. Nothing is connected to the daemon any more.
    drop(events);
    wait_until("the daemon to notice the UI left", 5_000, || {
        daemon.client().call::<ServerInfoMethod>(&Empty {}).unwrap().ui_clients == 0
    });
    std::thread::sleep(Duration::from_millis(600));
    assert!(process_alive(pid), "the shell must outlive the client");

    // Reattach: the snapshot shows what happened while nobody was watching,
    // and live output continues from where the snapshot ends.
    let (_, mut events) = daemon
        .client()
        .subscribe(SubscribeParams { topics: vec![Topic::Output], panes: Some(vec![pane.clone()]), ui: true })
        .unwrap();
    let snapshot = daemon
        .client()
        .call::<PaneSnapshotMethod>(&PaneSnapshotParams { pane: pane.clone(), scrollback: None })
        .unwrap();
    let painted = String::from_utf8_lossy(&base64::engine::general_purpose::STANDARD.decode(&snapshot.data).unwrap())
        .into_owned();
    let at_reattach = last_tick(&painted);
    let at_detach = last_tick(&seen);
    assert!(at_reattach >= at_detach + 2, "the loop ran on while detached (tick-{at_detach} to tick-{at_reattach})");
    let mut live = String::new();
    let mut first_seq = None;
    while last_tick(&live) < at_reattach + 2 {
        if let Some(Event::PaneOutput { seq, data, .. }) = events.next_event().unwrap() {
            if seq <= snapshot.seq {
                continue;
            }
            first_seq.get_or_insert(seq);
            live.push_str(&String::from_utf8_lossy(&base64::engine::general_purpose::STANDARD.decode(data).unwrap()));
        }
    }
    assert_eq!(first_seq, Some(snapshot.seq + 1), "no output is lost between snapshot and stream");
}

#[test]
fn a_second_daemon_on_the_same_socket_refuses_to_start() {
    let daemon = Daemon::start("single");
    let status = Command::new(env!("CARGO_BIN_EXE_core-server"))
        .arg("--socket")
        .arg(&daemon.socket)
        .env("PADDOCK_CONFIG_DIR", daemon.dir.join("config"))
        .env("PADDOCK_STATE_DIR", daemon.dir.join("state"))
        .stderr(Stdio::null())
        .status()
        .unwrap();
    assert_eq!(status.code(), Some(2));
    // The first one is unharmed.
    assert!(daemon.client().call::<Ping>(&Empty {}).unwrap().pong);
}

#[test]
fn shutdown_needs_force_while_panes_run_and_then_ends_them() {
    let mut daemon = Daemon::start("shutdown");
    let (_, pane) = daemon.workspace("demo");
    let pid = daemon.pane(&pane).pid.unwrap();
    assert_eq!(
        rpc_kind(daemon.client().call::<ServerShutdown>(&ShutdownParams { force: false, forget: false })),
        ErrorKind::InvalidState
    );
    daemon.client().call::<ServerShutdown>(&ShutdownParams { force: true, forget: false }).unwrap();
    let status = daemon.child.wait().unwrap();
    assert!(status.success());
    assert!(!Path::new(&daemon.socket).exists(), "the socket file is removed");
    wait_until("the pane's shell to end", 5_000, || !process_alive(pid));
}

#[test]
fn workspaces_come_back_after_the_daemon_restarts() {
    let daemon = Daemon::start("restore");
    let work = daemon.work_dir();
    std::fs::create_dir_all(Path::new(&work).join("deep/er")).unwrap();
    std::fs::create_dir_all(Path::new(&work).join("other")).unwrap();
    let mut c = daemon.client();

    // A workspace with two tabs: a split with a moved shell and a named
    // agent, and a tab running a command. And a second session.
    let (w, p1) = daemon.workspace("demo");
    // The marker file tells the test when the shell has arrived, without
    // looking at the process from outside.
    daemon.run(&p1, "cd deep/er && touch arrived");
    let p2 = split(&daemon, &p1, Direction::Right, None).id;
    c.call::<PaneRename>(&PaneRenameParams { pane: Some(p2.clone()), title: "tests".into() }).unwrap();
    daemon.wait_prompt(&p2);
    daemon.start_fake(&p2, "helper", "");
    c.call::<TabCreate>(&TabCreateParams {
        workspace: Some(w.id.clone()),
        name: Some("Servers".into()),
        command: Some(vec!["sleep".into(), "300".into()]),
        cwd: None,
        env: BTreeMap::new(),
        focus: true,
    })
    .unwrap();
    let side = c.call::<SessionCreate>(&SessionCreateParams { name: Some("side".into()) }).unwrap();
    c.call::<WorkspaceCreate>(&WorkspaceCreateParams {
        session: Some(side.id.clone()),
        name: Some("other".into()),
        path: Some(format!("{work}/other")),
        ..Default::default()
    })
    .unwrap();
    wait_until("the shell to arrive in deep/er", 10_000, || Path::new(&work).join("deep/er/arrived").exists());
    let old_pid = daemon.pane(&p1).pid.unwrap();
    drop(c);

    // The file appears by itself a moment after the changes...
    let file = daemon.dir.join("state/workspaces.json");
    wait_until("the arrangement to be saved", 10_000, || {
        std::fs::read_to_string(&file).is_ok_and(|t| t.contains("Servers") && t.contains("\"other\""))
    });

    // ...and a stop saves the latest state before the panes go.
    let dir = daemon.stop_keeping_dir(false);
    wait_until("the old shell to end", 5_000, || !process_alive(old_pid));
    let saved = std::fs::read_to_string(dir.join("state/workspaces.json")).unwrap();
    assert!(saved.contains("deep/er") && saved.contains("\"tests\""), "{saved}");

    // Start again: same sessions, workspaces, tabs, split and titles, with
    // fresh shells in the same directories. Nothing is run by itself.
    let daemon = Daemon::launch(dir);
    let mut c = daemon.client();
    let tree = c.call::<TreeGet>(&Empty {}).unwrap();
    assert_eq!(tree.sessions.iter().map(|s| s.name.as_str()).collect::<Vec<_>>(), vec!["main", "side"]);
    let demo = &tree.sessions[0].workspaces[0];
    // The daemon keeps the real path; a temp folder can sit behind a symlink (macOS).
    let real_work = Path::new(&work).canonicalize().unwrap();
    assert_eq!((demo.name.as_str(), Path::new(&demo.path)), ("demo", real_work.as_path()));
    assert_eq!(demo.tabs.iter().map(|t| t.name.as_str()).collect::<Vec<_>>(), vec!["main", "Servers"]);
    assert_eq!(demo.active_tab.as_deref(), Some(demo.tabs[1].id.as_str()), "the tab in front is in front again");
    let main = &demo.tabs[0];
    assert!(matches!(main.layout, Some(Layout::Split { direction: Direction::Right, .. })), "{:?}", main.layout);
    assert_eq!(main.panes.len(), 2);
    assert!(main.panes[0].cwd.ends_with("/work/deep/er"), "{}", main.panes[0].cwd);
    assert_eq!(main.panes[1].title, "tests");
    assert!(main.panes.iter().all(|p| p.alive && p.pid != Some(old_pid)));
    let servers = &demo.tabs[1].panes[0];
    assert_ne!(servers.command, vec!["sleep".to_string(), "300".to_string()], "commands are not rerun by default");
    assert!(c.call::<AgentList>(&AgentListParams::default()).unwrap().agents.is_empty(), "nor are agents");
    assert_eq!(tree.sessions[1].workspaces[0].name, "other");
    drop(c);

    // With both switches on, the command runs again and the agent is started
    // again under its name.
    let dir = daemon.stop_keeping_dir(false);
    let config = dir.join("config/config.json");
    let mut settings: serde_json::Value = serde_json::from_str(&std::fs::read_to_string(&config).unwrap()).unwrap();
    settings["restore"] = serde_json::json!({ "enabled": true, "agents": true, "commands": true });
    std::fs::write(&config, settings.to_string()).unwrap();
    // The stop above saved shells; put the command and the agent back into
    // the file the way the first run had them.
    let state = dir.join("state/workspaces.json");
    std::fs::write(&state, &saved).unwrap();
    let daemon = Daemon::launch(dir);
    let mut c = daemon.client();
    let tree = c.call::<TreeGet>(&Empty {}).unwrap();
    let demo = &tree.sessions[0].workspaces[0];
    assert_eq!(demo.tabs[1].panes[0].command, vec!["sleep".to_string(), "300".to_string()]);
    let helper_pane = demo.tabs[0].panes[1].id.clone();
    wait_until("the agent to be started again", 15_000, || {
        c.call::<AgentGet>(&AgentRef { agent: "helper".into() }).is_ok_and(|a| a.running && a.pane == helper_pane)
    });
    drop(c);

    // `forget` wipes the slate: the next start is empty.
    let dir = daemon.stop_keeping_dir(true);
    assert!(!dir.join("state/workspaces.json").exists());
    let daemon = Daemon::launch(dir);
    let tree = daemon.client().call::<TreeGet>(&Empty {}).unwrap();
    assert_eq!(tree.sessions.len(), 1);
    assert!(tree.sessions[0].workspaces.is_empty());
}

#[test]
fn a_workspace_whose_directory_is_gone_is_skipped_on_restart() {
    let daemon = Daemon::start("restoregone");
    let work = daemon.work_dir();
    std::fs::create_dir_all(Path::new(&work).join("temp")).unwrap();
    daemon.workspace("stays");
    daemon
        .client()
        .call::<WorkspaceCreate>(&WorkspaceCreateParams {
            name: Some("goes".into()),
            path: Some(format!("{work}/temp")),
            ..Default::default()
        })
        .unwrap();
    let dir = daemon.stop_keeping_dir(false);
    std::fs::remove_dir_all(dir.join("work/temp")).unwrap();
    // A damaged file must not stop the daemon either; here the file is fine
    // and one of its two workspaces has lost its directory.
    let daemon = Daemon::launch(dir);
    let tree = daemon.client().call::<TreeGet>(&Empty {}).unwrap();
    let names: Vec<&str> = tree.sessions[0].workspaces.iter().map(|w| w.name.as_str()).collect();
    assert_eq!(names, vec!["stays"]);

    let dir = daemon.stop_keeping_dir(false);
    std::fs::write(dir.join("state/workspaces.json"), "{ not json").unwrap();
    let daemon = Daemon::launch(dir);
    assert!(daemon.client().call::<TreeGet>(&Empty {}).unwrap().sessions[0].workspaces.is_empty());
}

// ---------------------------------------------------------------------------
// Hierarchy
// ---------------------------------------------------------------------------

#[test]
fn hierarchy_layout_and_rollups() {
    let daemon = Daemon::start("hierarchy");
    let mut c = daemon.client();

    let tree = c.call::<TreeGet>(&Empty {}).unwrap();
    assert_eq!(tree.sessions.len(), 1, "a default session exists");
    assert_eq!(tree.sessions[0].name, "main");

    let (w, p1) = daemon.workspace("proj");
    assert_eq!(w.session, tree.sessions[0].id);
    assert_eq!(w.tabs.len(), 1);
    let t1 = w.tabs[0].id.clone();

    // Split right, then split the new pane down.
    let p2 = split(&daemon, &p1, Direction::Right, None);
    let p3 = split(&daemon, &p2.id, Direction::Down, None);
    assert_eq!((p2.tab.as_str(), p3.workspace.as_str()), (t1.as_str(), w.id.as_str()));
    let tab = c.call::<TabGet>(&TabRef { tab: t1.clone() }).unwrap();
    let leaf = |id: &str| Box::new(Layout::Pane { pane: id.to_string() });
    assert_eq!(
        tab.layout,
        Some(Layout::Split {
            direction: Direction::Right,
            ratio: 0.5,
            first: leaf(&p1),
            second: Box::new(Layout::Split {
                direction: Direction::Down,
                ratio: 0.5,
                first: leaf(&p2.id),
                second: leaf(&p3.id),
            }),
        })
    );

    // Panes know where they are, through the environment too.
    daemon.run(
        &p3.id,
        "echo here=$PADDOCK_PANE_ID/$PADDOCK_TAB_ID/$PADDOCK_WORKSPACE_ID/$PADDOCK_SESSION_ID sock=$PADDOCK_SOCKET",
    );
    daemon.wait_text(&p3.id, &format!("here={}/{}/{}/{} sock={}", p3.id, t1, w.id, w.session, daemon.socket));

    // A second tab, addressed by "<workspace>/<name>".
    let t2 = c
        .call::<TabCreate>(&TabCreateParams {
            workspace: Some("proj".into()),
            name: Some("Servers".into()),
            command: Some(vec!["sleep".into(), "30".into()]),
            ..Default::default()
        })
        .unwrap();
    assert_eq!(c.call::<TabGet>(&TabRef { tab: "proj/Servers".into() }).unwrap().id, t2.id);
    // A pane started with a command counts as working while it runs.
    daemon.wait_state(&t2.panes[0].id, AgentState::Working);
    let ws = c.call::<WorkspaceGet>(&WorkspaceRef { workspace: w.id.clone() }).unwrap();
    assert_eq!(ws.rollup.total(), 4);
    assert_eq!(ws.rollup.working, 1);
    assert_eq!(ws.rollup.state, AgentState::Working);

    // Closing the middle pane gives its space back to its sibling.
    c.call::<PaneClose>(&PaneRef { pane: Some(p2.id.clone()) }).unwrap();
    let tab = c.call::<TabGet>(&TabRef { tab: t1.clone() }).unwrap();
    assert_eq!(
        tab.layout,
        Some(Layout::Split { direction: Direction::Right, ratio: 0.5, first: leaf(&p1), second: leaf(&p3.id) })
    );
    assert_eq!(rpc_kind(c.call::<PaneGet>(&PaneRef { pane: Some(p2.id) })), ErrorKind::NotFound);

    // Divider movement and renames.
    let tab = c
        .call::<PaneAdjust>(&PaneAdjustParams { pane: Some(p1.clone()), direction: Direction::Right, delta: 0.2 })
        .unwrap();
    assert!(matches!(tab.layout, Some(Layout::Split { ratio, .. }) if (ratio - 0.7).abs() < 1e-6));
    c.call::<TabRename>(&TabRenameParams { tab: t1.clone(), name: "Agents".into() }).unwrap();
    assert_eq!(
        rpc_kind(c.call::<TabRename>(&TabRenameParams { tab: t2.id.clone(), name: "Agents".into() })),
        ErrorKind::AlreadyExists
    );

    // Sessions are separate namespaces.
    let s2 = c.call::<SessionCreate>(&SessionCreateParams { name: Some("side".into()) }).unwrap();
    let w2 = c
        .call::<WorkspaceCreate>(&WorkspaceCreateParams {
            session: Some("side".into()),
            name: Some("proj".into()),
            path: Some(daemon.work_dir()),
            ..Default::default()
        })
        .unwrap();
    assert_eq!(w2.session, s2.id);
    assert_eq!(w2.name, "proj", "the same workspace name is fine in another session");
    assert_eq!(c.call::<SessionClose>(&SessionRef { session: "side".into() }).unwrap().closed_panes, 1);
    assert_eq!(c.call::<SessionList>(&Empty {}).unwrap().sessions.len(), 1);

    // Closing the last tabs removes the workspace.
    c.call::<TabClose>(&TabRef { tab: t2.id }).unwrap();
    c.call::<TabClose>(&TabRef { tab: t1 }).unwrap();
    assert!(c.call::<TreeGet>(&Empty {}).unwrap().sessions[0].workspaces.is_empty());
}

#[test]
fn a_shell_that_exits_closes_its_pane_but_a_command_pane_stays_readable() {
    let daemon = Daemon::start("exit");
    let (w, shell) = daemon.workspace("demo");
    let job = split(&daemon, &shell, Direction::Down, Some(vec!["sh", "-c", "echo job-output; exit 3"]));
    wait_until("the job to exit", 10_000, || !daemon.pane(&job.id).alive);
    let info = daemon.pane(&job.id);
    assert_eq!(info.exit_code, Some(3));
    assert_eq!(info.state.source, StateSource::Exited);
    assert!(daemon.read(&job.id, ReadSource::Recent).contains("job-output"));
    assert_eq!(
        rpc_kind(daemon.client().call::<PaneRun>(&PaneRunParams { pane: Some(job.id.clone()), command: "ls".into() })),
        ErrorKind::PaneDead
    );

    daemon.run(&shell, "exit");
    wait_until("the shell pane to be removed", 10_000, || {
        daemon.client().call::<PaneGet>(&PaneRef { pane: Some(shell.clone()) }).is_err()
    });
    let ws = daemon.client().call::<WorkspaceGet>(&WorkspaceRef { workspace: w.id }).unwrap();
    assert_eq!(ws.tabs[0].panes.len(), 1);
    assert_eq!(ws.tabs[0].layout, Some(Layout::Pane { pane: job.id }));
}

// ---------------------------------------------------------------------------
// Step 3: state detection
// ---------------------------------------------------------------------------

#[test]
fn a_shell_is_working_while_a_command_runs_then_done_then_idle_once_seen() {
    let daemon = Daemon::start("shellstate");
    let (_, pane) = daemon.workspace("demo");
    daemon.wait_state(&pane, AgentState::Idle);
    daemon.run(&pane, "sleep 1.2");
    daemon.wait_state(&pane, AgentState::Working);
    let info = daemon.pane(&pane);
    assert_eq!(info.state.source, StateSource::Process);
    assert_eq!(info.foreground.as_ref().map(|p| p.name.as_str()), Some("sleep"));
    daemon.wait_state(&pane, AgentState::Done);
    std::thread::sleep(Duration::from_millis(300));
    assert_eq!(daemon.state(&pane), AgentState::Done, "done stays until someone looks");
    daemon
        .client()
        .call::<FocusSet>(&FocusParams { session: None, workspace: None, tab: None, pane: Some(pane.clone()) })
        .unwrap();
    daemon.wait_state(&pane, AgentState::Idle);
}

#[test]
fn with_a_ui_watching_the_tab_finished_work_goes_straight_to_idle() {
    let daemon = Daemon::start("viewed");
    let (w, pane) = daemon.workspace("demo");
    let other = daemon
        .client()
        .call::<TabCreate>(&TabCreateParams {
            workspace: Some(w.id.clone()),
            name: Some("bg".into()),
            ..Default::default()
        })
        .unwrap();
    let background = other.panes[0].id.clone();
    let (_, mut events) =
        daemon.client().subscribe(SubscribeParams { topics: vec![Topic::State], panes: None, ui: true }).unwrap();
    daemon.run(&pane, "sleep 0.6");
    daemon.run(&background, "sleep 0.6");
    let mut finals: BTreeMap<String, AgentState> = BTreeMap::new();
    while finals.len() < 2 {
        if let Some(Event::PaneStateChanged { pane, old: AgentState::Working, new, .. }) = events.next_event().unwrap()
        {
            finals.insert(pane, new.state);
        }
    }
    assert_eq!(finals[&pane], AgentState::Idle, "the focused tab is being watched");
    assert_eq!(finals[&background], AgentState::Done, "the other tab is not");
    // Tab and workspace rollups carry the state that needs attention.
    let ws = daemon.client().call::<WorkspaceGet>(&WorkspaceRef { workspace: w.id }).unwrap();
    assert_eq!(ws.rollup.state, AgentState::Done);
    assert_eq!(ws.tabs.iter().find(|t| t.id == other.id).unwrap().rollup.state, AgentState::Done);
}

#[test]
fn the_osc_status_protocol_overrides_detection_until_the_program_exits() {
    let daemon = Daemon::start("osc");
    let (_, pane) = daemon.workspace("demo");
    let script = "import sys,time\n\
        def r(s):\n    sys.stdout.write('\\033]7501;'+s+'\\007'); sys.stdout.flush()\n\
        r('working;agent=mybot'); time.sleep(0.7)\n\
        r('blocked;message=deploy to prod%3B really?'); time.sleep(0.9)\n\
        r('done'); time.sleep(0.7)\n";
    std::fs::write(daemon.dir.join("work/osc.py"), script).unwrap();
    let (_, mut events) = daemon
        .client()
        .subscribe(SubscribeParams { topics: vec![Topic::State], panes: Some(vec![pane.clone()]), ui: false })
        .unwrap();
    daemon.run(&pane, "python3 osc.py");
    let mut states = Vec::new();
    let mut blocked_message = None;
    let mut kind_seen = None;
    while states.last() != Some(&AgentState::Done) {
        match events.next_event().unwrap() {
            Some(Event::PaneStateChanged { new, kind, .. }) => {
                if new.state == AgentState::Blocked {
                    assert_eq!(new.source, StateSource::Osc);
                    blocked_message = new.message.clone();
                    kind_seen = kind;
                }
                if states.last() != Some(&new.state) {
                    states.push(new.state);
                }
            }
            Some(_) => {}
            None => panic!("event stream ended"),
        }
    }
    assert_eq!(states, vec![AgentState::Working, AgentState::Blocked, AgentState::Done]);
    assert_eq!(blocked_message.as_deref(), Some("deploy to prod; really?"));
    assert_eq!(kind_seen.as_deref(), Some("mybot"), "the program named its own kind");
    // Once the program is gone its report no longer applies.
    wait_until("the report to be dropped", 10_000, || daemon.pane(&pane).state.source != StateSource::Osc);
    assert!(daemon.pane(&pane).state.state.at_rest());
}

#[test]
fn reports_over_the_socket_work_like_the_escape_sequence() {
    let daemon = Daemon::start("report");
    let (_, pane) = daemon.workspace("demo");
    let mut c = daemon.client();
    let report = |c: &mut Client, state, message: Option<&str>, ttl_ms| {
        c.call::<PaneReportState>(&PaneReportStateParams {
            pane: Some(pane.clone()),
            state,
            agent: None,
            message: message.map(str::to_string),
            ttl_ms,
            until_input: false,
            reporter_pid: None,
        })
        .unwrap()
    };
    let s = report(&mut c, AgentState::Blocked, Some("approve?"), None);
    assert_eq!((s.state, s.source, s.message.as_deref()), (AgentState::Blocked, StateSource::Report, Some("approve?")));
    assert_eq!(report(&mut c, AgentState::Working, None, None).state, AgentState::Working);
    assert_eq!(report(&mut c, AgentState::Done, None, None).state, AgentState::Done);
    assert_eq!(report(&mut c, AgentState::Idle, None, None).state, AgentState::Idle);
    // A report with a time limit expires by itself.
    assert_eq!(report(&mut c, AgentState::Working, None, Some(300)).state, AgentState::Working);
    wait_until("the ttl to pass", 5_000, || daemon.pane(&pane).state.source != StateSource::Report);
    // And one can be withdrawn.
    report(&mut c, AgentState::Blocked, None, None);
    let cleared = c.call::<PaneClearState>(&PaneClearStateParams { pane: Some(pane.clone()) }).unwrap();
    assert_ne!(cleared.state, AgentState::Blocked);
}

#[test]
fn screen_rules_read_an_agent_that_reports_nothing() {
    let daemon = Daemon::start("screen");
    let (_, pane) = daemon.workspace("demo");
    daemon.start_fake(&pane, "worker", "");
    let info = daemon.pane(&pane);
    let agent = info.agent.unwrap();
    assert_eq!(
        (agent.kind.as_str(), agent.name.as_deref(), agent.detected_by),
        ("fake", Some("worker"), DetectedBy::Started)
    );
    daemon.wait_state(&pane, AgentState::Idle);

    let mut c = daemon.client();
    c.call::<PaneSendText>(&PaneSendTextParams {
        pane: Some(pane.clone()),
        text: "work 1.5 x".into(),
        enter: true,
        paste: None,
    })
    .unwrap();
    daemon.wait_state(&pane, AgentState::Working);
    let s = daemon.pane(&pane).state;
    assert_eq!((s.source, s.rule.as_deref()), (StateSource::Screen, Some("thinking")));
    daemon.wait_state(&pane, AgentState::Done);

    c.call::<PaneSendText>(&PaneSendTextParams {
        pane: Some(pane.clone()),
        text: "ask wipe the disk".into(),
        enter: true,
        paste: None,
    })
    .unwrap();
    daemon.wait_state(&pane, AgentState::Blocked);
    let explain = c.call::<AgentExplainMethod>(&AgentRef { agent: "worker".into() }).unwrap();
    assert_eq!(explain.state.rule.as_deref(), Some("permission"));
    assert!(explain.region.iter().any(|l| l.contains("Do you want to proceed? (wipe the disk)")));
    assert!(explain.notes.iter().any(|n| n.contains("screen rule `permission`")));
    // The program behind macOS's python3 calls itself `Python`.
    assert!(explain.foreground.unwrap().name.to_lowercase().starts_with("python"));
}

#[test]
fn an_agent_is_recognised_from_its_process_without_being_declared() {
    let daemon = Daemon::start("process");
    let (_, pane) = daemon.workspace("demo");
    // Typed by hand, not started through agent.start.
    daemon.run(&pane, &format!("python3 {FAKE_AGENT}"));
    wait_until("process inspection to recognise it", 10_000, || daemon.pane(&pane).agent.is_some());
    let agent = daemon.pane(&pane).agent.unwrap();
    assert_eq!((agent.kind.as_str(), agent.detected_by, agent.running), ("fake", DetectedBy::Process, true));
    daemon.run(&pane, "quit");
    wait_until("the agent to be gone", 10_000, || daemon.pane(&pane).agent.is_none());

    // A wrapper can name the kind through the environment. Another process's
    // environment is only readable through `/proc`, so this is Linux only.
    if cfg!(target_os = "linux") {
        daemon.run(&pane, "PADDOCK_AGENT=codex sleep 2");
        wait_until("the env hint to be read", 10_000, || {
            daemon.pane(&pane).agent.is_some_and(|a| a.kind == "codex" && a.detected_by == DetectedBy::Env)
        });
    }
}

// ---------------------------------------------------------------------------
// Step 3: the orchestration calls
// ---------------------------------------------------------------------------

#[test]
fn prompt_with_wait_blocks_until_the_agent_stops_working() {
    let daemon = Daemon::start("prompt");
    let (_, pane) = daemon.workspace("demo");
    daemon.start_fake(&pane, "helper", "");
    let mut c = daemon.client();

    let started = Instant::now();
    let r = c
        .call::<AgentPrompt>(&AgentPromptParams {
            agent: "helper".into(),
            text: "work 1.2 write the summary".into(),
            wait: true,
            until: None,
            timeout_ms: Some(15_000),
            submit: true,
            force: false,
        })
        .unwrap();
    let wait = r.wait.expect("wait result");
    assert!(started.elapsed() >= Duration::from_millis(1100), "it really waited ({:?})", started.elapsed());
    assert!(!wait.timed_out && wait.observed_working);
    assert_eq!(wait.state.state, AgentState::Done);
    let text = c
        .call::<AgentRead>(&AgentReadParams {
            agent: "helper".into(),
            lines: Some(4),
            source: ReadSource::RecentUnwrapped,
        })
        .unwrap()
        .text;
    assert!(text.contains("Result: write the summary"), "{text}");

    // A prompt that makes the agent ask for permission ends the wait as blocked.
    let r = c
        .call::<AgentPrompt>(&AgentPromptParams {
            agent: "helper".into(),
            text: "ask run the migration".into(),
            wait: true,
            until: None,
            timeout_ms: Some(15_000),
            submit: true,
            force: false,
        })
        .unwrap();
    assert_eq!(r.wait.unwrap().state.state, AgentState::Blocked);

    // A blocked agent refuses a new prompt unless forced...
    let refused = c.call::<AgentPrompt>(&AgentPromptParams {
        agent: "helper".into(),
        text: "something else".into(),
        wait: false,
        until: None,
        timeout_ms: None,
        submit: true,
        force: false,
    });
    assert_eq!(rpc_kind(refused), ErrorKind::AgentBlocked);

    // ...and is answered with keys. Another client waits for the outcome.
    let socket = daemon.socket.clone();
    let waiter = std::thread::spawn(move || {
        Client::connect(&socket)
            .unwrap()
            .call::<AgentWait>(&AgentWaitParams {
                agent: "helper".into(),
                until: vec![AgentState::Done],
                timeout_ms: Some(15_000),
            })
            .unwrap()
    });
    std::thread::sleep(Duration::from_millis(200));
    c.call::<AgentSendKeys>(&AgentSendKeysParams { agent: "helper".into(), keys: vec!["1".into(), "Enter".into()] })
        .unwrap();
    let waited = waiter.join().unwrap();
    assert!(!waited.timed_out);
    assert!(waited.state.state.at_rest());
    daemon.wait_text(&pane, "Result: approved, did run the migration");

    // A wait that cannot be satisfied times out and says so.
    let timed = c
        .call::<AgentWait>(&AgentWaitParams {
            agent: "helper".into(),
            until: vec![AgentState::Blocked],
            timeout_ms: Some(300),
        })
        .unwrap();
    assert!(timed.timed_out);
}

#[test]
fn a_helper_that_reports_by_escape_sequence_is_followed_without_screen_rules() {
    let daemon = Daemon::start("oscagent");
    let (_, pane) = daemon.workspace("demo");
    daemon.start_fake(&pane, "quiet", "--report osc");
    let mut c = daemon.client();
    let r = c
        .call::<AgentPrompt>(&AgentPromptParams {
            agent: "quiet".into(),
            text: "ask ship it".into(),
            wait: true,
            until: None,
            timeout_ms: Some(15_000),
            submit: true,
            force: false,
        })
        .unwrap();
    let state = r.wait.unwrap().state;
    assert_eq!(
        (state.state, state.source, state.message.as_deref()),
        (AgentState::Blocked, StateSource::Osc, Some("ship it"))
    );
    c.call::<AgentSendKeys>(&AgentSendKeysParams { agent: "quiet".into(), keys: vec!["y".into(), "Enter".into()] })
        .unwrap();
    let done = c
        .call::<AgentWait>(&AgentWaitParams {
            agent: "quiet".into(),
            until: vec![AgentState::Done],
            timeout_ms: Some(15_000),
        })
        .unwrap();
    assert!(!done.timed_out);
    assert_eq!(done.state.source, StateSource::Osc);
}

#[test]
fn agent_start_rules() {
    let daemon = Daemon::start("startrules");
    let (_, pane) = daemon.workspace("demo");
    let mut c = daemon.client();
    let start = |c: &mut Client, name: &str, kind: &str, pane: Option<&str>, command: Option<&str>| {
        c.call::<AgentStart>(&AgentStartParams {
            name: name.into(),
            kind: kind.into(),
            pane: pane.map(str::to_string),
            from_pane: Some("p1".into()),
            split: Some(Direction::Down),
            args: vec![],
            command: command.map(str::to_string),
            cwd: None,
        })
    };
    assert_eq!(rpc_kind(start(&mut c, "Bad Name", "fake", Some(&pane), None)), ErrorKind::InvalidParams);
    assert_eq!(rpc_kind(start(&mut c, "x", "no-such-kind", Some(&pane), None)), ErrorKind::InvalidParams);

    // Without a pane, one is split off for the agent.
    let helper = start(&mut c, "helper", "fake", None, None).unwrap();
    assert_ne!(helper.pane, pane);
    assert_eq!(daemon.pane(&helper.pane).tab, daemon.pane(&pane).tab);
    daemon.wait_text(&helper.pane, "fake agent ready");

    // Names are unique, and a busy pane is refused.
    assert_eq!(rpc_kind(start(&mut c, "helper", "fake", Some(&pane), None)), ErrorKind::AlreadyExists);
    wait_until("the helper to be running", 10_000, || daemon.pane(&helper.pane).agent.is_some_and(|a| a.running));
    assert_eq!(rpc_kind(start(&mut c, "second", "fake", Some(&helper.pane), None)), ErrorKind::InvalidState);

    // Any command can be an agent of an ad-hoc kind.
    let custom = start(&mut c, "custom", "mytool", Some(&pane), Some("sleep 30")).unwrap();
    assert_eq!(custom.kind, "mytool");
    wait_until("the custom agent to be running", 10_000, || {
        c.call::<AgentGet>(&AgentRef { agent: "custom".into() }).unwrap().running
    });
    let list = c.call::<AgentList>(&AgentListParams::default()).unwrap().agents;
    assert_eq!(list.iter().map(|a| a.name.as_str()).collect::<Vec<_>>(), vec!["custom", "helper"]);

    // Stop interrupts; rename keeps the pane; kill closes it.
    c.call::<AgentStop>(&AgentStopParams { agent: "custom".into(), kill: false }).unwrap();
    wait_until("ctrl-c to end the command", 10_000, || {
        !c.call::<AgentGet>(&AgentRef { agent: "custom".into() }).unwrap().running
    });
    let renamed =
        c.call::<AgentRename>(&AgentRenameParams { agent: "helper".into(), name: "reviewer".into() }).unwrap();
    assert_eq!(renamed.pane, helper.pane);
    c.call::<AgentStop>(&AgentStopParams { agent: "reviewer".into(), kill: true }).unwrap();
    assert_eq!(rpc_kind(c.call::<AgentGet>(&AgentRef { agent: "reviewer".into() })), ErrorKind::NotFound);
}

#[test]
fn read_undoes_soft_wrapping_and_reaches_into_scrollback() {
    let daemon = Daemon::start("read");
    let (_, shell) = daemon.workspace("demo");
    let pane = split(&daemon, &shell, Direction::Right, Some(vec!["sh"])).id;
    let mut c = daemon.client();
    c.call::<PaneResize>(&PaneResizeParams { pane: pane.clone(), rows: 6, cols: 30 }).unwrap();
    daemon.wait_prompt(&pane);
    let long = "0123456789".repeat(7);
    daemon.run(&pane, &format!("for i in 1 2 3 4 5 6 7 8 9 10 11 12; do echo row-$i; done; echo {long}; echo END"));
    // A leading newline, so the echoed command line does not count.
    daemon.wait_text(&pane, "\nEND\n");

    let unwrapped = daemon.read(&pane, ReadSource::RecentUnwrapped);
    assert!(unwrapped.lines().any(|l| l == long), "the 70-character line comes back whole:\n{unwrapped}");
    let rows = daemon.read(&pane, ReadSource::Recent);
    assert!(rows.lines().any(|l| l == &long[..30]), "raw rows are 30 wide:\n{rows}");
    assert!(!rows.lines().any(|l| l == long));
    // Twelve rows scrolled off a six-row screen and are still readable, in order.
    let numbers: Vec<u32> =
        unwrapped.lines().filter_map(|l| l.strip_prefix("row-")).filter_map(|n| n.parse().ok()).collect();
    assert_eq!(numbers, (1..=12).collect::<Vec<u32>>(), "unwrapped:\n{unwrapped}\nrows:\n{rows}");
    let visible = daemon.read(&pane, ReadSource::Visible);
    assert!(visible.contains("END") && !visible.contains("row-1\n"), "{visible}");
    // `lines` counts from the end.
    let tail = c
        .call::<PaneRead>(&PaneReadParams {
            pane: Some(pane.clone()),
            lines: Some(2),
            source: ReadSource::RecentUnwrapped,
        })
        .unwrap();
    assert_eq!(tail.lines, 2);
    assert!(tail.text.starts_with("END"), "{}", tail.text);
}

#[test]
fn wait_output_counts_only_what_came_after_the_last_command() {
    let daemon = Daemon::start("waitout");
    let (_, pane) = daemon.workspace("demo");
    let mut c = daemon.client();
    let wait = |c: &mut Client, timeout, include_existing| {
        c.call::<PaneWaitOutput>(&PaneWaitOutputParams {
            pane: Some(pane.clone()),
            regex: "^tests (passed|failed)".into(),
            timeout_ms: Some(timeout),
            lines: None,
            include_existing,
        })
        .unwrap()
    };

    // The answer is on screen before the wait begins. It still counts,
    // because it came after the command: run-then-wait has no race.
    daemon.run(&pane, "echo tests passed");
    daemon.wait_text(&pane, "\ntests passed\n");
    let quick = wait(&mut c, 5_000, false);
    assert_eq!(quick.line.as_deref(), Some("tests passed"));

    // After the next command the old result no longer counts.
    daemon.run(&pane, "sleep 2; echo tests failed");
    let stale = wait(&mut c, 300, false);
    assert!(stale.timed_out && !stale.matched, "the old result must not count");
    assert_eq!(wait(&mut c, 300, true).line.as_deref(), Some("tests passed"), "unless asked for");
    let fresh = wait(&mut c, 15_000, false);
    assert_eq!(fresh.line.as_deref(), Some("tests failed"));
}

#[test]
fn wait_output_without_a_command_counts_from_the_start_of_the_wait() {
    let daemon = Daemon::start("waitraw");
    let (_, pane) = daemon.workspace("demo");
    let mut c = daemon.client();
    // Typed by hand (raw bytes), not sent with `pane.run`.
    let typed = base64::engine::general_purpose::STANDARD.encode("echo build ok\r");
    c.call::<PaneWrite>(&PaneWriteParams { pane: pane.clone(), data: typed }).unwrap();
    daemon.wait_text(&pane, "\nbuild ok\n");
    let stale = c
        .call::<PaneWaitOutput>(&PaneWaitOutputParams {
            pane: Some(pane.clone()),
            regex: "^build ok$".into(),
            timeout_ms: Some(300),
            lines: None,
            include_existing: false,
        })
        .unwrap();
    assert!(stale.timed_out && !stale.matched, "what was there when the wait began must not count");
}

// ---------------------------------------------------------------------------
// Worktrees, layouts, hooks, config
// ---------------------------------------------------------------------------

fn git(dir: &Path, args: &[&str]) {
    let status = Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(["-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"])
        .args(args)
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()
        .unwrap();
    assert!(status.success(), "git {args:?}");
}

#[test]
fn worktrees_give_each_agent_its_own_checkout() {
    let daemon = Daemon::start("worktree");
    let repo = daemon.dir.join("repo");
    std::fs::create_dir_all(&repo).unwrap();
    git(&repo, &["init", "-q", "-b", "main"]);
    std::fs::write(repo.join("shared.txt"), "original\n").unwrap();
    git(&repo, &["add", "."]);
    git(&repo, &["commit", "-q", "-m", "first"]);
    let repo = repo.canonicalize().unwrap();
    let mut c = daemon.client();

    let create = |c: &mut Client, branch: &str| {
        c.call::<WorktreeCreate>(&WorktreeCreateParams {
            repo: repo.to_string_lossy().into_owned(),
            branch: branch.into(),
            base: None,
            path: Some(daemon.dir.join(format!("wt-{}", branch.replace('/', "-"))).to_string_lossy().into_owned()),
            open: true,
            session: None,
            name: None,
            layout: None,
            focus: false,
        })
    };
    let a = create(&mut c, "agent/a").unwrap();
    let b = create(&mut c, "agent/b").unwrap();
    let (wa, wb) = (a.workspace.unwrap(), b.workspace.unwrap());
    assert_eq!(wa.name, "repo@agent-a");
    assert_eq!(wa.branch.as_deref(), Some("agent/a"));
    assert_eq!(wa.worktree.as_ref().unwrap().repo, repo.to_string_lossy());
    assert_ne!(wa.path, wb.path);

    // Each agent edits "the same file" without touching the other's copy.
    let (pa, pb) = (wa.tabs[0].panes[0].id.clone(), wb.tabs[0].panes[0].id.clone());
    daemon.run(&pa, "echo from-a > shared.txt; echo wrote-a");
    daemon.run(&pb, "echo from-b > shared.txt; echo wrote-b");
    daemon.wait_text(&pa, "\nwrote-a\n");
    daemon.wait_text(&pb, "\nwrote-b\n");
    assert_eq!(std::fs::read_to_string(Path::new(&wa.path).join("shared.txt")).unwrap(), "from-a\n");
    assert_eq!(std::fs::read_to_string(Path::new(&wb.path).join("shared.txt")).unwrap(), "from-b\n");
    assert_eq!(std::fs::read_to_string(repo.join("shared.txt")).unwrap(), "original\n");

    let listed = c.call::<WorktreeList>(&WorktreeListParams { repo: wa.path.clone() }).unwrap().worktrees;
    assert_eq!(listed.len(), 3);
    assert!(listed[0].main && listed[0].workspace.is_none());
    assert_eq!(
        listed.iter().find(|w| w.branch.as_deref() == Some("agent/a")).unwrap().workspace.as_deref(),
        Some(wa.id.as_str())
    );

    // The same branch cannot be checked out twice; git's message comes through.
    let again = c.call::<WorktreeCreate>(&WorktreeCreateParams {
        repo: repo.to_string_lossy().into_owned(),
        branch: "agent/a".into(),
        base: None,
        path: Some(daemon.dir.join("wt-dup").to_string_lossy().into_owned()),
        open: true,
        session: None,
        name: None,
        layout: None,
        focus: false,
    });
    assert_eq!(rpc_kind(again), ErrorKind::Git);

    // Removing refuses to throw away uncommitted work unless forced.
    let params = |force| WorktreeRemoveParams { workspace: Some(wa.id.clone()), path: None, force };
    assert_eq!(rpc_kind(c.call::<WorktreeRemove>(&params(false))), ErrorKind::Git);
    // The failed attempt closed the workspace's panes; the files are intact.
    assert_eq!(std::fs::read_to_string(Path::new(&wa.path).join("shared.txt")).unwrap(), "from-a\n");
    let removed = c
        .call::<WorktreeRemove>(&WorktreeRemoveParams { workspace: None, path: Some(wa.path.clone()), force: true })
        .unwrap();
    assert_eq!(removed.path, wa.path);
    assert!(!Path::new(&wa.path).exists());
    assert_eq!(rpc_kind(c.call::<WorkspaceGet>(&WorkspaceRef { workspace: wa.id })), ErrorKind::NotFound);

    // workspace.close can take the worktree with it.
    git(Path::new(&wb.path), &["checkout", "-q", "--", "shared.txt"]);
    c.call::<WorkspaceClose>(&WorkspaceCloseParams { workspace: wb.id, remove_worktree: true, force: false }).unwrap();
    assert!(!Path::new(&wb.path).exists());
}

#[test]
fn layouts_are_applied_saved_and_reloaded_from_plain_json() {
    let daemon = Daemon::start("layout");
    let layout = serde_json::json!({
        "tabs": [
            { "name": "Agents", "root": { "type": "split", "direction": "right", "ratio": 0.6,
                "first": { "type": "pane", "title": "impl", "agent": { "kind": "fake", "name": "impl" } },
                "second": { "type": "pane", "command": ["sh", "-c", "echo side-pane; sleep 30"] } } },
            { "name": "Tests", "root": { "type": "pane", "title": "tests" } }
        ]
    });
    std::fs::create_dir_all(daemon.dir.join("config/layouts")).unwrap();
    std::fs::write(daemon.dir.join("config/layouts/team.json"), layout.to_string()).unwrap();
    let mut c = daemon.client();
    assert!(c.call::<ServerReloadConfig>(&Empty {}).unwrap().warnings.is_empty());
    assert!(c.call::<LayoutList>(&Empty {}).unwrap().layouts.contains(&"team".to_string()));

    let w = c
        .call::<WorkspaceCreate>(&WorkspaceCreateParams {
            name: Some("proj".into()),
            path: Some(daemon.work_dir()),
            layout: Some("team".into()),
            ..Default::default()
        })
        .unwrap();
    assert_eq!(w.tabs.iter().map(|t| t.name.as_str()).collect::<Vec<_>>(), vec!["Agents", "Tests"]);
    let agents_tab = &w.tabs[0];
    assert!(
        matches!(&agents_tab.layout, Some(Layout::Split { direction: Direction::Right, ratio, .. }) if (*ratio - 0.6).abs() < 1e-6)
    );
    let (first, second) = (&agents_tab.panes[0], &agents_tab.panes[1]);
    assert_eq!(first.title, "impl");
    daemon.wait_text(&second.id, "side-pane");
    // The layout's agent was started and registered under its name.
    daemon.wait_text(&first.id, "fake agent ready");
    assert_eq!(c.call::<AgentGet>(&AgentRef { agent: "impl".into() }).unwrap().pane, first.id);

    // Save what is on screen as a new layout file and read it back.
    split(&daemon, &w.tabs[1].panes[0].id, Direction::Down, None);
    let saved = c.call::<LayoutSave>(&LayoutSaveParams { workspace: w.id.clone(), name: "team2".into() }).unwrap();
    let on_disk: serde_json::Value = serde_json::from_str(&std::fs::read_to_string(&saved.path).unwrap()).unwrap();
    assert_eq!(on_disk["tabs"][1]["root"]["type"], "split");
    assert_eq!(on_disk["tabs"][0]["root"]["first"]["agent"]["name"], "impl");
    assert_eq!(on_disk["tabs"][0]["root"]["second"]["command"][0], "sh");
    assert!(c.call::<LayoutList>(&Empty {}).unwrap().layouts.contains(&"team2".to_string()));

    // Applying a layout to an existing workspace adds its tabs under fresh names.
    let spec: LayoutSpec =
        serde_json::from_value(serde_json::json!({ "tabs": [{ "name": "Tests", "root": { "type": "pane" } }] }))
            .unwrap();
    let after = c.call::<LayoutApply>(&LayoutApplyParams { workspace: w.id, name: None, spec: Some(spec) }).unwrap();
    assert_eq!(after.tabs.iter().map(|t| t.name.as_str()).collect::<Vec<_>>(), vec!["Agents", "Tests", "Tests-2"]);
}

#[test]
fn hooks_from_a_mod_run_on_matching_events() {
    let daemon = Daemon::start("hooks");
    // One file per hook: the two run as separate processes and may overlap.
    let out = daemon.dir.join("hook.log");
    let script_out = daemon.dir.join("hook-script.log");
    let hook_script = daemon.dir.join("hook.sh");
    std::fs::write(
        &hook_script,
        format!("#!/bin/sh\nprintf 'argv:%s stdin:' \"$1\" >> {0}\ncat >> {0}\necho >> {0}\n", script_out.display()),
    )
    .unwrap();
    let module = serde_json::json!({
        "name": "notify",
        "hooks": [
            { "on": "pane.state_changed", "when": { "new": "blocked" },
              "run": format!("echo \"shell:$PADDOCK_EVENT:${{pane}}:${{new}}:${{message}}\" >> {}", out.display()) },
            { "on": "pane.state_changed", "when": { "new": "done" },
              "run": ["sh", hook_script.to_string_lossy(), "${pane}"] }
        ]
    });
    std::fs::write(daemon.dir.join("config/mods/notify.json"), module.to_string()).unwrap();
    let mut c = daemon.client();
    assert_eq!(c.call::<ServerReloadConfig>(&Empty {}).unwrap().warnings, Vec::<String>::new());
    let (_, pane) = daemon.workspace("demo");
    for (state, message) in
        [(AgentState::Working, None), (AgentState::Blocked, Some("ok to push?")), (AgentState::Done, None)]
    {
        c.call::<PaneReportState>(&PaneReportStateParams {
            pane: Some(pane.clone()),
            state,
            agent: None,
            message: message.map(str::to_string),
            ttl_ms: None,
            until_input: false,
            reporter_pid: None,
        })
        .unwrap();
    }
    wait_until("both hooks to have run", 10_000, || {
        std::fs::read_to_string(&out).is_ok_and(|t| t.contains("shell:"))
            && std::fs::read_to_string(&script_out)
                .is_ok_and(|t| t.contains("\"new\":{\"state\":\"done\"") && t.ends_with("}\n"))
    });
    let log = std::fs::read_to_string(&out).unwrap();
    let script_log = std::fs::read_to_string(&script_out).unwrap();
    assert!(log.contains(&format!("shell:pane.state_changed:{pane}:blocked:ok to push?")), "{log}");
    assert!(script_log.contains(&format!("argv:{pane} stdin:{{\"type\":\"pane.state_changed\"")), "{script_log}");
    assert_eq!(log.matches("shell:").count(), 1, "the `when` filter held:\n{log}");
    assert_eq!(script_log.matches("argv:").count(), 1, "the `when` filter held:\n{script_log}");
}

#[test]
fn a_javascript_mod_runs_its_functions() {
    if Command::new("node").arg("--version").output().is_err() {
        eprintln!("skipped: JavaScript mods need node, which is not installed here");
        return;
    }
    let daemon = Daemon::start("jsmod");
    let log = daemon.dir.join("blocked.log");
    // The same shape as a JSON mod, with functions where they help.
    let module = format!(
        r#"module.exports = {{
  description: "Logs blocked panes and lists blocked agents",
  hooks: [
    {{ on: "pane.state_changed", when: {{ new: "blocked" }},
      run: async (event, paddock) => {{
        const pane = await paddock.call("pane.get", {{ pane: event.pane }});
        require("fs").appendFileSync({log:?}, `${{pane.id}} ${{event.new.state}} ${{event.new.message}}\n`);
      }} }},
  ],
  keybindings: {{
    "prefix G": async function openGitLog(focus, paddock) {{
      await paddock.call("pane.split", {{ pane: focus.pane, direction: "down", title: "from-js" }});
    }},
    "prefix v": "pane.split_right",
  }},
  sidebar: [
    {{ title: "Waiting", command: async (focus, paddock) => {{
        const tree = await paddock.call("pane.list", {{}});
        const waiting = tree.panes.filter((p) => p.state.state === "blocked").map((p) => p.id);
        return waiting.length ? waiting.join("\n") : "nobody in " + focus.workspace;
      }} }},
  ],
  theme: {{ colors: {{ accent: "magenta" }} }},
}};
"#,
        log = log.to_string_lossy()
    );
    std::fs::write(daemon.dir.join("config/mods/notify.js"), module).unwrap();
    let mut c = daemon.client();
    assert_eq!(c.call::<ServerReloadConfig>(&Empty {}).unwrap().warnings, Vec::<String>::new());
    let (w, pane) = daemon.workspace("demo");

    // What the rest of the app sees is plain data: every function has
    // become a command that calls it.
    let loaded = paddock_config::load(&daemon.dir.join("config"), None);
    assert_eq!(loaded.warnings, Vec::<String>::new());
    let m = loaded.mods.iter().find(|m| m.name.as_deref() == Some("notify")).expect("the mod is loaded");
    assert_eq!(loaded.theme.colors.get("accent").map(String::as_str), Some("magenta"));
    let fill = |line: &str| {
        line.replace("${pane}", &pane)
            .replace("${workspace}", &w.id)
            .replace("${tab}", "")
            .replace("${session}", "")
            .replace("${cwd}", "")
    };
    let sh = |line: &str| {
        Command::new("sh").arg("-c").arg(fill(line)).env("PADDOCK_SOCKET", &daemon.socket).output().expect("sh runs")
    };

    // The sidebar function: its return value is the section's text.
    let section = sh(&m.sidebar[0].command);
    assert_eq!(String::from_utf8_lossy(&section.stdout).trim(), format!("nobody in {}", w.id), "{section:?}");

    // The hook function: called with the event, and able to call the daemon.
    c.call::<PaneReportState>(&PaneReportStateParams {
        pane: Some(pane.clone()),
        state: AgentState::Blocked,
        agent: None,
        message: Some("ok to push?".into()),
        ttl_ms: None,
        until_input: false,
        reporter_pid: None,
    })
    .unwrap();
    wait_until("the JavaScript hook to have run", 15_000, || {
        std::fs::read_to_string(&log).is_ok_and(|t| !t.is_empty())
    });
    assert_eq!(std::fs::read_to_string(&log).unwrap(), format!("{pane} blocked ok to push?\n"));
    assert_eq!(String::from_utf8_lossy(&sh(&m.sidebar[0].command).stdout).trim(), pane);

    // The key function: gets what is focused, here the pane to split.
    let paddock_config::Binding::Custom(binding) = &m.keybindings["prefix G"] else { panic!("a custom binding") };
    assert_eq!(binding.description.as_deref(), Some("Open git log"));
    let ran = sh(binding.run.as_deref().unwrap());
    assert!(ran.status.success(), "{ran:?}");
    let panes = c.call::<PaneList>(&PaneListParams::default()).unwrap().panes;
    assert!(panes.iter().any(|p| p.title == "from-js"), "{panes:?}");
    assert_eq!(m.keybindings["prefix v"], paddock_config::Binding::Action("pane.split_right".into()));

    // A broken script is reported and skipped; the rest keeps working.
    std::fs::write(
        daemon.dir.join("config/mods/broken.js"),
        "module.exports = { hooks: [ { on: 'pane.created', run: 5 } ], nonsense: () => 1 };",
    )
    .unwrap();
    let warnings = c.call::<ServerReloadConfig>(&Empty {}).unwrap().warnings;
    assert_eq!(warnings.len(), 1, "{warnings:?}");
    assert!(warnings[0].contains("broken.js") && warnings[0].contains("nonsense"), "{warnings:?}");
}

#[test]
fn a_bad_config_edit_is_reported_and_the_old_settings_stay() {
    let daemon = Daemon::start("config");
    let mut c = daemon.client();
    let config = daemon.dir.join("config");
    // The daemon wrote the guide and the schemas when it started.
    let guide = std::fs::read_to_string(config.join("AGENTS.md")).unwrap();
    assert!(guide.contains("agent-ctl config reload") && guide.contains("pane.split_right"));
    for file in ["config", "keybindings", "theme", "agents", "mod", "layout"] {
        let schema: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(config.join(format!("schema/{file}.schema.json"))).unwrap())
                .unwrap();
        assert!(schema.get("properties").is_some() || schema.get("$defs").is_some(), "{file} schema");
    }
    assert!(config.join("keybindings.json").exists() && config.join("theme.json").exists());

    std::fs::write(config.join("agents.json"), r#"{"kinds": {"fake": {"launch": ["true"], "oops": 1}}}"#).unwrap();
    let warnings = c.call::<ServerReloadConfig>(&Empty {}).unwrap().warnings;
    assert!(warnings.iter().any(|w| w.contains("agents.json") && w.contains("oops")), "{warnings:?}");
    // The previous manifest for `fake` is still in force.
    let (_, pane) = daemon.workspace("demo");
    daemon.start_fake(&pane, "still-works", "");
}

#[test]
fn malformed_requests_get_json_rpc_errors() {
    use std::io::{BufRead, BufReader, Write};
    let daemon = Daemon::start("wire");
    let conn = paddock_client::transport::connect(&daemon.socket).unwrap();
    let mut raw = conn.clone();
    let mut reader = BufReader::new(conn.clone());
    let mut exchange = |line: &str| -> serde_json::Value {
        let mut writer = conn.clone();
        writer.write_all(line.as_bytes()).unwrap();
        writer.write_all(b"\n").unwrap();
        let mut reply = String::new();
        reader.read_line(&mut reply).unwrap();
        serde_json::from_str(&reply).unwrap()
    };
    assert_eq!(exchange("{not json")["error"]["code"], -32700);
    assert_eq!(exchange(r#"{"jsonrpc":"1.0","id":7,"method":"server.ping"}"#)["error"]["code"], -32600);
    let unknown = exchange(r#"{"jsonrpc":"2.0","id":"abc","method":"nope.nope"}"#);
    assert_eq!((unknown["id"].as_str(), unknown["error"]["code"].as_i64()), (Some("abc"), Some(-32601)));
    assert_eq!(unknown["error"]["data"]["kind"], "method_not_found");
    assert_eq!(
        exchange(r#"{"jsonrpc":"2.0","id":2,"method":"pane.split","params":{"direction":"sideways"}}"#)["error"]
            ["code"],
        -32602
    );
    // A notification gets no reply, so the next reply belongs to the ping.
    raw.write_all(b"{\"jsonrpc\":\"2.0\",\"method\":\"nope.nope\"}\n").unwrap();
    let pong = exchange(r#"{"jsonrpc":"2.0","id":3,"method":"server.ping"}"#);
    assert_eq!((pong["id"].as_i64(), pong["result"]["pong"].as_bool()), (Some(3), Some(true)));
    let schema = exchange(r#"{"jsonrpc":"2.0","id":4,"method":"api.schema"}"#);
    assert_eq!(schema["result"]["methods"].as_array().unwrap().len(), METHOD_NAMES.len());
}

#[test]
fn a_blocked_report_can_end_when_the_user_answers() {
    let daemon = Daemon::start("answer");
    let (_, pane) = daemon.workspace("demo");
    // Something that runs on while the report is made, like an agent does.
    daemon.run(&pane, "cat");
    wait_until("cat to run", 10_000, || daemon.pane(&pane).state.state == AgentState::Working);
    let report = |until_input| PaneReportStateParams {
        pane: Some(pane.clone()),
        state: AgentState::Blocked,
        agent: None,
        message: Some("Bash: npm test".into()),
        ttl_ms: None,
        until_input,
        reporter_pid: None,
    };
    let mut c = daemon.client();
    c.call::<PaneReportState>(&report(true)).unwrap();
    std::thread::sleep(Duration::from_millis(500));
    assert_eq!(daemon.pane(&pane).state.state, AgentState::Blocked, "it holds until then");
    daemon.run(&pane, "yes");
    wait_until("the answer to end the report", 5_000, || daemon.pane(&pane).state.state == AgentState::Working);

    c.call::<PaneReportState>(&report(false)).unwrap();
    daemon.run(&pane, "yes");
    std::thread::sleep(Duration::from_millis(500));
    assert_eq!(daemon.pane(&pane).state.state, AgentState::Blocked, "an ordinary report outlives typing");
}
