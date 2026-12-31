//! The state-detection engine.
//!
//! One thread wakes several times a second (or immediately, when kicked) and
//! decides for every pane which of the four states it is in. Evidence, most
//! trusted first:
//!
//! 1. **A report** from the program itself: the OSC 7501 escape sequence, or
//!    `pane.report_state` over the socket.
//! 2. **Screen rules** from the agent's manifest, matched against the bottom
//!    of the pane, then the generic rules.
//! 3. **Activity**: output in the last moment (for agents), or a command in
//!    the foreground (for plain shells).
//!
//! Those give a raw reading of working, blocked or at rest. The engine turns
//! "at rest" into `done` (finished, nobody has looked) or `idle`.

use crate::pane::Pane;
use crate::procinfo;
use crate::shared::{CfgState, Shared};
use paddock_config::{CompiledRule, DetectionConfig};
use paddock_proto::osc::StatusReport;
use paddock_proto::{AgentInfo, AgentState, DetectedBy, Event, ProcessInfo, StateInfo, StateSource};
use std::collections::HashSet;
use std::sync::atomic::Ordering;
use std::sync::mpsc::{Receiver, RecvTimeoutError};
use std::sync::Arc;
use std::time::{Duration, Instant};

pub struct Reported {
    pub info: StateInfo,
    pub expires: Option<Instant>,
    /// When it arrived. A look at the foreground process that began earlier
    /// says nothing about it.
    pub made: Instant,
    /// The foreground process the report is tied to. The report is dropped
    /// when a different process takes the foreground, so a state reported by
    /// an agent does not outlive the agent.
    pub fg_pid: Option<u32>,
    /// The process that made the report, if it said so. While it is itself
    /// the foreground program, binding waits: it is a one-off command about
    /// to exit, not the program the report is about.
    pub reporter: Option<u32>,
    /// The pane's count of typed input when the report came, for a report
    /// that ends at the next keystroke.
    pub until_typed: Option<u64>,
}

/// Everything the engine knows about one pane.
pub struct Detect {
    pub reported: Option<Reported>,
    /// Kind given to `agent.start`.
    pub declared_kind: Option<String>,
    /// Kind the program named in a report.
    pub reported_kind: Option<String>,
    /// Name registered with `agent.start`.
    pub name: Option<String>,
    pub agent: Option<AgentInfo>,
    pub foreground: Option<ProcessInfo>,
    /// Whether the pane's own shell has the foreground. `None` when process
    /// inspection is not available.
    pub shell_idle: Option<bool>,
    pub state: StateInfo,
    rest_since: Option<Instant>,
    /// The user has looked at this pane since it last finished.
    pub acked: bool,
    /// Set by `agent.prompt`: do not believe "at rest" until the agent had
    /// a chance to start working.
    pub pending_prompt: Option<Instant>,
    /// How many times the pane has entered `working`.
    pub work_count: u64,
    last_process_poll: Option<Instant>,
    /// For `agent.explain`: what the last evaluation looked at and decided.
    pub notes: Vec<String>,
    pub region: Vec<String>,
}

impl Default for Detect {
    fn default() -> Self {
        Self::new()
    }
}

impl Detect {
    pub fn new() -> Self {
        Detect {
            reported: None,
            declared_kind: None,
            reported_kind: None,
            name: None,
            agent: None,
            foreground: None,
            shell_idle: None,
            state: StateInfo::idle(),
            rest_since: None,
            acked: true,
            pending_prompt: None,
            work_count: 0,
            last_process_poll: None,
            notes: Vec::new(),
            region: Vec::new(),
        }
    }

    pub fn apply_report(&mut self, report: StatusReport, source: StateSource) {
        self.apply_report_from(report, source, None)
    }

    pub fn apply_report_from(&mut self, report: StatusReport, source: StateSource, reporter: Option<u32>) {
        match report {
            StatusReport::Clear => {
                self.reported = None;
            }
            StatusReport::Set { state, agent, message, ttl_ms } => {
                self.reported = Some(Reported {
                    info: StateInfo { state, source, rule: None, message, since_ms: paddock_proto::now_ms() },
                    expires: ttl_ms.map(|ms| Instant::now() + Duration::from_millis(ms)),
                    made: Instant::now(),
                    // Bound at the next look at the foreground process: what
                    // is known right now may predate the reporter's start.
                    fg_pid: None,
                    reporter,
                    until_typed: None,
                });
                self.last_process_poll = None;
                if let Some(kind) = agent.filter(|k| !k.is_empty()) {
                    self.reported_kind = Some(kind);
                }
                // A fresh report is news the user has not seen.
                self.acked = false;
            }
        }
    }

    /// The user looked at the pane: `done` may become `idle`.
    pub fn ack(&mut self) {
        self.acked = true;
    }
}

enum Raw {
    Working,
    Blocked,
    /// At rest. `finished` forces `done` even if no work was observed (an
    /// explicit "done" report); `ack` forces `idle` (an explicit "idle").
    Rest {
        finished: bool,
        ack: bool,
    },
}

struct Reading {
    raw: Raw,
    source: StateSource,
    rule: Option<String>,
    message: Option<String>,
}

impl Reading {
    fn new(raw: Raw, source: StateSource) -> Self {
        Reading { raw, source, rule: None, message: None }
    }

    fn rest(source: StateSource) -> Self {
        Reading::new(Raw::Rest { finished: false, ack: false }, source)
    }
}

fn match_rules<'a>(rules: &'a [CompiledRule], region: &[String], lines: u16) -> Option<&'a CompiledRule> {
    rules.iter().find(|rule| rule.matches(region, lines))
}

fn reading_from_rule(rule: &CompiledRule, prefix: &str) -> Reading {
    let raw = match rule.state {
        AgentState::Working => Raw::Working,
        AgentState::Blocked => Raw::Blocked,
        AgentState::Done | AgentState::Idle => Raw::Rest { finished: false, ack: false },
    };
    Reading { raw, source: StateSource::Screen, rule: Some(format!("{prefix}{}", rule.name)), message: None }
}

struct PaneFacts {
    alive: bool,
    is_shell: bool,
    /// Milliseconds since the last output, if there was any.
    output_age: Option<u64>,
    input_age: Option<u64>,
    /// The last output followed input so closely that it is probably echo.
    output_is_echo: bool,
}

fn classify(pane: &Pane, d: &mut Detect, facts: &PaneFacts, cfg: &CfgState) -> Reading {
    let det = &cfg.loaded.config.detection;
    d.notes.clear();
    d.region.clear();

    if !facts.alive {
        d.notes.push("the pane's process has exited".into());
        return Reading::rest(StateSource::Exited);
    }

    // 1. A report from the program.
    if let Some(reported) = &d.reported {
        if reported.until_typed.is_some_and(|n| pane.typed.load(Ordering::Relaxed) != n) {
            d.notes.push("something was typed, which ends the reported state".into());
            d.reported = None;
        } else if reported.expires.is_some_and(|t| Instant::now() >= t) {
            d.notes.push("the reported state expired (ttl)".into());
            d.reported = None;
        } else {
            d.notes.push(format!("the program reported `{}` ({:?})", reported.info.state, reported.info.source));
            let raw = match reported.info.state {
                AgentState::Working => Raw::Working,
                AgentState::Blocked => Raw::Blocked,
                AgentState::Done => Raw::Rest { finished: true, ack: false },
                AgentState::Idle => Raw::Rest { finished: false, ack: true },
            };
            return Reading { raw, source: reported.info.source, rule: None, message: reported.info.message.clone() };
        }
    }

    let agent_running = d.agent.as_ref().is_some_and(|a| a.running);
    let recent_output = facts.output_age.is_some_and(|age| age < det.activity_window_ms);
    let active = recent_output && !facts.output_is_echo;

    // 2. Screen rules.
    if agent_running {
        let kind_name = d.agent.as_ref().map(|a| a.kind.clone()).unwrap_or_default();
        let kind = cfg.agents.kinds.get(&kind_name);
        let lines = kind.map(|k| k.region_lines).unwrap_or(0).max(cfg.agents.generic_region_lines);
        d.region = pane.bottom_region(lines as usize);
        if let Some(kind) = kind {
            if let Some(rule) = match_rules(&kind.rules, &d.region, kind.region_lines) {
                d.notes.push(format!("screen rule `{}` of kind `{kind_name}` matched", rule.name));
                return reading_from_rule(rule, "");
            }
            d.notes.push(format!("no screen rule of kind `{kind_name}` matched"));
        } else {
            d.notes.push(format!("kind `{kind_name}` has no manifest in agents.json"));
        }
        if let Some(rule) = match_rules(&cfg.agents.generic, &d.region, cfg.agents.generic_region_lines) {
            d.notes.push(format!("generic screen rule `{}` matched", rule.name));
            return reading_from_rule(rule, "generic/");
        }
        // 3. Activity.
        let use_activity = kind.map(|k| k.activity).unwrap_or(true);
        if use_activity && active {
            d.notes.push(format!("output {} ms ago counts as activity", facts.output_age.unwrap_or(0)));
            return Reading::new(Raw::Working, StateSource::Activity);
        }
        d.notes.push("no rule matched and no recent activity: at rest".into());
        return Reading::rest(StateSource::Default);
    }

    // Not an agent: a shell, or a command started directly in the pane.
    let busy = match d.shell_idle {
        Some(true) => {
            d.notes.push("the shell is at its prompt".into());
            return Reading::rest(StateSource::Default);
        }
        Some(false) => true,
        None => false,
    };
    d.region = pane.bottom_region(cfg.agents.generic_region_lines as usize);
    if busy || !facts.is_shell || active {
        if let Some(rule) = match_rules(&cfg.agents.generic, &d.region, cfg.agents.generic_region_lines) {
            d.notes.push(format!("generic screen rule `{}` matched", rule.name));
            return reading_from_rule(rule, "generic/");
        }
    }
    if busy {
        d.notes.push("a command is running in the foreground".into());
        return Reading::new(Raw::Working, StateSource::Process);
    }
    // Process inspection is unavailable: fall back to output activity.
    if active {
        d.notes.push("process inspection unavailable; recent output counts as activity".into());
        return Reading::new(Raw::Working, StateSource::Activity);
    }
    d.notes.push("process inspection unavailable and no recent output: at rest".into());
    Reading::rest(StateSource::Default)
}

/// Applies a reading to the pane's state. Returns the old state if anything
/// a client would care about changed.
fn step(d: &mut Detect, reading: Reading, viewed: bool, det: &DetectionConfig) -> Option<AgentState> {
    let now = Instant::now();
    let prev = d.state.state;
    let target = match reading.raw {
        Raw::Working => {
            d.rest_since = None;
            AgentState::Working
        }
        Raw::Blocked => {
            d.rest_since = None;
            AgentState::Blocked
        }
        Raw::Rest { finished, ack } => {
            let since = *d.rest_since.get_or_insert(now);
            let seen = viewed || ack || d.acked;
            match prev {
                AgentState::Working => {
                    // A screen or activity reading can miss for a moment
                    // while the program repaints. Do not leave `working`
                    // until the pane has looked at rest for a while.
                    let heuristic_before = matches!(d.state.source, StateSource::Screen | StateSource::Activity);
                    let heuristic_now = matches!(reading.source, StateSource::Screen | StateSource::Default);
                    if heuristic_before
                        && heuristic_now
                        && now.duration_since(since) < Duration::from_millis(det.rest_debounce_ms)
                    {
                        d.notes.push("still inside the rest debounce: keeping `working`".into());
                        return None;
                    }
                    if viewed || ack {
                        AgentState::Idle
                    } else {
                        AgentState::Done
                    }
                }
                AgentState::Blocked => {
                    if viewed || ack {
                        AgentState::Idle
                    } else {
                        AgentState::Done
                    }
                }
                AgentState::Done => {
                    if seen {
                        AgentState::Idle
                    } else {
                        AgentState::Done
                    }
                }
                AgentState::Idle => {
                    if finished && !seen {
                        AgentState::Done
                    } else {
                        AgentState::Idle
                    }
                }
            }
        }
    };

    let state_changed = target != prev;
    let message_changed = d.state.message != reading.message;
    if state_changed {
        d.state.since_ms = paddock_proto::now_ms();
        match target {
            AgentState::Working => {
                d.work_count += 1;
                d.acked = false;
                d.pending_prompt = None;
            }
            AgentState::Blocked | AgentState::Done => d.acked = false,
            AgentState::Idle => {}
        }
    }
    d.state.state = target;
    d.state.source = reading.source;
    d.state.rule = reading.rule;
    d.state.message = reading.message;
    (state_changed || message_changed).then_some(prev)
}

/// Updates what is known about the pane's foreground process and agent. Returns false when the look
/// came at a moment that says nothing, so it is worth looking again right away.
#[allow(clippy::too_many_arguments)]
fn inspect_process(
    pane: &str,
    d: &mut Detect,
    table: &procinfo::Table,
    pgid: i32,
    pid: Option<u32>,
    is_shell: bool,
    looked: Instant,
    cfg: &CfgState,
    events: &mut Vec<Event>,
) -> bool {
    let group = table.group(pgid);
    if group.is_empty() {
        // The program ended while the processes were being listed and the shell has not taken the
        // terminal back yet. Taken at face value this reads as "some command is running", and a
        // finished agent would show `working` once more.
        return false;
    }
    let leader = group.first().cloned();
    let at_prompt = is_shell && pid.is_some_and(|p| p as i32 == pgid);
    d.shell_idle = Some(at_prompt);

    // A report belongs to the program that made it. Listing processes takes
    // a while (`ps` on macOS), and one that was under way when the report came
    // may still show the program before.
    if let Some(reported) = d.reported.as_mut().filter(|r| looked >= r.made) {
        let current = leader.as_ref().map(|p| p.pid);
        match reported.fg_pid {
            // The reporter is the foreground program: a command typed at
            // the prompt. Look again once it has gone.
            None if reported.reporter.is_some() && reported.reporter == current => {
                d.last_process_poll = None;
            }
            None => reported.fg_pid = current,
            Some(bound) if Some(bound) != current => {
                d.reported = None;
                d.reported_kind = None;
            }
            Some(_) => {}
        }
    }
    d.foreground = leader.clone();

    let was = d.agent.clone();
    let running = !at_prompt;
    let mut now: Option<AgentInfo> = None;
    if running {
        let found = if let Some(kind) = &d.declared_kind {
            Some((kind.clone(), DetectedBy::Started))
        } else if let Some(kind) = leader.as_ref().and_then(|p| procinfo::environ_var(p.pid, paddock_proto::env::AGENT))
        {
            Some((kind, DetectedBy::Env))
        } else if let Some(kind) = cfg.agents.detect(&group) {
            Some((kind.name.clone(), DetectedBy::Process))
        } else {
            d.reported_kind.clone().filter(|_| d.reported.is_some()).map(|k| (k, DetectedBy::Report))
        };
        if let Some((kind, detected_by)) = found {
            now = Some(AgentInfo { kind, name: d.name.clone(), detected_by, running: true });
        }
    }
    if now.is_none() {
        if let Some(kind) = &d.declared_kind {
            now = Some(AgentInfo {
                kind: kind.clone(),
                name: d.name.clone(),
                detected_by: DetectedBy::Started,
                running: false,
            });
        }
    }

    let was_running = was.as_ref().filter(|a| a.running);
    let now_running = now.as_ref().filter(|a| a.running);
    match (was_running, now_running) {
        (None, Some(a)) => {
            events.push(Event::AgentDetected { pane: pane.to_string(), kind: a.kind.clone(), name: a.name.clone() })
        }
        (Some(a), None) => {
            events.push(Event::AgentExited { pane: pane.to_string(), kind: a.kind.clone(), name: a.name.clone() })
        }
        (Some(a), Some(b)) if a.kind != b.kind => {
            events.push(Event::AgentDetected { pane: pane.to_string(), kind: b.kind.clone(), name: b.name.clone() })
        }
        _ => {}
    }
    d.agent = now;
    true
}

/// One pass over all panes.
pub fn tick(shared: &Arc<Shared>) {
    let cfg = shared.config();
    let det = &cfg.loaded.config.detection;
    let (panes, focused_tab) = {
        let core = shared.core.lock().unwrap();
        (core.panes.values().cloned().collect::<Vec<_>>(), core.focus().tab)
    };
    let ui_attached = shared.hub.ui_clients() > 0;
    let now = Instant::now();
    let uptime = shared.uptime_ms();
    let process_interval = Duration::from_millis(det.process_poll_ms.max(100));

    // Which panes are due for a look at their foreground process?
    let mut due: Vec<(usize, i32)> = Vec::new();
    for (i, pane) in panes.iter().enumerate() {
        if !pane.is_alive() {
            continue;
        }
        let is_due =
            pane.detect.lock().unwrap().last_process_poll.is_none_or(|t| now.duration_since(t) >= process_interval);
        if is_due {
            if let Some(pgid) = pane.foreground_pgid() {
                due.push((i, pgid));
            }
        }
    }
    let table = if due.is_empty() {
        None
    } else {
        let pgids: HashSet<i32> = due.iter().map(|(_, pgid)| *pgid).collect();
        procinfo::scan(&pgids)
    };

    let mut events: Vec<Event> = Vec::new();
    let mut exited: Vec<Arc<Pane>> = Vec::new();
    let mut state_changed = false;

    for (i, pane) in panes.iter().enumerate() {
        if pane.is_alive() {
            if let Some(code) = pane.poll_exit() {
                events.push(Event::PaneExited { pane: pane.id.clone(), exit_code: code });
                exited.push(pane.clone());
                state_changed = true;
            }
        }
        let (alive, is_shell, pid, tab, workspace, session) = {
            let meta = pane.meta.lock().unwrap();
            (meta.alive, meta.is_shell, meta.pid, meta.tab.clone(), meta.workspace.clone(), meta.session.clone())
        };
        let last_output = pane.last_output.load(Ordering::Relaxed);
        let last_input = pane.last_input.load(Ordering::Relaxed);
        let facts = PaneFacts {
            alive,
            is_shell,
            output_age: (last_output != 0).then(|| uptime.saturating_sub(last_output)),
            input_age: (last_input != 0).then(|| uptime.saturating_sub(last_input)),
            output_is_echo: last_input != 0
                && last_output >= last_input
                && last_output - last_input < det.input_echo_ms,
        };
        let viewed = ui_attached && focused_tab.as_deref() == Some(tab.as_str());

        let mut d = pane.detect.lock().unwrap();
        if alive {
            // Two passes can overlap; the later look at the processes wins.
            let newest = d.last_process_poll.is_none_or(|t| now >= t);
            if let (Some(table), Some((_, pgid)), true) = (&table, due.iter().find(|(idx, _)| *idx == i), newest) {
                let conclusive = inspect_process(&pane.id, &mut d, table, *pgid, pid, is_shell, now, &cfg, &mut events);
                d.last_process_poll = conclusive.then_some(now);
            }
        } else if let Some(agent) = d.agent.as_mut().filter(|a| a.running) {
            agent.running = false;
            events.push(Event::AgentExited {
                pane: pane.id.clone(),
                kind: agent.kind.clone(),
                name: agent.name.clone(),
            });
        }
        if d.pending_prompt.is_some_and(|t| now.duration_since(t) >= Duration::from_millis(det.prompt_grace_ms)) {
            d.pending_prompt = None;
            state_changed = true;
        }
        let _ = facts.input_age;
        let reading = classify(pane, &mut d, &facts, &cfg);
        if let Some(old) = step(&mut d, reading, viewed, det) {
            state_changed = true;
            events.push(Event::PaneStateChanged {
                pane: pane.id.clone(),
                tab,
                workspace,
                session,
                agent: d.name.clone(),
                kind: d.agent.as_ref().map(|a| a.kind.clone()),
                old,
                new: d.state.clone(),
            });
        }
    }

    if !events.is_empty() || state_changed {
        shared.core.lock().unwrap().rev += 1;
    }
    for event in events {
        shared.emit(event);
    }
    // A shell that exits takes its pane with it, as in any terminal. Panes
    // started with an explicit command stay so their output can be read.
    for pane in exited {
        let is_shell = pane.meta.lock().unwrap().is_shell;
        if is_shell {
            crate::handlers::close_pane(shared, &pane.id);
        } else {
            shared.touch("pane.exited");
        }
    }
    if state_changed {
        shared.pulse();
    }
}

/// The engine thread.
pub fn run(shared: Arc<Shared>, kicks: Receiver<()>) {
    let mut last_branch_refresh = Instant::now();
    loop {
        let poll = shared.config().loaded.config.detection.poll_ms.clamp(50, 5000);
        match kicks.recv_timeout(Duration::from_millis(poll)) {
            Ok(()) => while kicks.try_recv().is_ok() {},
            Err(RecvTimeoutError::Timeout) => {}
            Err(RecvTimeoutError::Disconnected) => return,
        }
        if shared.shutting_down.load(Ordering::Relaxed) {
            return;
        }
        tick(&shared);
        if last_branch_refresh.elapsed() >= Duration::from_secs(3) {
            last_branch_refresh = Instant::now();
            crate::git::refresh_branches(&shared);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn det() -> DetectionConfig {
        DetectionConfig::default()
    }

    fn rest() -> Reading {
        Reading::rest(StateSource::Default)
    }

    fn working(source: StateSource) -> Reading {
        Reading::new(Raw::Working, source)
    }

    /// The program went away while the processes were being listed.
    #[test]
    fn an_empty_foreground_group_changes_nothing() {
        let cfg = CfgState::new(paddock_config::load(std::path::Path::new("/nonexistent"), None));
        let mut d = Detect::new();
        d.shell_idle = Some(true);
        d.apply_report(
            StatusReport::Set { state: AgentState::Done, agent: None, message: None, ttl_ms: None },
            StateSource::Osc,
        );
        d.reported.as_mut().unwrap().fg_pid = Some(41);
        let (table, mut events) = (procinfo::Table::default(), Vec::new());
        assert!(!inspect_process("p1", &mut d, &table, 41, Some(7), true, Instant::now(), &cfg, &mut events));
        assert!(d.reported.is_some() && d.shell_idle == Some(true) && events.is_empty());
    }

    #[test]
    fn work_that_nobody_watched_ends_in_done_then_idle_once_seen() {
        let mut d = Detect::new();
        assert_eq!(step(&mut d, working(StateSource::Process), false, &det()), Some(AgentState::Idle));
        assert_eq!(d.state.state, AgentState::Working);
        assert_eq!(d.work_count, 1);
        assert_eq!(step(&mut d, rest(), false, &det()), Some(AgentState::Working));
        assert_eq!(d.state.state, AgentState::Done);
        assert_eq!(step(&mut d, rest(), false, &det()), None, "done stays until seen");
        d.ack();
        assert_eq!(step(&mut d, rest(), false, &det()), Some(AgentState::Done));
        assert_eq!(d.state.state, AgentState::Idle);
    }

    #[test]
    fn work_that_was_watched_goes_straight_to_idle() {
        let mut d = Detect::new();
        step(&mut d, working(StateSource::Process), true, &det());
        step(&mut d, rest(), true, &det());
        assert_eq!(d.state.state, AgentState::Idle);
    }

    #[test]
    fn heuristic_working_is_debounced_before_it_ends() {
        let mut d = Detect::new();
        let cfg = DetectionConfig { rest_debounce_ms: 50, ..det() };
        step(&mut d, working(StateSource::Screen), false, &cfg);
        assert_eq!(step(&mut d, rest(), false, &cfg), None);
        assert_eq!(d.state.state, AgentState::Working, "one quiet reading is not enough");
        std::thread::sleep(Duration::from_millis(70));
        assert_eq!(step(&mut d, rest(), false, &cfg), Some(AgentState::Working));
        assert_eq!(d.state.state, AgentState::Done);
    }

    #[test]
    fn a_working_reading_inside_the_debounce_resets_it() {
        let mut d = Detect::new();
        let cfg = DetectionConfig { rest_debounce_ms: 60, ..det() };
        step(&mut d, working(StateSource::Activity), false, &cfg);
        step(&mut d, rest(), false, &cfg);
        std::thread::sleep(Duration::from_millis(40));
        step(&mut d, working(StateSource::Activity), false, &cfg);
        std::thread::sleep(Duration::from_millis(40));
        assert_eq!(step(&mut d, rest(), false, &cfg), None);
        assert_eq!(d.state.state, AgentState::Working);
    }

    #[test]
    fn blocked_then_rest_is_done_and_reports_are_immediate() {
        let mut d = Detect::new();
        step(&mut d, Reading::new(Raw::Blocked, StateSource::Screen), false, &det());
        assert_eq!(d.state.state, AgentState::Blocked);
        step(&mut d, rest(), false, &det());
        assert_eq!(d.state.state, AgentState::Done);

        // An explicit "done" with no work observed still shows as done...
        let mut d = Detect::new();
        d.apply_report(
            StatusReport::Set { state: AgentState::Done, agent: None, message: None, ttl_ms: None },
            StateSource::Osc,
        );
        let finished = || Reading::new(Raw::Rest { finished: true, ack: false }, StateSource::Osc);
        step(&mut d, finished(), false, &det());
        assert_eq!(d.state.state, AgentState::Done);
        // ...until it has been seen, and then it does not come back.
        d.ack();
        step(&mut d, finished(), false, &det());
        assert_eq!(d.state.state, AgentState::Idle);
        step(&mut d, finished(), false, &det());
        assert_eq!(d.state.state, AgentState::Idle);

        // An explicit "working" ends the moment "done" is reported: no debounce.
        let mut d = Detect::new();
        step(&mut d, working(StateSource::Osc), false, &det());
        step(&mut d, finished(), false, &det());
        assert_eq!(d.state.state, AgentState::Done);
    }

    #[test]
    fn message_change_alone_is_reported() {
        let mut d = Detect::new();
        let blocked =
            |m: &str| Reading { raw: Raw::Blocked, source: StateSource::Osc, rule: None, message: Some(m.into()) };
        assert!(step(&mut d, blocked("run tests?"), false, &det()).is_some());
        assert!(step(&mut d, blocked("run tests?"), false, &det()).is_none());
        assert_eq!(step(&mut d, blocked("delete file?"), false, &det()), Some(AgentState::Blocked));
    }
}
