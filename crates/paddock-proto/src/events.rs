//! Events pushed to connections that called `events.subscribe`.
//!
//! Each one travels as a JSON-RPC notification:
//! `{"jsonrpc":"2.0","method":"event","params":{"type":"pane.state_changed",...}}`
//!
//! Events tell a client that something changed; they are not a replayable
//! log. A subscriber that falls too far behind gets `events.lost` and its
//! stream is closed. It should reconnect and call `tree.get`.

use crate::methods::Topic;
use crate::model::*;
use schemars::JsonSchema;
use serde::{Deserialize, Serialize};

#[derive(Serialize, Deserialize, JsonSchema, Debug, Clone)]
#[serde(tag = "type")]
pub enum Event {
    /// Something in the hierarchy changed: fetch `tree.get` again.
    #[serde(rename = "tree.changed")]
    TreeChanged { rev: u64, reason: String },

    #[serde(rename = "focus.changed")]
    FocusChanged { focus: Focus },

    #[serde(rename = "pane.created")]
    PaneCreated { pane: String, tab: String, workspace: String, session: String },

    #[serde(rename = "pane.closed")]
    PaneClosed { pane: String, tab: String, workspace: String, session: String },

    /// The pane's process ended. The pane stays until it is closed.
    #[serde(rename = "pane.exited")]
    PaneExited {
        pane: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        exit_code: Option<i32>,
    },

    #[serde(rename = "pane.resized")]
    PaneResized { pane: String, rows: u16, cols: u16 },

    /// Bytes the pane's program wrote, base64-encoded. `seq` increases by one
    /// per event for each pane.
    #[serde(rename = "pane.output")]
    PaneOutput { pane: String, seq: u64, data: String },

    #[serde(rename = "pane.state_changed")]
    PaneStateChanged {
        pane: String,
        tab: String,
        workspace: String,
        session: String,
        /// Name of the agent in the pane, if it has one.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        agent: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        kind: Option<String>,
        old: AgentState,
        new: StateInfo,
    },

    /// Foreground process inspection recognised an agent CLI in a pane.
    #[serde(rename = "agent.detected")]
    AgentDetected {
        pane: String,
        kind: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        name: Option<String>,
    },

    /// The agent's process left the pane's foreground.
    #[serde(rename = "agent.exited")]
    AgentExited {
        pane: String,
        kind: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        name: Option<String>,
    },

    #[serde(rename = "config.reloaded")]
    ConfigReloaded { warnings: Vec<String> },

    /// This subscriber fell behind; the stream ends after this event.
    #[serde(rename = "events.lost")]
    EventsLost {},

    /// The daemon is stopping.
    #[serde(rename = "server.shutdown")]
    ServerShutdown {},
}

impl Event {
    /// The topic a subscriber needs to receive this event. `None` means it
    /// goes to every subscriber.
    pub fn topic(&self) -> Option<Topic> {
        match self {
            Event::TreeChanged { .. }
            | Event::FocusChanged { .. }
            | Event::PaneCreated { .. }
            | Event::PaneClosed { .. }
            | Event::PaneExited { .. }
            | Event::ConfigReloaded { .. } => Some(Topic::Tree),
            Event::PaneStateChanged { .. } | Event::AgentDetected { .. } | Event::AgentExited { .. } => {
                Some(Topic::State)
            }
            Event::PaneOutput { .. } | Event::PaneResized { .. } => Some(Topic::Output),
            Event::EventsLost {} | Event::ServerShutdown {} => None,
        }
    }

    /// The pane the event is about, used for the `panes` subscription filter.
    pub fn pane(&self) -> Option<&str> {
        match self {
            Event::PaneOutput { pane, .. }
            | Event::PaneResized { pane, .. }
            | Event::PaneStateChanged { pane, .. }
            | Event::AgentDetected { pane, .. }
            | Event::AgentExited { pane, .. } => Some(pane),
            _ => None,
        }
    }

    pub fn type_name(&self) -> &'static str {
        match self {
            Event::TreeChanged { .. } => "tree.changed",
            Event::FocusChanged { .. } => "focus.changed",
            Event::PaneCreated { .. } => "pane.created",
            Event::PaneClosed { .. } => "pane.closed",
            Event::PaneExited { .. } => "pane.exited",
            Event::PaneResized { .. } => "pane.resized",
            Event::PaneOutput { .. } => "pane.output",
            Event::PaneStateChanged { .. } => "pane.state_changed",
            Event::AgentDetected { .. } => "agent.detected",
            Event::AgentExited { .. } => "agent.exited",
            Event::ConfigReloaded { .. } => "config.reloaded",
            Event::EventsLost {} => "events.lost",
            Event::ServerShutdown {} => "server.shutdown",
        }
    }
}
