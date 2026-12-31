//! `paddock`: the terminal UI.
//!
//! A sidebar lists workspaces, tabs and panes with live status badges; the
//! rest of the screen shows the focused tab's panes as split terminals.
//! Leaving the UI (prefix q) leaves everything running in the daemon, and
//! starting it again picks up exactly where things are.

mod app;
mod geometry;
mod input;
mod jobs;
mod notify;
mod select;
mod theme;
mod ui;
mod view;

use app::{App, AppEvent};
use clap::Parser;
use paddock_client::{daemon, Client};
use paddock_proto::*;
use ratatui::crossterm::event::{
    DisableBracketedPaste, DisableFocusChange, DisableMouseCapture, EnableBracketedPaste, EnableFocusChange,
    EnableMouseCapture,
};
use ratatui::crossterm::execute;
use ratatui::layout::Rect;
use ratatui::DefaultTerminal;
use std::io;
use std::process::ExitCode;
use std::sync::mpsc::{channel, Receiver, RecvTimeoutError};
use std::time::Duration;

#[derive(Parser)]
#[command(name = "paddock", version, about = "Workspaces, terminals and jobs for coding agents", after_help = jobs::HELP)]
struct Args {
    /// Project directory to open, or to bring to the front if it is open
    dir: Option<String>,

    /// Daemon socket. Defaults to $PADDOCK_SOCKET, then the per-user default.
    #[arg(long, value_name = "PATH")]
    socket: Option<String>,

    /// Allow starting the UI inside one of its own panes
    #[arg(long)]
    allow_nested: bool,
}

fn main() -> ExitCode {
    if jobs::requested() {
        return jobs::run();
    }
    let args = Args::parse();
    if std::env::var_os(env::PANE).is_some() && !args.allow_nested {
        eprintln!("paddock: this shell is already inside a paddock pane. Use agent-ctl here, or pass --allow-nested.");
        return ExitCode::from(1);
    }
    match start(args) {
        Ok(farewell) => {
            if let Some(text) = farewell {
                println!("{text}");
            }
            ExitCode::SUCCESS
        }
        Err(e) => {
            eprintln!("paddock: {e}");
            ExitCode::from(1)
        }
    }
}

fn start(args: Args) -> Result<Option<String>, Box<dyn std::error::Error>> {
    let socket = args.socket.unwrap_or_else(paddock_config::socket_path);
    // Commands the UI runs for key bindings and sidebar sections find the
    // daemon through this, whichever way the socket was chosen.
    std::env::set_var(paddock_proto::env::SOCKET, &socket);
    let mut client = daemon::connect_or_start(&socket)?;
    open_workspace(&mut client, args.dir.as_deref())?;

    // A second connection carries the event stream, so requests on the
    // first never have to wait behind terminal output.
    let (_, mut stream) = Client::connect(&socket)?.subscribe(SubscribeParams {
        topics: vec![Topic::Tree, Topic::State, Topic::Output],
        panes: None,
        ui: true,
    })?;

    let (tx, rx) = channel();
    let events_tx = tx.clone();
    std::thread::spawn(move || loop {
        let event = match stream.next_event() {
            Ok(Some(event)) => AppEvent::Daemon(event),
            Ok(None) => AppEvent::Disconnected("the daemon closed the connection".into()),
            Err(e) => AppEvent::Disconnected(e.to_string()),
        };
        let last = matches!(event, AppEvent::Disconnected(_));
        if events_tx.send(event).is_err() || last {
            return;
        }
    });
    let input_tx = tx.clone();
    std::thread::spawn(move || loop {
        match ratatui::crossterm::event::read() {
            Ok(event) => {
                if input_tx.send(AppEvent::Term(event)).is_err() {
                    return;
                }
            }
            Err(_) => return,
        }
    });

    let cfg = paddock_config::load(&paddock_config::config_dir(), None);
    let mouse = cfg.config.ui.mouse;
    let outdated = daemon_is_older(&mut client);
    let mut app = App::new(client, cfg);
    if outdated {
        app.error("the running daemon is from an older build; stop it (prefix D) and start paddock again");
    }
    {
        let mods = app.mods.clone();
        std::thread::spawn(move || app::run_mod_sections(mods, tx));
    }

    let mut terminal = ratatui::try_init()?;
    let _ = execute!(io::stdout(), EnableBracketedPaste, EnableFocusChange);
    if mouse {
        let _ = execute!(io::stdout(), EnableMouseCapture);
    }
    let result = run(&mut terminal, &mut app, &rx);
    let _ = execute!(io::stdout(), DisableMouseCapture, DisableBracketedPaste, DisableFocusChange);
    ratatui::restore();
    result?;
    Ok(app.quit.take())
}

/// Whether the daemon was started before the `core-server` now on disk was
/// built. It keeps running through an update, and then lacks what is new.
fn daemon_is_older(client: &mut Client) -> bool {
    let Ok(info) = client.call::<ServerInfoMethod>(&Empty {}) else { return false };
    let built = std::fs::metadata(daemon::daemon_binary()).and_then(|m| m.modified()).ok();
    built
        .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok())
        .is_some_and(|t| t.as_millis() as u64 > info.started_at_ms)
}

/// With a directory: open a workspace on it, or focus the one already open
/// there. Without: make sure there is something to show.
fn open_workspace(client: &mut Client, dir: Option<&str>) -> Result<(), Box<dyn std::error::Error>> {
    let tree = client.call::<TreeGet>(&Empty {})?;
    let wanted = match dir {
        Some(dir) => Some(std::path::Path::new(dir).canonicalize()?),
        None if tree.workspaces().next().is_none() => Some(std::env::current_dir()?),
        None => None,
    };
    let Some(path) = wanted else { return Ok(()) };
    let path = path.to_string_lossy().into_owned();
    match tree.workspaces().find(|w| w.path == path) {
        Some(existing) => {
            client.call::<FocusSet>(&FocusParams {
                session: None,
                workspace: Some(existing.id.clone()),
                tab: None,
                pane: None,
            })?;
        }
        None => {
            client.call::<WorkspaceCreate>(&WorkspaceCreateParams {
                path: Some(path),
                focus: true,
                ..Default::default()
            })?;
        }
    }
    Ok(())
}

fn handle(app: &mut App, event: AppEvent) {
    match event {
        AppEvent::Term(event) => app.on_term_event(event),
        AppEvent::Daemon(event) => app.on_daemon_event(event),
        AppEvent::Disconnected(why) => {
            if app.quit.is_none() {
                app.quit = Some(format!("lost the daemon: {why}"));
            }
        }
        AppEvent::Redraw => app.dirty = true,
    }
}

fn run(terminal: &mut DefaultTerminal, app: &mut App, events: &Receiver<AppEvent>) -> io::Result<()> {
    loop {
        app.refresh_tree();
        let size = terminal.size()?;
        ui::layout(app, Rect::new(0, 0, size.width, size.height));
        app.sync_panes();
        if app.dirty {
            app.dirty = false;
            terminal.draw(|frame| ui::draw(app, frame))?;
        }
        if app.quit.is_some() {
            return Ok(());
        }
        match events.recv_timeout(Duration::from_millis(200)) {
            Ok(event) => {
                handle(app, event);
                // Take whatever else is queued before drawing once.
                for _ in 0..5000 {
                    match events.try_recv() {
                        Ok(event) => handle(app, event),
                        Err(_) => break,
                    }
                }
            }
            Err(RecvTimeoutError::Timeout) => {}
            Err(RecvTimeoutError::Disconnected) => return Ok(()),
        }
        app.periodic();
    }
}
