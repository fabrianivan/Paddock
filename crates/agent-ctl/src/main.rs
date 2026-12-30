//! `agent-ctl`: drive the paddock daemon from a shell.
//!
//! Every subcommand is one JSON-RPC call over the daemon's socket. Inside a
//! pane the socket and the current pane come from the environment, so an
//! agent can simply run `agent-ctl pane split --direction right`.
//!
//! Exit codes: 0 success, 1 error, 124 a wait timed out.

mod cli;
mod integration;
mod render;

use clap::Parser;
use cli::*;
use paddock_client::{daemon, Client, ClientError};
use paddock_proto::*;
use serde::Serialize;
use serde_json::{json, Value};
use std::collections::BTreeMap;
use std::process::ExitCode;

const EXIT_TIMEOUT: u8 = 124;

struct Ctx {
    socket: String,
    json: bool,
}

type Outcome = Result<u8, ClientError>;

impl Ctx {
    /// Connects, starting the daemon if it is not running.
    fn client(&self) -> Result<Client, ClientError> {
        Ok(daemon::connect_or_start(&self.socket)?)
    }

    /// Connects only if the daemon is already running.
    fn existing(&self) -> Result<Client, ClientError> {
        Ok(Client::connect(&self.socket)?)
    }

    fn call<M: Method>(&self, params: M::Params) -> Result<M::Result, ClientError> {
        self.client()?.call::<M>(&params)
    }

    /// Prints a result: JSON with `--json`, otherwise whatever `human` writes.
    fn show<T: Serialize>(&self, value: &T, human: impl FnOnce(&T) -> String) {
        if self.json {
            println!("{}", serde_json::to_string_pretty(value).unwrap_or_default());
        } else {
            let text = human(value);
            if !text.is_empty() {
                println!("{}", text.trim_end_matches('\n'));
            }
        }
    }
}

fn env_var(name: &str) -> Option<String> {
    std::env::var(name).ok().filter(|v| !v.is_empty())
}

/// The pane a command applies to: the one named, else the one we run in.
fn pane_or_current(pane: Option<String>) -> Option<String> {
    pane.or_else(|| env_var(env::PANE))
}

fn workspace_or_current(workspace: Option<String>) -> Option<String> {
    workspace.or_else(|| env_var(env::WORKSPACE))
}

fn cwd_string() -> String {
    std::env::current_dir().map(|p| p.to_string_lossy().into_owned()).unwrap_or_else(|_| ".".into())
}

fn absolute(path: &str) -> String {
    let expanded = paddock_config::expand_tilde(path);
    if expanded.is_absolute() {
        expanded.to_string_lossy().into_owned()
    } else {
        std::env::current_dir().map(|d| d.join(&expanded)).unwrap_or(expanded).to_string_lossy().into_owned()
    }
}

fn command_arg(command: Vec<String>) -> Option<Vec<String>> {
    (!command.is_empty()).then_some(command)
}

fn main() -> ExitCode {
    let args = Cli::parse();
    let ctx = Ctx { socket: args.socket.clone().unwrap_or_else(paddock_config::socket_path), json: args.json };
    match run(&ctx, args.command) {
        Ok(code) => ExitCode::from(code),
        Err(error) => {
            if ctx.json {
                let body = match &error {
                    ClientError::Rpc(e) => json!({ "error": e }),
                    other => json!({ "error": { "code": 1, "message": other.to_string() } }),
                };
                eprintln!("{body}");
            } else {
                eprintln!("agent-ctl: {error}");
            }
            ExitCode::from(1)
        }
    }
}

fn run(ctx: &Ctx, command: Command) -> Outcome {
    match command {
        Command::Server(c) => server(ctx, c),
        Command::Tree => {
            let tree = ctx.call::<TreeGet>(Empty {})?;
            ctx.show(&tree, render::tree);
            Ok(0)
        }
        Command::Session(c) => session(ctx, c),
        Command::Workspace(c) => workspace(ctx, c),
        Command::Worktree(c) => worktree(ctx, c),
        Command::Tab(c) => tab(ctx, c),
        Command::Pane(c) => pane(ctx, c),
        Command::Agent(c) => agent(ctx, c),
        Command::Status(c) => status(ctx, c),
        Command::Integration(c) => integration::run(ctx, c),
        Command::Hook { kind } => {
            integration::hook(ctx, &kind);
            Ok(0)
        }
        Command::Layout(c) => layout(ctx, c),
        Command::Config(c) => config(ctx, c),
        Command::Events { topics, panes } => events(ctx, topics, panes),
        Command::Api(c) => api(ctx, c),
    }
}

// ---------------------------------------------------------------------------

fn server(ctx: &Ctx, command: ServerCmd) -> Outcome {
    match command {
        ServerCmd::Start => {
            let info = ctx.client()?.call::<ServerInfoMethod>(&Empty {})?;
            ctx.show(&info, |i| format!("running: pid {} on {}", i.pid, i.socket));
            Ok(0)
        }
        ServerCmd::Status => match ctx.existing() {
            Ok(mut client) => {
                let info = client.call::<ServerInfoMethod>(&Empty {})?;
                ctx.show(&info, render::server_info);
                Ok(0)
            }
            Err(_) => {
                if ctx.json {
                    println!("{}", json!({ "running": false, "socket": ctx.socket }));
                } else {
                    println!("not running (socket {})", ctx.socket);
                }
                Ok(1)
            }
        },
        ServerCmd::Stop { force, forget } => match ctx.existing() {
            Ok(mut client) => {
                client.call::<ServerShutdown>(&ShutdownParams { force, forget })?;
                drop(client);
                // The daemon answers first and exits a moment later. Return
                // only once it is really gone, so a script can go straight on
                // to starting a new one.
                let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
                while paddock_client::transport::is_live(&ctx.socket) {
                    if std::time::Instant::now() >= deadline {
                        eprintln!("agent-ctl: the daemon accepted the stop but is still answering after 10 s");
                        return Ok(1);
                    }
                    std::thread::sleep(std::time::Duration::from_millis(25));
                }
                ctx.show(&json!({ "stopped": true }), |_| "stopped".into());
                Ok(0)
            }
            Err(_) => {
                ctx.show(&json!({ "stopped": false, "running": false }), |_| "not running".into());
                Ok(0)
            }
        },
        ServerCmd::Log => {
            let path = daemon::log_path();
            match std::fs::read_to_string(&path) {
                Ok(text) => print!("{text}"),
                Err(e) => eprintln!("{}: {e}", path.display()),
            }
            Ok(0)
        }
    }
}

fn session(ctx: &Ctx, command: SessionCmd) -> Outcome {
    match command {
        SessionCmd::Create { name } => {
            let s = ctx.call::<SessionCreate>(SessionCreateParams { name })?;
            ctx.show(&s, |s| s.id.clone());
        }
        SessionCmd::List => {
            let r = ctx.call::<SessionList>(Empty {})?;
            ctx.show(&r, |r| render::sessions(&r.sessions));
        }
        SessionCmd::Rename { session, name } => {
            let s = ctx.call::<SessionRename>(SessionRenameParams { session, name })?;
            ctx.show(&s, |s| format!("{} {}", s.id, s.name));
        }
        SessionCmd::Close { session } => {
            let r = ctx.call::<SessionClose>(SessionRef { session })?;
            ctx.show(&r, |r| format!("closed {} pane(s)", r.closed_panes));
        }
        SessionCmd::Focus { session } => {
            let f =
                ctx.call::<FocusSet>(FocusParams { session: Some(session), workspace: None, tab: None, pane: None })?;
            ctx.show(&f, render::focus);
        }
    }
    Ok(0)
}

fn workspace(ctx: &Ctx, command: WorkspaceCmd) -> Outcome {
    match command {
        WorkspaceCmd::Create { path, name, session, worktree, base, repo, worktree_path, layout, focus } => {
            let path = path.map(|p| absolute(&p)).unwrap_or_else(cwd_string);
            let worktree = worktree.map(|branch| WorktreeSpec {
                branch,
                repo: repo.map(|r| absolute(&r)),
                base,
                path: worktree_path.map(|p| absolute(&p)),
            });
            let w = ctx.call::<WorkspaceCreate>(WorkspaceCreateParams {
                session,
                name,
                path: Some(path),
                worktree,
                layout,
                focus,
            })?;
            ctx.show(&w, |w| w.id.clone());
        }
        WorkspaceCmd::List { session } => {
            let r = ctx.call::<WorkspaceList>(WorkspaceListParams { session })?;
            ctx.show(&r, |r| render::workspaces(&r.workspaces));
        }
        WorkspaceCmd::Get { workspace } => {
            let workspace = workspace_or_current(workspace).ok_or_else(|| need("a workspace"))?;
            let w = ctx.call::<WorkspaceGet>(WorkspaceRef { workspace })?;
            ctx.show(&w, |w| render::workspaces(std::slice::from_ref(w)));
        }
        WorkspaceCmd::Rename { workspace, name } => {
            let w = ctx.call::<WorkspaceRename>(WorkspaceRenameParams { workspace, name })?;
            ctx.show(&w, |w| format!("{} {}", w.id, w.name));
        }
        WorkspaceCmd::Close { workspace, remove_worktree, force } => {
            let r = ctx.call::<WorkspaceClose>(WorkspaceCloseParams { workspace, remove_worktree, force })?;
            ctx.show(&r, |r| format!("closed {} pane(s)", r.closed_panes));
        }
        WorkspaceCmd::Focus { workspace } => {
            let f =
                ctx.call::<FocusSet>(FocusParams { session: None, workspace: Some(workspace), tab: None, pane: None })?;
            ctx.show(&f, render::focus);
        }
    }
    Ok(0)
}

fn not_running(ctx: &Ctx) -> ClientError {
    ClientError::Io(std::io::Error::new(
        std::io::ErrorKind::NotFound,
        format!("no daemon is running on {}", ctx.socket),
    ))
}

fn need(what: &str) -> ClientError {
    ClientError::Rpc(RpcError::invalid_params(format!("name {what} (not running inside a pane)")))
}

fn worktree(ctx: &Ctx, command: WorktreeCmd) -> Outcome {
    match command {
        WorktreeCmd::Create { branch, repo, base, path, no_open, session, name, layout, focus } => {
            let r = ctx.call::<WorktreeCreate>(WorktreeCreateParams {
                repo: repo.map(|r| absolute(&r)).unwrap_or_else(cwd_string),
                branch,
                base,
                path: path.map(|p| absolute(&p)),
                open: !no_open,
                session,
                name,
                layout,
                focus,
            })?;
            ctx.show(&r, |r| match &r.workspace {
                Some(w) => format!("{} {}", w.id, r.worktree.path),
                None => r.worktree.path.clone(),
            });
        }
        WorktreeCmd::List { repo } => {
            let r = ctx.call::<WorktreeList>(WorktreeListParams {
                repo: repo.map(|r| absolute(&r)).unwrap_or_else(cwd_string),
            })?;
            ctx.show(&r, |r| {
                r.worktrees
                    .iter()
                    .map(|w| {
                        format!(
                            "{}  {}{}{}",
                            w.path,
                            w.branch.as_deref().unwrap_or("(detached)"),
                            if w.main { "  [main checkout]" } else { "" },
                            w.workspace.as_ref().map(|id| format!("  workspace {id}")).unwrap_or_default()
                        )
                    })
                    .collect::<Vec<_>>()
                    .join("\n")
            });
        }
        WorktreeCmd::Remove { workspace, path, force } => {
            let workspace = if path.is_none() { workspace_or_current(workspace) } else { workspace };
            let r = ctx.call::<WorktreeRemove>(WorktreeRemoveParams {
                workspace,
                path: path.map(|p| absolute(&p)),
                force,
            })?;
            ctx.show(&r, |r| format!("removed {}", r.path));
        }
    }
    Ok(0)
}

fn tab(ctx: &Ctx, command: TabCmd) -> Outcome {
    match command {
        TabCmd::Create { workspace, name, cwd, focus, command } => {
            let t = ctx.call::<TabCreate>(TabCreateParams {
                workspace: workspace_or_current(workspace),
                name,
                command: command_arg(command),
                cwd: cwd.map(|c| absolute(&c)),
                env: BTreeMap::new(),
                focus,
            })?;
            ctx.show(&t, |t| t.id.clone());
        }
        TabCmd::List { workspace } => {
            let r = ctx.call::<TabList>(TabListParams { workspace })?;
            ctx.show(&r, |r| render::tabs(&r.tabs));
        }
        TabCmd::Rename { tab, name } => {
            let t = ctx.call::<TabRename>(TabRenameParams { tab, name })?;
            ctx.show(&t, |t| format!("{} {}", t.id, t.name));
        }
        TabCmd::Close { tab } => {
            let r = ctx.call::<TabClose>(TabRef { tab })?;
            ctx.show(&r, |r| format!("closed {} pane(s)", r.closed_panes));
        }
        TabCmd::Focus { tab } => {
            let f = ctx.call::<FocusSet>(FocusParams { session: None, workspace: None, tab: Some(tab), pane: None })?;
            ctx.show(&f, render::focus);
        }
    }
    Ok(0)
}

fn pane(ctx: &Ctx, command: PaneCmd) -> Outcome {
    match command {
        PaneCmd::Split { direction, pane, ratio, cwd, title, focus, command } => {
            let p = ctx.call::<PaneSplit>(PaneSplitParams {
                pane: pane_or_current(pane),
                direction: direction.into(),
                ratio,
                command: command_arg(command),
                cwd: cwd.map(|c| absolute(&c)),
                env: BTreeMap::new(),
                title,
                focus,
            })?;
            ctx.show(&p, |p| p.id.clone());
        }
        PaneCmd::List { session, workspace, tab } => {
            let r = ctx.call::<PaneList>(PaneListParams { session, workspace, tab })?;
            ctx.show(&r, |r| render::panes(&r.panes));
        }
        PaneCmd::Get { pane } => {
            let p = ctx.call::<PaneGet>(PaneRef { pane: pane_or_current(pane) })?;
            ctx.show(&p, |p| render::panes(std::slice::from_ref(p)));
        }
        PaneCmd::Current => {
            let pane = env_var(env::PANE).ok_or_else(|| need("a pane"))?;
            let p = ctx.call::<PaneGet>(PaneRef { pane: Some(pane) })?;
            ctx.show(&p, |p| p.id.clone());
        }
        PaneCmd::Close { pane } => {
            let r = ctx.call::<PaneClose>(PaneRef { pane: pane_or_current(pane) })?;
            ctx.show(&r, |_| "closed".into());
        }
        PaneCmd::Focus { pane } => {
            let f =
                ctx.call::<FocusSet>(FocusParams { session: None, workspace: None, tab: None, pane: Some(pane) })?;
            ctx.show(&f, render::focus);
        }
        PaneCmd::Resize { pane, rows, cols } => {
            ctx.call::<PaneResize>(PaneResizeParams { pane, rows, cols })?;
        }
        PaneCmd::Rename { pane, title } => {
            let p = ctx.call::<PaneRename>(PaneRenameParams { pane: pane_or_current(pane), title })?;
            ctx.show(&p, |p| format!("{} {}", p.id, p.title));
        }
        PaneCmd::SendText { pane, text, enter } => {
            let r =
                ctx.call::<PaneSendText>(PaneSendTextParams { pane: pane_or_current(pane), text, enter, paste: None })?;
            ctx.show(&r, |_| String::new());
        }
        PaneCmd::SendKeys { pane, keys } => {
            let r = ctx.call::<PaneSendKeys>(PaneSendKeysParams { pane: pane_or_current(pane), keys })?;
            ctx.show(&r, |_| String::new());
        }
        PaneCmd::Run { pane, command } => {
            let r = ctx.call::<PaneRun>(PaneRunParams { pane: pane_or_current(pane), command })?;
            ctx.show(&r, |_| String::new());
        }
        PaneCmd::Read { pane, lines, source } => {
            let r =
                ctx.call::<PaneRead>(PaneReadParams { pane: pane_or_current(pane), lines, source: source.into() })?;
            ctx.show(&r, |r| r.text.clone());
        }
        PaneCmd::WaitOutput { pane, regex, timeout, lines, include_existing } => {
            let r = ctx.call::<PaneWaitOutput>(PaneWaitOutputParams {
                pane: pane_or_current(pane),
                regex,
                timeout_ms: timeout,
                lines,
                include_existing,
            })?;
            ctx.show(&r, |r| {
                r.line
                    .clone()
                    .unwrap_or_else(|| if r.timed_out { "timed out".into() } else { "the pane exited".into() })
            });
            return Ok(if r.matched {
                0
            } else if r.timed_out {
                EXIT_TIMEOUT
            } else {
                1
            });
        }
    }
    Ok(0)
}

fn agent(ctx: &Ctx, command: AgentCmd) -> Outcome {
    match command {
        AgentCmd::Start { name, kind, pane, from_pane, split, command, cwd, args } => {
            let a = ctx.call::<AgentStart>(AgentStartParams {
                name,
                kind,
                from_pane: if pane.is_none() { pane_or_current(from_pane) } else { from_pane },
                pane,
                split: split.map(Into::into),
                args,
                command,
                cwd: cwd.map(|c| absolute(&c)),
            })?;
            ctx.show(&a, |a| format!("{} {}", a.name, a.pane));
        }
        AgentCmd::List { session, workspace } => {
            let r = ctx.call::<AgentList>(AgentListParams { session, workspace })?;
            ctx.show(&r, |r| render::agents(&r.agents));
        }
        AgentCmd::Get { agent } => {
            let a = ctx.call::<AgentGet>(AgentRef { agent })?;
            ctx.show(&a, |a| render::agents(std::slice::from_ref(a)));
        }
        AgentCmd::Prompt { agent, text, wait, until, timeout, no_submit, force } => {
            let text =
                if text == "-" { std::io::read_to_string(std::io::stdin()).map_err(ClientError::Io)? } else { text };
            let r = ctx.call::<AgentPrompt>(AgentPromptParams {
                agent,
                text,
                wait,
                until: (!until.is_empty()).then(|| until.into_iter().map(Into::into).collect()),
                timeout_ms: timeout,
                submit: !no_submit,
                force,
            })?;
            ctx.show(&r, |r| match &r.wait {
                Some(w) => render::wait(w),
                None => format!("sent to {}", r.pane),
            });
            return Ok(if r.wait.as_ref().is_some_and(|w| w.timed_out) { EXIT_TIMEOUT } else { 0 });
        }
        AgentCmd::Read { agent, lines, source } => {
            let r = ctx.call::<AgentRead>(AgentReadParams { agent, lines, source: source.into() })?;
            ctx.show(&r, |r| r.text.clone());
        }
        AgentCmd::Wait { agent, until, timeout } => {
            let r = ctx.call::<AgentWait>(AgentWaitParams {
                agent,
                until: until.into_iter().map(Into::into).collect(),
                timeout_ms: timeout,
            })?;
            ctx.show(&r, render::wait);
            return Ok(if r.timed_out { EXIT_TIMEOUT } else { 0 });
        }
        AgentCmd::SendKeys { agent, keys } => {
            let r = ctx.call::<AgentSendKeys>(AgentSendKeysParams { agent, keys })?;
            ctx.show(&r, |_| String::new());
        }
        AgentCmd::Stop { agent, kill } => {
            let a = ctx.call::<AgentStop>(AgentStopParams { agent, kill })?;
            ctx.show(&a, |a| format!("{} {}", if kill { "closed" } else { "interrupted" }, a.name));
        }
        AgentCmd::Rename { agent, name } => {
            let a = ctx.call::<AgentRename>(AgentRenameParams { agent, name })?;
            ctx.show(&a, |a| format!("{} {}", a.name, a.pane));
        }
        AgentCmd::Explain { agent } => {
            let agent = agent.or_else(|| env_var(env::PANE)).ok_or_else(|| need("an agent or pane"))?;
            let e = ctx.call::<AgentExplainMethod>(AgentRef { agent })?;
            ctx.show(&e, render::explain);
        }
    }
    Ok(0)
}

fn status(ctx: &Ctx, command: StatusCmd) -> Outcome {
    // Reports come from agent hooks, which also fire when the agent runs
    // outside paddock. There they must do nothing: no daemon is started, and
    // with no pane to report for the command succeeds silently.
    let reportable = |pane: Option<String>| -> Option<(Client, String)> {
        let pane = pane_or_current(pane)?;
        Some((ctx.existing().ok()?, pane))
    };
    match command {
        StatusCmd::Set { state, pane, agent, message, ttl, until_input } => {
            let explicit = pane.is_some();
            match reportable(pane) {
                Some((mut client, pane)) => {
                    // Inside the pane it reports for, say who is asking: see
                    // `reporter_pid` in the protocol.
                    let inside = env_var(env::PANE).as_deref() == Some(pane.as_str());
                    let s = client.call::<PaneReportState>(&PaneReportStateParams {
                        pane: Some(pane),
                        state: state.into(),
                        agent,
                        message,
                        ttl_ms: ttl,
                        until_input,
                        reporter_pid: inside.then(std::process::id),
                    })?;
                    ctx.show(&s, |s| s.state.to_string());
                }
                None if explicit => return Err(not_running(ctx)),
                None => {}
            }
        }
        StatusCmd::Clear { pane } => {
            let explicit = pane.is_some();
            match reportable(pane) {
                Some((mut client, pane)) => {
                    let s = client.call::<PaneClearState>(&PaneClearStateParams { pane: Some(pane) })?;
                    ctx.show(&s, |s| s.state.to_string());
                }
                None if explicit => return Err(not_running(ctx)),
                None => {}
            }
        }
        StatusCmd::Emit { state, agent, message, ttl } => {
            // No socket involved: the daemon reads this from the pane's output.
            use std::io::Write;
            let sequence = osc::encode(state.into(), agent.as_deref(), message.as_deref(), ttl);
            let mut out = std::io::stdout();
            let _ = out.write_all(sequence.as_bytes());
            let _ = out.flush();
        }
        StatusCmd::Get { pane } => {
            let pane = pane_or_current(pane).ok_or_else(|| need("a pane"))?;
            let mut client = ctx.existing().map_err(|_| not_running(ctx))?;
            let p = client.call::<PaneGet>(&PaneRef { pane: Some(pane) })?;
            ctx.show(&p.state, |s| s.state.to_string());
        }
    }
    Ok(0)
}

fn layout(ctx: &Ctx, command: LayoutCmd) -> Outcome {
    match command {
        LayoutCmd::List => {
            let r = ctx.call::<LayoutList>(Empty {})?;
            ctx.show(&r, |r| r.layouts.join("\n"));
        }
        LayoutCmd::Save { name, workspace } => {
            let workspace = workspace_or_current(workspace).ok_or_else(|| need("a workspace"))?;
            let r = ctx.call::<LayoutSave>(LayoutSaveParams { workspace, name })?;
            ctx.show(&r, |r| r.path.clone());
        }
        LayoutCmd::Apply { name, workspace } => {
            let workspace = workspace_or_current(workspace).ok_or_else(|| need("a workspace"))?;
            let w = ctx.call::<LayoutApply>(LayoutApplyParams { workspace, name: Some(name), spec: None })?;
            ctx.show(&w, |w| render::tabs(&w.tabs));
        }
        LayoutCmd::Export { workspace } => {
            let workspace = workspace_or_current(workspace).ok_or_else(|| need("a workspace"))?;
            let spec = ctx.call::<LayoutExport>(LayoutExportParams { workspace })?;
            println!("{}", serde_json::to_string_pretty(&spec).unwrap_or_default());
        }
    }
    Ok(0)
}

fn config(ctx: &Ctx, command: ConfigCmd) -> Outcome {
    let dir = paddock_config::config_dir();
    match command {
        ConfigCmd::Path => println!("{}", dir.display()),
        ConfigCmd::Init => {
            let written = paddock_config::init_dir(&dir).map_err(ClientError::Io)?;
            if ctx.json {
                println!("{}", json!({ "dir": dir, "written": written }));
            } else if written.is_empty() {
                println!("{} is up to date", dir.display());
            } else {
                for path in written {
                    println!("wrote {}", path.display());
                }
            }
        }
        ConfigCmd::Check => {
            let loaded = paddock_config::load(&dir, None);
            if ctx.json {
                println!("{}", json!({ "dir": dir, "ok": loaded.warnings.is_empty(), "problems": loaded.warnings }));
            } else if loaded.warnings.is_empty() {
                println!("ok: {}", dir.display());
            } else {
                for warning in &loaded.warnings {
                    println!("{warning}");
                }
            }
            return Ok(if loaded.warnings.is_empty() { 0 } else { 1 });
        }
        ConfigCmd::Reload => match ctx.existing() {
            Ok(mut client) => {
                let r = client.call::<ServerReloadConfig>(&Empty {})?;
                ctx.show(&r, |r| {
                    if r.warnings.is_empty() {
                        "reloaded".to_string()
                    } else {
                        format!("reloaded with problems:\n{}", r.warnings.join("\n"))
                    }
                });
                return Ok(if r.warnings.is_empty() { 0 } else { 1 });
            }
            Err(_) => println!("the daemon is not running; the files will be read when it starts"),
        },
        ConfigCmd::Show { what } => {
            let loaded = paddock_config::load(&dir, None);
            let value = match what.as_deref() {
                None | Some("config") => serde_json::to_value(&loaded.config),
                Some("keybindings") => serde_json::to_value(&loaded.keybindings),
                Some("theme") => serde_json::to_value(&loaded.theme),
                Some("agents") => serde_json::to_value(&loaded.agents),
                Some("mods") => serde_json::to_value(&loaded.mods),
                Some("layouts") => serde_json::to_value(&loaded.layouts),
                Some(other) => {
                    eprintln!(
                        "agent-ctl: unknown section `{other}`: use config, keybindings, theme, agents, mods or layouts"
                    );
                    return Ok(1);
                }
            }
            .unwrap_or(Value::Null);
            println!("{}", serde_json::to_string_pretty(&value).unwrap_or_default());
        }
    }
    Ok(0)
}

fn events(ctx: &Ctx, topics: Vec<TopicArg>, panes: Vec<String>) -> Outcome {
    let client = ctx.client()?;
    let (_, stream) = client.subscribe(SubscribeParams {
        topics: topics.into_iter().map(Into::into).collect(),
        panes: (!panes.is_empty()).then_some(panes),
        ui: false,
    })?;
    for event in stream {
        let event = event?;
        if ctx.json {
            println!("{}", serde_json::to_string(&event).unwrap_or_default());
        } else {
            println!("{}", render::event(&event));
        }
        if matches!(event, Event::ServerShutdown {} | Event::EventsLost {}) {
            break;
        }
    }
    Ok(0)
}

fn api(ctx: &Ctx, command: ApiCmd) -> Outcome {
    match command {
        ApiCmd::Schema { markdown } => {
            if markdown {
                print!("{}", schema::markdown());
            } else {
                println!("{}", serde_json::to_string_pretty(&schema::openrpc()).unwrap_or_default());
            }
        }
        ApiCmd::Methods => {
            for name in METHOD_NAMES {
                println!("{name}");
            }
        }
        ApiCmd::Call { method, params } => {
            let params: Value = match params {
                Some(text) => serde_json::from_str(&text)
                    .map_err(|e| ClientError::Protocol(format!("params are not JSON: {e}")))?,
                None => json!({}),
            };
            let result = ctx.client()?.call_raw(&method, params)?;
            println!("{}", serde_json::to_string_pretty(&result).unwrap_or_default());
        }
    }
    Ok(0)
}
