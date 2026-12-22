//! JSON-RPC 2.0 envelope.
//!
//! Framing: one JSON object per line (newline-delimited), UTF-8, over a Unix
//! domain socket or a Windows named pipe. A request without an `id` is a
//! notification and gets no response. Batches are not supported.

use schemars::JsonSchema;
use serde::{Deserialize, Serialize};
use serde_json::Value;

pub const JSONRPC_VERSION: &str = "2.0";

/// Method name used for server-to-client notifications that carry an
/// [`Event`](crate::Event) in `params`.
pub const EVENT_METHOD: &str = "event";

#[derive(Serialize, Deserialize, Debug, Clone)]
pub struct Request {
    pub jsonrpc: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub id: Option<Value>,
    pub method: String,
    #[serde(default, skip_serializing_if = "Value::is_null")]
    pub params: Value,
}

impl Request {
    pub fn new(id: impl Into<Value>, method: &str, params: Value) -> Self {
        Request { jsonrpc: JSONRPC_VERSION.into(), id: Some(id.into()), method: method.into(), params }
    }

    pub fn notification(method: &str, params: Value) -> Self {
        Request { jsonrpc: JSONRPC_VERSION.into(), id: None, method: method.into(), params }
    }
}

#[derive(Serialize, Deserialize, Debug, Clone)]
pub struct Response {
    pub jsonrpc: String,
    pub id: Value,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub result: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<RpcError>,
}

impl Response {
    pub fn ok(id: Value, result: Value) -> Self {
        Response { jsonrpc: JSONRPC_VERSION.into(), id, result: Some(result), error: None }
    }

    pub fn err(id: Value, error: RpcError) -> Self {
        Response { jsonrpc: JSONRPC_VERSION.into(), id, result: None, error: Some(error) }
    }
}

/// A line read from the socket is either a response to an earlier request or
/// a notification pushed by the daemon.
#[derive(Deserialize, Debug, Clone)]
#[serde(untagged)]
pub enum Incoming {
    Response(Response),
    Notification(Request),
}

#[derive(Serialize, Deserialize, Debug, Clone, JsonSchema)]
pub struct RpcError {
    /// Numeric JSON-RPC error code, see [`ErrorKind`].
    pub code: i32,
    pub message: String,
    /// `{"kind": "<ErrorKind>"}` plus optional detail.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub data: Option<Value>,
}

impl RpcError {
    pub fn new(kind: ErrorKind, message: impl Into<String>) -> Self {
        RpcError {
            code: kind.code(),
            message: message.into(),
            data: Some(serde_json::json!({ "kind": kind })),
        }
    }

    pub fn kind(&self) -> Option<ErrorKind> {
        ErrorKind::from_code(self.code)
    }

    pub fn not_found(what: &str, id: &str) -> Self {
        Self::new(ErrorKind::NotFound, format!("{what} not found: {id}"))
    }

    pub fn invalid_params(message: impl Into<String>) -> Self {
        Self::new(ErrorKind::InvalidParams, message)
    }

    pub fn invalid_state(message: impl Into<String>) -> Self {
        Self::new(ErrorKind::InvalidState, message)
    }

    pub fn internal(message: impl Into<String>) -> Self {
        Self::new(ErrorKind::Internal, message)
    }
}

impl std::fmt::Display for RpcError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self.kind() {
            Some(kind) => write!(f, "{} ({})", self.message, kind.as_str()),
            None => write!(f, "{} (code {})", self.message, self.code),
        }
    }
}

impl std::error::Error for RpcError {}

/// Error codes. The first five are the standard JSON-RPC ones; the rest are
/// application errors in the range JSON-RPC reserves for servers.
#[derive(Serialize, Deserialize, Debug, Clone, Copy, PartialEq, Eq, JsonSchema)]
#[serde(rename_all = "snake_case")]
pub enum ErrorKind {
    /// -32700: the line was not valid JSON.
    ParseError,
    /// -32600: not a JSON-RPC 2.0 request object.
    InvalidRequest,
    /// -32601
    MethodNotFound,
    /// -32602
    InvalidParams,
    /// -32603
    Internal,
    /// -32001: no session, workspace, tab, pane or agent with that id or name.
    NotFound,
    /// -32002: the name is taken.
    AlreadyExists,
    /// -32003: the agent is waiting for a permission or an answer, so a
    /// prompt was not injected. Pass `force` to inject anyway.
    AgentBlocked,
    /// -32004: the pane's process has exited.
    PaneDead,
    /// -32005: a `git` command failed; the message carries its stderr.
    Git,
    /// -32006: the target is in the wrong state for this call, for example
    /// `agent.start` on a pane whose shell is busy.
    InvalidState,
    /// -32007: the subscriber fell behind and its event stream was closed.
    EventsLost,
    /// -32008: not available on this platform.
    Unsupported,
}

impl ErrorKind {
    pub const ALL: &'static [ErrorKind] = &[
        ErrorKind::ParseError,
        ErrorKind::InvalidRequest,
        ErrorKind::MethodNotFound,
        ErrorKind::InvalidParams,
        ErrorKind::Internal,
        ErrorKind::NotFound,
        ErrorKind::AlreadyExists,
        ErrorKind::AgentBlocked,
        ErrorKind::PaneDead,
        ErrorKind::Git,
        ErrorKind::InvalidState,
        ErrorKind::EventsLost,
        ErrorKind::Unsupported,
    ];

    pub fn code(self) -> i32 {
        match self {
            ErrorKind::ParseError => -32700,
            ErrorKind::InvalidRequest => -32600,
            ErrorKind::MethodNotFound => -32601,
            ErrorKind::InvalidParams => -32602,
            ErrorKind::Internal => -32603,
            ErrorKind::NotFound => -32001,
            ErrorKind::AlreadyExists => -32002,
            ErrorKind::AgentBlocked => -32003,
            ErrorKind::PaneDead => -32004,
            ErrorKind::Git => -32005,
            ErrorKind::InvalidState => -32006,
            ErrorKind::EventsLost => -32007,
            ErrorKind::Unsupported => -32008,
        }
    }

    pub fn from_code(code: i32) -> Option<Self> {
        Self::ALL.iter().copied().find(|k| k.code() == code)
    }

    pub fn as_str(self) -> &'static str {
        match self {
            ErrorKind::ParseError => "parse_error",
            ErrorKind::InvalidRequest => "invalid_request",
            ErrorKind::MethodNotFound => "method_not_found",
            ErrorKind::InvalidParams => "invalid_params",
            ErrorKind::Internal => "internal",
            ErrorKind::NotFound => "not_found",
            ErrorKind::AlreadyExists => "already_exists",
            ErrorKind::AgentBlocked => "agent_blocked",
            ErrorKind::PaneDead => "pane_dead",
            ErrorKind::Git => "git",
            ErrorKind::InvalidState => "invalid_state",
            ErrorKind::EventsLost => "events_lost",
            ErrorKind::Unsupported => "unsupported",
        }
    }
}
