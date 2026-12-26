//! Starting the daemon on demand.

use crate::Client;
use std::io;
use std::path::PathBuf;
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

/// Name of the daemon's executable.
pub const DAEMON_BIN: &str = "core-server";

/// Finds `core-server`: next to the running executable first, then on PATH.
pub fn daemon_binary() -> PathBuf {
    let file = if cfg!(windows) { format!("{DAEMON_BIN}.exe") } else { DAEMON_BIN.to_string() };
    if let Ok(exe) = std::env::current_exe() {
        if let Some(dir) = exe.parent() {
            let candidate = dir.join(&file);
            if candidate.is_file() {
                return candidate;
            }
        }
    }
    PathBuf::from(file)
}

/// Connects to the daemon, starting it in the background first if nothing
/// answers on `socket`.
pub fn connect_or_start(socket: &str) -> io::Result<Client> {
    if let Ok(client) = Client::connect(socket) {
        return Ok(client);
    }
    spawn_detached(socket)?;
    let deadline = Instant::now() + Duration::from_secs(10);
    loop {
        match Client::connect(socket) {
            Ok(client) => return Ok(client),
            Err(e) if Instant::now() >= deadline => {
                return Err(io::Error::new(
                    e.kind(),
                    format!(
                        "started {} but it did not come up on {socket}: {e}. See {}",
                        DAEMON_BIN,
                        log_path().display()
                    ),
                ));
            }
            Err(_) => std::thread::sleep(Duration::from_millis(40)),
        }
    }
}

pub fn log_path() -> PathBuf {
    paddock_config::state_dir().join("core-server.log")
}

/// Launches `core-server` so that it outlives this process and its terminal:
/// its own session (no controlling terminal, so no SIGHUP when the terminal
/// closes), stdin closed, output appended to the log file.
pub fn spawn_detached(socket: &str) -> io::Result<()> {
    let state = paddock_config::state_dir();
    std::fs::create_dir_all(&state)?;
    let log = std::fs::OpenOptions::new().create(true).append(true).open(log_path())?;
    let mut command = Command::new(daemon_binary());
    command.arg("--socket").arg(socket).stdin(Stdio::null()).stdout(log.try_clone()?).stderr(log);
    // The daemon must not think it lives inside a pane.
    for var in [
        paddock_proto::env::PANE,
        paddock_proto::env::TAB,
        paddock_proto::env::WORKSPACE,
        paddock_proto::env::SESSION,
        paddock_proto::env::INSIDE,
    ] {
        command.env_remove(var);
    }
    detach(&mut command);
    command.spawn().map(|_| ()).map_err(|e| {
        let hint = if e.kind() == io::ErrorKind::NotFound {
            ". The daemon binary must sit next to this program or be on PATH; `cargo build --release` builds all three"
        } else {
            ""
        };
        io::Error::new(e.kind(), format!("cannot start {}: {e}{hint}", daemon_binary().display()))
    })
}

#[cfg(unix)]
fn detach(command: &mut Command) {
    use std::os::unix::process::CommandExt;
    // SAFETY: setsid is async-signal-safe and is the only thing done between
    // fork and exec.
    unsafe {
        command.pre_exec(|| {
            if libc::setsid() == -1 {
                return Err(io::Error::last_os_error());
            }
            Ok(())
        });
    }
}

#[cfg(windows)]
fn detach(command: &mut Command) {
    use std::os::windows::process::CommandExt;
    const DETACHED_PROCESS: u32 = 0x0000_0008;
    const CREATE_NEW_PROCESS_GROUP: u32 = 0x0000_0200;
    command.creation_flags(DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP);
}
