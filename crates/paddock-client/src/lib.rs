//! How programs reach the daemon.
//!
//! * [`transport`]: the local socket itself. A Unix domain socket on Unix, a
//!   named pipe on Windows, behind one `connect` and one `listen`.
//! * [`Client`]: a blocking JSON-RPC client typed by the method table in
//!   `paddock-proto`.
//! * [`daemon`]: starting `core-server` in the background when it is not
//!   running yet.

pub mod daemon;
pub mod transport;

use paddock_proto::{
    Event, EventsSubscribe, Incoming, Method, Request, RpcError, SubscribeParams, SubscribeResult,
    EVENT_METHOD,
};
use serde_json::Value;
use std::io::{self, BufRead, BufReader, Write};
use transport::Conn;

#[derive(Debug)]
pub enum ClientError {
    /// The socket could not be reached or broke.
    Io(io::Error),
    /// The daemon answered with an error.
    Rpc(RpcError),
    /// The daemon sent something that is not valid JSON-RPC.
    Protocol(String),
}

impl std::fmt::Display for ClientError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            ClientError::Io(e) => write!(f, "cannot talk to the daemon: {e}"),
            ClientError::Rpc(e) => write!(f, "{e}"),
            ClientError::Protocol(e) => write!(f, "unexpected reply from the daemon: {e}"),
        }
    }
}

impl std::error::Error for ClientError {}

impl From<io::Error> for ClientError {
    fn from(e: io::Error) -> Self {
        ClientError::Io(e)
    }
}

impl From<RpcError> for ClientError {
    fn from(e: RpcError) -> Self {
        ClientError::Rpc(e)
    }
}

/// A blocking connection to the daemon: one request at a time.
pub struct Client {
    reader: BufReader<Conn>,
    writer: Conn,
    next_id: u64,
    socket: String,
}

impl Client {
    /// Connects to the daemon at `socket`. Fails if it is not running.
    pub fn connect(socket: &str) -> io::Result<Client> {
        let conn = transport::connect(socket)?;
        Ok(Client { reader: BufReader::new(conn.clone()), writer: conn, next_id: 1, socket: socket.to_string() })
    }

    pub fn socket(&self) -> &str {
        &self.socket
    }

    /// Calls a method from the method table.
    pub fn call<M: Method>(&mut self, params: &M::Params) -> Result<M::Result, ClientError> {
        let params = serde_json::to_value(params).map_err(|e| ClientError::Protocol(e.to_string()))?;
        let result = self.call_raw(M::NAME, params)?;
        serde_json::from_value(result).map_err(|e| ClientError::Protocol(format!("{}: {e}", M::NAME)))
    }

    /// Calls a method by name with arbitrary params.
    pub fn call_raw(&mut self, method: &str, params: Value) -> Result<Value, ClientError> {
        let id = self.next_id;
        self.next_id += 1;
        self.send(&Request::new(id, method, params))?;
        loop {
            let mut line = String::new();
            if self.reader.read_line(&mut line)? == 0 {
                return Err(ClientError::Io(io::Error::new(
                    io::ErrorKind::UnexpectedEof,
                    "the daemon closed the connection",
                )));
            }
            if line.trim().is_empty() {
                continue;
            }
            match serde_json::from_str::<Incoming>(&line) {
                Ok(Incoming::Response(response)) if response.id == Value::from(id) => {
                    return match (response.result, response.error) {
                        (_, Some(error)) => Err(ClientError::Rpc(error)),
                        (Some(result), None) => Ok(result),
                        (None, None) => Ok(Value::Null),
                    };
                }
                // A response to something else, or an event: not ours.
                Ok(_) => continue,
                Err(e) => return Err(ClientError::Protocol(e.to_string())),
            }
        }
    }

    /// Sends a notification: the daemon acts on it and does not answer.
    pub fn notify(&mut self, method: &str, params: Value) -> io::Result<()> {
        self.send(&Request::notification(method, params))
    }

    fn send(&mut self, request: &Request) -> io::Result<()> {
        let mut line = serde_json::to_vec(request)?;
        line.push(b'\n');
        self.writer.write_all(&line)?;
        self.writer.flush()
    }

    /// Turns this connection into an event stream.
    pub fn subscribe(mut self, params: SubscribeParams) -> Result<(SubscribeResult, EventStream), ClientError> {
        let result = self.call::<EventsSubscribe>(&params)?;
        Ok((result, EventStream { reader: self.reader, _writer: self.writer }))
    }
}

/// Events from the daemon. Ends when the daemon closes the connection.
pub struct EventStream {
    reader: BufReader<Conn>,
    _writer: Conn,
}

impl EventStream {
    /// Blocks until the next event. `Ok(None)` means the stream ended.
    pub fn next_event(&mut self) -> Result<Option<Event>, ClientError> {
        loop {
            let mut line = String::new();
            if self.reader.read_line(&mut line)? == 0 {
                return Ok(None);
            }
            if line.trim().is_empty() {
                continue;
            }
            match serde_json::from_str::<Incoming>(&line) {
                Ok(Incoming::Notification(n)) if n.method == EVENT_METHOD => {
                    return serde_json::from_value(n.params)
                        .map(Some)
                        .map_err(|e| ClientError::Protocol(e.to_string()));
                }
                Ok(_) => continue,
                Err(e) => return Err(ClientError::Protocol(e.to_string())),
            }
        }
    }
}

impl Iterator for EventStream {
    type Item = Result<Event, ClientError>;

    fn next(&mut self) -> Option<Self::Item> {
        self.next_event().transpose()
    }
}
