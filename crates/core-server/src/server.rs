//! Connections: one reader thread and one writer thread per client.

use crate::handlers;
use crate::hub::{encode, Outbox, OUTBOX_CAPACITY};
use crate::shared::Shared;
use paddock_client::transport::{self, Conn, Listener};
use paddock_proto::{
    ErrorKind, Event, EventsSubscribe, Method, Request, Response, RpcError, SubscribeParams,
    SubscribeResult, JSONRPC_VERSION,
};
use serde_json::Value;
use std::io::{BufRead, BufReader, Write};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::sync_channel;
use std::sync::Arc;

/// Accepts clients until the daemon stops.
pub fn serve(shared: Arc<Shared>, listener: Listener) {
    loop {
        match transport::accept(&listener) {
            Ok(conn) => {
                let shared = shared.clone();
                let spawned = std::thread::Builder::new()
                    .name("client".into())
                    .spawn(move || connection(shared, conn));
                if let Err(e) = spawned {
                    eprintln!("cannot start a thread for a client: {e}");
                }
            }
            Err(e) => {
                if shared.shutting_down.load(Ordering::Relaxed) {
                    return;
                }
                eprintln!("accept failed: {e}");
                std::thread::sleep(std::time::Duration::from_millis(50));
            }
        }
    }
}

fn respond(outbox: &Outbox, response: Response) {
    if let Ok(mut line) = serde_json::to_string(&response) {
        line.push('\n');
        // Blocks if the client is slow to read: responses are never dropped.
        let _ = outbox.send(Arc::from(line));
    }
}

fn connection(shared: Arc<Shared>, conn: Conn) {
    let (outbox, lines) = sync_channel::<Arc<str>>(OUTBOX_CAPACITY);
    let lost = Arc::new(AtomicBool::new(false));

    let mut write_half = conn.clone();
    let writer_lost = lost.clone();
    let writer = std::thread::Builder::new().name("client-writer".into()).spawn(move || {
        for line in lines {
            if write_half.write_all(line.as_bytes()).is_err() {
                return;
            }
            if writer_lost.load(Ordering::Relaxed) {
                let _ = write_half.write_all(encode(&Event::EventsLost {}).as_bytes());
                return;
            }
        }
        let _ = write_half.flush();
    });
    if writer.is_err() {
        return;
    }

    let mut reader = BufReader::new(conn);
    let mut subscription: Option<u64> = None;
    let mut line = String::new();
    loop {
        line.clear();
        match reader.read_line(&mut line) {
            Ok(0) | Err(_) => break,
            Ok(_) => {}
        }
        if line.trim().is_empty() {
            continue;
        }
        if lost.load(Ordering::Relaxed) {
            break;
        }
        handle_line(&shared, &outbox, &lost, &mut subscription, &line);
    }
    if let Some(id) = subscription {
        shared.hub.unsubscribe(id);
        // A UI going away changes what counts as "seen".
        shared.kick();
    }
}

fn handle_line(
    shared: &Arc<Shared>,
    outbox: &Outbox,
    lost: &Arc<AtomicBool>,
    subscription: &mut Option<u64>,
    line: &str,
) {
    let value: Value = match serde_json::from_str(line) {
        Ok(v) => v,
        Err(e) => {
            respond(outbox, Response::err(Value::Null, RpcError::new(ErrorKind::ParseError, e.to_string())));
            return;
        }
    };
    let id_hint = value.get("id").cloned();
    let request: Request = match serde_json::from_value(value) {
        Ok(r) => r,
        Err(e) => {
            respond(
                outbox,
                Response::err(
                    id_hint.unwrap_or(Value::Null),
                    RpcError::new(ErrorKind::InvalidRequest, e.to_string()),
                ),
            );
            return;
        }
    };
    if request.jsonrpc != JSONRPC_VERSION {
        if let Some(id) = request.id {
            respond(
                outbox,
                Response::err(id, RpcError::new(ErrorKind::InvalidRequest, "jsonrpc must be \"2.0\"")),
            );
        }
        return;
    }

    if request.method == EventsSubscribe::NAME {
        let params = if request.params.is_null() { Value::Object(Default::default()) } else { request.params };
        match serde_json::from_value::<SubscribeParams>(params) {
            Ok(params) => {
                if let Some(old) = subscription.take() {
                    shared.hub.unsubscribe(old);
                }
                let rev = shared.core.lock().unwrap().rev;
                let id = shared.hub.subscriber_count() as u64 + 1;
                // The response is queued before the subscription starts, so
                // the client never sees an event ahead of it.
                if let Some(request_id) = request.id {
                    let result = SubscribeResult { subscription: format!("sub{id}"), rev };
                    respond(outbox, Response::ok(request_id, serde_json::to_value(result).unwrap_or_default()));
                }
                *subscription = Some(shared.hub.subscribe(&params, outbox.clone(), lost.clone()));
                if params.ui {
                    shared.kick();
                }
            }
            Err(e) => {
                if let Some(request_id) = request.id {
                    respond(outbox, Response::err(request_id, RpcError::invalid_params(e.to_string())));
                }
            }
        }
        return;
    }

    let finish = |outbox: &Outbox, id: Option<Value>, result: Result<Value, RpcError>| {
        // A notification (no id) gets no response, even on error.
        if let Some(id) = id {
            respond(
                outbox,
                match result {
                    Ok(value) => Response::ok(id, value),
                    Err(error) => Response::err(id, error),
                },
            );
        }
    };

    if handlers::BLOCKING.contains(&request.method.as_str()) {
        let shared = shared.clone();
        let outbox = outbox.clone();
        let spawned = std::thread::Builder::new().name("call".into()).spawn(move || {
            let result = handlers::dispatch(&shared, &request.method, request.params);
            if let Some(id) = request.id {
                respond(
                    &outbox,
                    match result {
                        Ok(value) => Response::ok(id, value),
                        Err(error) => Response::err(id, error),
                    },
                );
            }
        });
        if let Err(e) = spawned {
            eprintln!("cannot start a thread for a call: {e}");
        }
    } else {
        let result = handlers::dispatch(shared, &request.method, request.params);
        finish(outbox, request.id, result);
    }
}
