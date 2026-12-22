//! Fan-out of events to subscribed connections.

use paddock_proto::{Event, Request, SubscribeParams, Topic, EVENT_METHOD};
use std::collections::HashSet;
use std::sync::atomic::{AtomicBool, AtomicU64, AtomicUsize, Ordering};
use std::sync::mpsc::{SyncSender, TrySendError};
use std::sync::{Arc, Mutex};

/// Lines waiting to be written to one connection. Responses and events share
/// the queue so they are never interleaved mid-line.
pub type Outbox = SyncSender<Arc<str>>;

/// How many lines a connection may have queued before it is considered
/// stuck. Terminal output arrives in chunks of up to 8 KiB, so this allows
/// for a few megabytes of backlog.
pub const OUTBOX_CAPACITY: usize = 4096;

struct Subscriber {
    id: u64,
    topics: HashSet<Topic>,
    panes: Option<HashSet<String>>,
    ui: bool,
    outbox: Outbox,
    /// Set when an event had to be dropped. The connection's writer then
    /// sends `events.lost` and stops.
    lost: Arc<AtomicBool>,
}

#[derive(Default)]
pub struct Hub {
    subscribers: Mutex<Vec<Subscriber>>,
    next_id: AtomicU64,
    output_subscribers: AtomicUsize,
    ui_clients: AtomicUsize,
}

impl Hub {
    pub fn subscribe(&self, params: &SubscribeParams, outbox: Outbox, lost: Arc<AtomicBool>) -> u64 {
        let id = self.next_id.fetch_add(1, Ordering::Relaxed) + 1;
        let topics: HashSet<Topic> = if params.topics.is_empty() {
            [Topic::Tree, Topic::State].into_iter().collect()
        } else {
            params.topics.iter().copied().collect()
        };
        let subscriber = Subscriber {
            id,
            topics,
            panes: params.panes.as_ref().map(|p| p.iter().cloned().collect()),
            ui: params.ui,
            outbox,
            lost,
        };
        let mut subscribers = self.subscribers.lock().unwrap();
        subscribers.push(subscriber);
        self.recount(&subscribers);
        id
    }

    pub fn unsubscribe(&self, id: u64) {
        let mut subscribers = self.subscribers.lock().unwrap();
        subscribers.retain(|s| s.id != id);
        self.recount(&subscribers);
    }

    fn recount(&self, subscribers: &[Subscriber]) {
        let output = subscribers.iter().filter(|s| s.topics.contains(&Topic::Output)).count();
        let ui = subscribers.iter().filter(|s| s.ui).count();
        self.output_subscribers.store(output, Ordering::Relaxed);
        self.ui_clients.store(ui, Ordering::Relaxed);
    }

    /// Whether anyone listens for terminal output. Lets pane reader threads
    /// skip encoding it when no UI is attached.
    pub fn wants_output(&self) -> bool {
        self.output_subscribers.load(Ordering::Relaxed) > 0
    }

    pub fn ui_clients(&self) -> usize {
        self.ui_clients.load(Ordering::Relaxed)
    }

    pub fn subscriber_count(&self) -> usize {
        self.subscribers.lock().unwrap().len()
    }

    pub fn publish(&self, event: &Event) {
        let mut subscribers = self.subscribers.lock().unwrap();
        if subscribers.is_empty() {
            return;
        }
        let topic = event.topic();
        let pane = event.pane();
        let mut line: Option<Arc<str>> = None;
        let mut dropped = false;
        subscribers.retain(|s| {
            if let Some(topic) = topic {
                if !s.topics.contains(&topic) {
                    return true;
                }
            }
            if let (Some(filter), Some(pane)) = (&s.panes, pane) {
                if !filter.contains(pane) {
                    return true;
                }
            }
            let line = line.get_or_insert_with(|| encode(event));
            match s.outbox.try_send(line.clone()) {
                Ok(()) => true,
                Err(TrySendError::Full(_)) => {
                    s.lost.store(true, Ordering::Relaxed);
                    dropped = true;
                    false
                }
                Err(TrySendError::Disconnected(_)) => {
                    dropped = true;
                    false
                }
            }
        });
        if dropped {
            self.recount(&subscribers);
        }
    }
}

/// One event as a JSON-RPC notification line.
pub fn encode(event: &Event) -> Arc<str> {
    let params = serde_json::to_value(event).unwrap_or_default();
    let mut line = serde_json::to_string(&Request::notification(EVENT_METHOD, params)).unwrap_or_default();
    line.push('\n');
    Arc::from(line)
}
