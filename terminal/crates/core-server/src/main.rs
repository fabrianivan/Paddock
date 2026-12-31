//! `core-server`: the paddock daemon.
//!
//! It owns every pseudo-terminal and every process started in one, keeps the
//! session > workspace > tab > pane hierarchy, watches what each agent is
//! doing, and serves all of it over a local JSON-RPC socket. It has no user
//! interface: the UI and the CLI are clients, and starting or stopping them
//! never touches a running agent.

mod core;
mod detect;
mod git;
mod handlers;
mod hooks;
mod hub;
mod pane;
mod persist;
mod procinfo;
mod reflow;
mod server;
mod shared;

use clap::Parser;
use paddock_client::transport;
use paddock_proto::{env, Event};
use shared::Shared;
use std::path::PathBuf;
use std::sync::atomic::Ordering;
use std::sync::mpsc::channel;
use std::sync::Arc;
use std::time::Duration;

#[derive(Parser)]
#[command(name = "core-server", version, about = "The paddock daemon: owns the terminals, serves the socket")]
struct Args {
    /// Socket to listen on (Windows: a named pipe such as \\.\pipe\paddock).
    #[arg(long)]
    socket: Option<String>,

    /// Config directory. Defaults to ~/.config/paddock.
    #[arg(long, value_name = "DIR")]
    config_dir: Option<PathBuf>,

    /// Start in the background and return once the socket answers.
    #[arg(long)]
    detach: bool,
}

fn main() {
    let args = Args::parse();
    let socket = args.socket.clone().unwrap_or_else(paddock_config::socket_path);
    if let Some(dir) = &args.config_dir {
        std::env::set_var(env::CONFIG_DIR, dir);
    }

    if args.detach {
        match paddock_client::daemon::connect_or_start(&socket) {
            Ok(_) => {
                println!("{socket}");
                return;
            }
            Err(e) => {
                eprintln!("core-server: {e}");
                std::process::exit(1);
            }
        }
    }

    // A daemon started from inside a pane must not believe it is that pane.
    for var in [env::PANE, env::TAB, env::WORKSPACE, env::SESSION, env::INSIDE, env::SOCKET] {
        std::env::remove_var(var);
    }

    #[cfg(unix)]
    let signals = block_signals();

    let config_dir = paddock_config::config_dir();
    if let Err(e) = paddock_config::init_dir(&config_dir) {
        eprintln!("core-server: cannot prepare {}: {e}", config_dir.display());
    }
    let loaded = paddock_config::load(&config_dir, None);
    for warning in &loaded.warnings {
        eprintln!("config: {warning}");
    }

    let listener = match transport::listen(&socket) {
        Ok(listener) => listener,
        Err(e) => {
            eprintln!("core-server: {e}");
            std::process::exit(if e.kind() == std::io::ErrorKind::AddrInUse { 2 } else { 1 });
        }
    };

    let state_dir = paddock_config::state_dir();
    let _ = std::fs::create_dir_all(&state_dir);
    let _ = std::fs::write(state_dir.join("core-server.pid"), format!("{}\n", std::process::id()));

    let (engine_tx, engine_rx) = channel();
    let (hooks_tx, hooks_rx) = channel();
    let shared = Arc::new(Shared::new(loaded, socket.clone(), state_dir, engine_tx, hooks_tx));

    {
        let shared = shared.clone();
        std::thread::Builder::new()
            .name("detect".into())
            .spawn(move || detect::run(shared, engine_rx))
            .expect("start the detection thread");
    }
    {
        let shared = shared.clone();
        std::thread::Builder::new()
            .name("hooks".into())
            .spawn(move || hooks::run_loop(shared, hooks_rx))
            .expect("start the hooks thread");
    }
    #[cfg(unix)]
    {
        let shared = shared.clone();
        std::thread::Builder::new()
            .name("signals".into())
            .spawn(move || wait_for_signal(signals, shared))
            .expect("start the signal thread");
    }

    eprintln!(
        "core-server {} (pid {}) listening on {socket}, config in {}",
        env!("CARGO_PKG_VERSION"),
        std::process::id(),
        config_dir.display()
    );

    // Reopen what was open when the daemon last stopped. Clients that
    // connect meanwhile wait in the socket's queue and then see the result.
    persist::restore(&shared);
    {
        let (persist_tx, persist_rx) = channel();
        shared.set_persist(persist_tx);
        let shared = shared.clone();
        std::thread::Builder::new()
            .name("persist".into())
            .spawn(move || persist::run(shared, persist_rx))
            .expect("start the saving thread");
    }
    persist::save_now(&shared);

    server::serve(shared, listener);
}

/// Ends every pane, removes the socket and exits.
pub fn stop(shared: &Arc<Shared>, code: i32) -> ! {
    // Save the arrangement while the panes are still there. From here on
    // the saving thread stays quiet, so the panes closing below are not
    // mistaken for the user closing them.
    if shared.forget_on_stop.load(Ordering::Relaxed) {
        shared.shutting_down.store(true, Ordering::Relaxed);
        persist::forget(shared);
    } else {
        persist::save_now(shared);
        shared.shutting_down.store(true, Ordering::Relaxed);
    }
    shared.emit(Event::ServerShutdown {});
    let panes: Vec<_> = shared.core.lock().unwrap().panes.values().cloned().collect();
    for pane in &panes {
        pane.close();
    }
    // Let subscribers read the shutdown event and children act on SIGHUP.
    std::thread::sleep(Duration::from_millis(if panes.is_empty() { 50 } else { 300 }));
    transport::cleanup(&shared.socket);
    let _ = std::fs::remove_file(shared.state_dir.join("core-server.pid"));
    eprintln!("core-server stopped");
    std::process::exit(code);
}

/// Blocks the termination signals on this thread. Threads started later
/// inherit the mask, so the signals reach only the thread that waits for
/// them. Child processes get a clean mask from the PTY layer.
#[cfg(unix)]
fn block_signals() -> libc::sigset_t {
    // SAFETY: plain libc calls on a zero-initialised signal set.
    unsafe {
        let mut set: libc::sigset_t = std::mem::zeroed();
        libc::sigemptyset(&mut set);
        libc::sigaddset(&mut set, libc::SIGTERM);
        libc::sigaddset(&mut set, libc::SIGINT);
        libc::sigaddset(&mut set, libc::SIGHUP);
        libc::pthread_sigmask(libc::SIG_BLOCK, &set, std::ptr::null_mut());
        set
    }
}

#[cfg(unix)]
fn wait_for_signal(set: libc::sigset_t, shared: Arc<Shared>) {
    let mut signal: libc::c_int = 0;
    // SAFETY: `set` was initialised by `block_signals`.
    let rc = unsafe { libc::sigwait(&set, &mut signal) };
    if rc == 0 {
        eprintln!("core-server: signal {signal}, stopping");
        stop(&shared, 0);
    }
}
