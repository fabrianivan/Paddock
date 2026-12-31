//! State shared by every thread of the daemon.

use crate::core::Core;
use crate::hub::Hub;
use paddock_config::{CompiledAgents, Loaded};
use paddock_proto::Event;
use std::path::PathBuf;
use std::sync::atomic::AtomicBool;
use std::sync::mpsc::Sender;
use std::sync::{Arc, Condvar, Mutex, RwLock};
use std::time::{Duration, Instant};

pub struct CfgState {
    pub loaded: Loaded,
    pub agents: CompiledAgents,
}

impl CfgState {
    pub fn new(loaded: Loaded) -> Self {
        let agents = loaded.compile_agents();
        CfgState { loaded, agents }
    }
}

pub struct Shared {
    pub core: Mutex<Core>,
    pub hub: Hub,
    cfg: RwLock<Arc<CfgState>>,
    pub socket: String,
    pub config_dir: PathBuf,
    pub state_dir: PathBuf,
    pub started: Instant,
    pub started_at_ms: u64,
    engine: Mutex<Sender<()>>,
    hooks: Mutex<Sender<Event>>,
    /// Wakes the thread that saves the workspaces to disk.
    persist: Mutex<Option<Sender<()>>>,
    /// Set by `server.shutdown` with `forget`: drop the saved workspaces.
    pub forget_on_stop: AtomicBool,
    /// Counter bumped whenever a pane's state changes, a pane exits or
    /// output arrives. Blocking calls sleep on it.
    pulse: Mutex<u64>,
    pulse_cv: Condvar,
    pub shutting_down: AtomicBool,
}

impl Shared {
    pub fn new(loaded: Loaded, socket: String, state_dir: PathBuf, engine: Sender<()>, hooks: Sender<Event>) -> Shared {
        Shared {
            core: Mutex::new(Core::new()),
            hub: Hub::default(),
            config_dir: loaded.dir.clone(),
            cfg: RwLock::new(Arc::new(CfgState::new(loaded))),
            socket,
            state_dir,
            started: Instant::now(),
            started_at_ms: paddock_proto::now_ms(),
            engine: Mutex::new(engine),
            hooks: Mutex::new(hooks),
            persist: Mutex::new(None),
            forget_on_stop: AtomicBool::new(false),
            pulse: Mutex::new(0),
            pulse_cv: Condvar::new(),
            shutting_down: AtomicBool::new(false),
        }
    }

    pub fn config(&self) -> Arc<CfgState> {
        self.cfg.read().unwrap().clone()
    }

    pub fn set_config(&self, loaded: Loaded) {
        *self.cfg.write().unwrap() = Arc::new(CfgState::new(loaded));
    }

    pub fn uptime_ms(&self) -> u64 {
        self.started.elapsed().as_millis() as u64
    }

    /// Asks the detection engine to re-evaluate now instead of at its next tick.
    pub fn kick(&self) {
        let _ = self.engine.lock().unwrap().send(());
    }

    pub fn set_persist(&self, sender: Sender<()>) {
        *self.persist.lock().unwrap() = Some(sender);
    }

    /// Sends an event to subscribers and to hooks.
    pub fn emit(&self, event: Event) {
        self.hub.publish(&event);
        // Anything that changes the arrangement is worth saving.
        if matches!(
            event,
            Event::TreeChanged { .. }
                | Event::PaneCreated { .. }
                | Event::PaneClosed { .. }
                | Event::FocusChanged { .. }
        ) {
            if let Some(sender) = self.persist.lock().unwrap().as_ref() {
                let _ = sender.send(());
            }
        }
        if !matches!(event, Event::PaneOutput { .. }) {
            let _ = self.hooks.lock().unwrap().send(event);
        }
    }

    /// Records that the tree changed and tells subscribers. Must not be
    /// called while holding the `core` lock.
    pub fn touch(&self, reason: &str) {
        let rev = {
            let mut core = self.core.lock().unwrap();
            core.rev += 1;
            core.rev
        };
        self.emit(Event::TreeChanged { rev, reason: reason.to_string() });
        self.pulse();
    }

    pub fn pulse(&self) {
        *self.pulse.lock().unwrap() += 1;
        self.pulse_cv.notify_all();
    }

    pub fn output_seen(&self) {
        self.pulse();
    }

    /// Sleeps until the next pulse or until `timeout` has passed.
    pub fn wait_pulse(&self, timeout: Duration) {
        let guard = self.pulse.lock().unwrap();
        let seen = *guard;
        let _ = self.pulse_cv.wait_timeout_while(guard, timeout, |p| *p == seen).unwrap();
    }
}
