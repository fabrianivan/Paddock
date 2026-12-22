//! Where things live.

use paddock_proto::{env, APP_NAME};
use std::path::{Path, PathBuf};

fn home() -> PathBuf {
    dirs::home_dir().unwrap_or_else(|| PathBuf::from("."))
}

/// `$PADDOCK_CONFIG_DIR`, else `~/.config/paddock` (Windows: `%APPDATA%\paddock`).
pub fn config_dir() -> PathBuf {
    if let Some(dir) = std::env::var_os(env::CONFIG_DIR).filter(|v| !v.is_empty()) {
        return PathBuf::from(dir);
    }
    if cfg!(windows) {
        dirs::config_dir().unwrap_or_else(home).join(APP_NAME)
    } else {
        home().join(".config").join(APP_NAME)
    }
}

/// `$PADDOCK_STATE_DIR`, else `~/.local/state/paddock`
/// (Windows: `%LOCALAPPDATA%\paddock`). Holds the daemon's log and pid file.
pub fn state_dir() -> PathBuf {
    if let Some(dir) = std::env::var_os(env::STATE_DIR).filter(|v| !v.is_empty()) {
        return PathBuf::from(dir);
    }
    if cfg!(windows) {
        dirs::data_local_dir().unwrap_or_else(home).join(APP_NAME)
    } else {
        home().join(".local").join("state").join(APP_NAME)
    }
}

/// The daemon's socket.
///
/// * `$PADDOCK_SOCKET` if set (the daemon sets it inside every pane).
/// * Unix: `$XDG_RUNTIME_DIR/paddock/core-server.sock`, else
///   `/tmp/paddock-<uid>/core-server.sock`.
/// * Windows: the named pipe `\\.\pipe\paddock-core-server-<user>`.
pub fn socket_path() -> String {
    if let Some(path) = std::env::var_os(env::SOCKET).filter(|v| !v.is_empty()) {
        return path.to_string_lossy().into_owned();
    }
    default_socket_path()
}

#[cfg(unix)]
pub fn default_socket_path() -> String {
    let dir = match std::env::var_os("XDG_RUNTIME_DIR").filter(|v| !v.is_empty()) {
        Some(runtime) => PathBuf::from(runtime).join(APP_NAME),
        None => {
            // SAFETY: getuid has no failure mode and touches no memory.
            let uid = unsafe { libc::getuid() };
            std::env::temp_dir().join(format!("{APP_NAME}-{uid}"))
        }
    };
    dir.join("core-server.sock").to_string_lossy().into_owned()
}

#[cfg(windows)]
pub fn default_socket_path() -> String {
    let user = std::env::var("USERNAME").unwrap_or_else(|_| "user".into());
    let user: String = user.chars().filter(|c| c.is_alphanumeric() || *c == '-' || *c == '_').collect();
    format!(r"\\.\pipe\{APP_NAME}-core-server-{user}")
}

/// Expands a leading `~` or `~/`.
pub fn expand_tilde(path: &str) -> PathBuf {
    if path == "~" {
        home()
    } else if let Some(rest) = path.strip_prefix("~/").or_else(|| path.strip_prefix("~\\")) {
        home().join(rest)
    } else {
        PathBuf::from(path)
    }
}

/// Shortens the home directory to `~` for display.
pub fn display_path(path: &Path) -> String {
    let home = home();
    match path.strip_prefix(&home) {
        Ok(rest) if rest.as_os_str().is_empty() => "~".into(),
        Ok(rest) => format!("~/{}", rest.display()),
        Err(_) => path.display().to_string(),
    }
}

/// The user's shell: `$SHELL`, else `/bin/sh` (Windows: `%COMSPEC%`, else `cmd.exe`).
pub fn default_shell() -> String {
    if cfg!(windows) {
        std::env::var("COMSPEC").unwrap_or_else(|_| "cmd.exe".into())
    } else {
        std::env::var("SHELL").ok().filter(|s| !s.is_empty()).unwrap_or_else(|| "/bin/sh".into())
    }
}
