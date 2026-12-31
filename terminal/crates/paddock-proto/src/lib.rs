//! Wire schema for paddock.
//!
//! Everything that crosses the local socket is defined here: the JSON-RPC 2.0
//! envelope, the four-tier hierarchy (session > workspace > tab > pane), the
//! agent state model, every method with its parameter and result types, and
//! the events pushed to subscribers.
//!
//! The daemon (`core-server`), the CLI (`agent-ctl`) and the UI (`paddock`)
//! all depend on this crate, so the three cannot drift apart. The same types
//! generate `schema/openrpc.json`.

pub mod events;
pub mod keys;
pub mod methods;
pub mod model;
pub mod osc;
pub mod rpc;
pub mod schema;

pub use events::*;
pub use methods::*;
pub use model::*;
pub use rpc::*;

/// Name of the application. The config directory, socket name and environment
/// variable prefix are all derived from it.
pub const APP_NAME: &str = "paddock";

/// Bumped when a change to the wire schema is not backwards compatible.
pub const PROTOCOL_VERSION: u32 = 1;

/// Environment variables the daemon sets inside every pane, so that an agent
/// running there can find the socket and knows where it is in the hierarchy.
pub mod env {
    /// Path of the daemon socket (or pipe name on Windows).
    pub const SOCKET: &str = "PADDOCK_SOCKET";
    /// Set to `1` inside every managed pane.
    pub const INSIDE: &str = "PADDOCK";
    pub const PANE: &str = "PADDOCK_PANE_ID";
    pub const TAB: &str = "PADDOCK_TAB_ID";
    pub const WORKSPACE: &str = "PADDOCK_WORKSPACE_ID";
    pub const SESSION: &str = "PADDOCK_SESSION_ID";
    /// Optional: set by a wrapper script to tell the daemon which agent kind
    /// runs in the pane when the process name does not give it away.
    pub const AGENT: &str = "PADDOCK_AGENT";
    /// Path of the `agent-ctl` that belongs to the daemon, set in every pane.
    /// Agent hooks run it, so they need no `PATH` entry.
    pub const CTL: &str = "PADDOCK_CTL";
    /// Overrides the config directory (default `~/.config/paddock`).
    pub const CONFIG_DIR: &str = "PADDOCK_CONFIG_DIR";
    /// Overrides the directory for runtime state (log, saved layout).
    pub const STATE_DIR: &str = "PADDOCK_STATE_DIR";
}

/// Milliseconds since the Unix epoch.
pub fn now_ms() -> u64 {
    std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map(|d| d.as_millis() as u64).unwrap_or(0)
}
