//! One pane: a pseudo-terminal, the process running in it, and a terminal
//! emulator that tracks what its screen shows.
//!
//! The daemon owns all of this. UI clients only ever see bytes and
//! snapshots, which is why closing a client cannot hurt a running process.

use crate::detect::Detect;
use crate::shared::Shared;
use base64::Engine as _;
use paddock_proto::osc::{self, StatusReport};
use paddock_proto::{env, Event, PaneSnapshot, ReadSource, RpcError};
use portable_pty::{native_pty_system, Child, CommandBuilder, MasterPty, PtySize};
use std::collections::BTreeMap;
use std::io::{Read, Write};
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};

/// How much text `mark_baseline` keeps.
pub const BASELINE_LINES: usize = 2000;

pub const DEFAULT_ROWS: u16 = 24;
pub const DEFAULT_COLS: u16 = 80;

/// Receives the escape sequences the emulator does not act on itself.
#[derive(Default)]
pub struct OscSink {
    reports: Vec<StatusReport>,
    title: Option<String>,
}

impl vt100::Callbacks for OscSink {
    fn unhandled_osc(&mut self, _: &mut vt100::Screen, params: &[&[u8]]) {
        if let Some(report) = osc::parse(params) {
            self.reports.push(report);
        }
    }

    fn set_window_title(&mut self, _: &mut vt100::Screen, title: &[u8]) {
        self.title = Some(String::from_utf8_lossy(title).into_owned());
    }
}

pub struct Term {
    pub parser: vt100::Parser<OscSink>,
    /// Number of output chunks processed so far.
    pub seq: u64,
}

pub struct PaneMeta {
    pub tab: String,
    pub workspace: String,
    pub session: String,
    pub title: String,
    /// The title was set by a person or a layout, so the program's own
    /// title sequences no longer change it.
    pub title_fixed: bool,
    pub cwd: String,
    pub command: Vec<String>,
    pub pid: Option<u32>,
    pub rows: u16,
    pub cols: u16,
    pub alive: bool,
    pub exit_code: Option<i32>,
    pub created_at_ms: u64,
    /// Started without an explicit command, so it runs the user's shell.
    pub is_shell: bool,
}

pub struct Pane {
    pub id: String,
    pub meta: Mutex<PaneMeta>,
    pub term: Mutex<Term>,
    /// How many rows the emulator keeps above the screen.
    scrollback: usize,
    writer: Mutex<Option<Box<dyn Write + Send>>>,
    master: Mutex<Option<Box<dyn MasterPty + Send>>>,
    child: Mutex<Option<Box<dyn Child + Send + Sync>>>,
    pub detect: Mutex<Detect>,
    /// Daemon uptime in milliseconds at the last output and input; 0 = never.
    pub last_output: AtomicU64,
    pub last_input: AtomicU64,
    /// How many times something was typed into the pane.
    pub typed: AtomicU64,
    /// The pane's text just before the last command was sent to it through
    /// the API. `pane.wait_output` treats only later lines as new, so a
    /// command that answers before the wait begins is not missed.
    baseline: Mutex<Option<Vec<String>>>,
}

pub struct SpawnSpec {
    pub id: String,
    pub tab: String,
    pub workspace: String,
    pub session: String,
    pub command: Option<Vec<String>>,
    pub cwd: PathBuf,
    pub env: BTreeMap<String, String>,
    pub title: Option<String>,
    pub rows: u16,
    pub cols: u16,
}

fn internal(e: impl std::fmt::Display) -> RpcError {
    RpcError::internal(e.to_string())
}

/// The `agent-ctl` next to this daemon's binary, and the directory of both.
fn companion_cli() -> Option<(std::path::PathBuf, std::path::PathBuf)> {
    let dir = std::env::current_exe().ok()?.parent()?.to_path_buf();
    let ctl = dir.join(format!("agent-ctl{}", std::env::consts::EXE_SUFFIX));
    ctl.is_file().then_some((ctl, dir))
}

/// Opens a PTY, starts the command in it and begins reading its output.
pub fn spawn(shared: &Arc<Shared>, spec: SpawnSpec) -> Result<Arc<Pane>, RpcError> {
    let cfg = shared.config();
    let (argv, is_shell) = match spec.command {
        Some(command) if !command.is_empty() => (command, false),
        _ => {
            let shell = cfg.loaded.config.shell.clone().unwrap_or_else(paddock_config::default_shell);
            (vec![shell], true)
        }
    };
    if !spec.cwd.is_dir() {
        return Err(RpcError::invalid_params(format!("not a directory: {}", spec.cwd.display())));
    }
    let rows = spec.rows.max(2);
    let cols = spec.cols.max(2);
    let pair =
        native_pty_system().openpty(PtySize { rows, cols, pixel_width: 0, pixel_height: 0 }).map_err(internal)?;

    let mut command = CommandBuilder::new(&argv[0]);
    command.args(&argv[1..]);
    command.cwd(&spec.cwd);
    command.env("TERM", "xterm-256color");
    command.env("COLORTERM", "truecolor");
    command.env(env::INSIDE, "1");
    command.env(env::SOCKET, &shared.socket);
    command.env(env::PANE, &spec.id);
    command.env(env::TAB, &spec.tab);
    command.env(env::WORKSPACE, &spec.workspace);
    command.env(env::SESSION, &spec.session);
    if let Some((ctl, dir)) = companion_cli() {
        // `agent-ctl` works inside a pane even when it is not installed on
        // PATH. Last in the list, so an installed one still wins.
        let path = command.get_env("PATH").map(|p| p.to_os_string()).unwrap_or_default();
        let mut dirs: Vec<std::path::PathBuf> = std::env::split_paths(&path).collect();
        if !dirs.contains(&dir) {
            dirs.push(dir);
            if let Ok(joined) = std::env::join_paths(dirs) {
                command.env("PATH", joined);
            }
        }
        command.env(env::CTL, ctl);
    }
    for (key, value) in &spec.env {
        command.env(key, value);
    }

    let child = pair
        .slave
        .spawn_command(command)
        .map_err(|e| RpcError::invalid_params(format!("cannot start `{}`: {e}", argv.join(" "))))?;
    drop(pair.slave);
    let mut reader = pair.master.try_clone_reader().map_err(internal)?;
    let writer = pair.master.take_writer().map_err(internal)?;

    let default_title = argv[0].rsplit(['/', '\\']).next().unwrap_or(&argv[0]).to_string();
    let scrollback = cfg.loaded.config.scrollback_lines as usize;
    let pane = Arc::new(Pane {
        id: spec.id.clone(),
        meta: Mutex::new(PaneMeta {
            tab: spec.tab,
            workspace: spec.workspace,
            session: spec.session,
            title_fixed: spec.title.is_some(),
            title: spec.title.unwrap_or(default_title),
            cwd: spec.cwd.to_string_lossy().into_owned(),
            command: argv,
            pid: child.process_id(),
            rows,
            cols,
            alive: true,
            exit_code: None,
            created_at_ms: paddock_proto::now_ms(),
            is_shell,
        }),
        term: Mutex::new(Term {
            parser: vt100::Parser::new_with_callbacks(rows, cols, scrollback, OscSink::default()),
            seq: 0,
        }),
        scrollback,
        writer: Mutex::new(Some(writer)),
        master: Mutex::new(Some(pair.master)),
        child: Mutex::new(Some(child)),
        detect: Mutex::new(Detect::new()),
        last_output: AtomicU64::new(0),
        last_input: AtomicU64::new(0),
        typed: AtomicU64::new(0),
        baseline: Mutex::new(None),
    });

    let reader_pane = pane.clone();
    let reader_shared = shared.clone();
    std::thread::Builder::new()
        .name(format!("pty-{}", pane.id))
        .spawn(move || {
            let mut buf = [0u8; 8192];
            loop {
                match reader.read(&mut buf) {
                    Ok(0) | Err(_) => break,
                    Ok(n) => reader_pane.on_output(&reader_shared, &buf[..n]),
                }
            }
            reader_shared.kick();
        })
        .map_err(internal)?;
    Ok(pane)
}

impl Pane {
    /// Called on the pane's reader thread for every chunk the program writes.
    fn on_output(&self, shared: &Shared, bytes: &[u8]) {
        let (seq, reports, title) = {
            let mut term = self.term.lock().unwrap();
            term.parser.process(bytes);
            term.seq += 1;
            let seq = term.seq;
            let sink = term.parser.callbacks_mut();
            (seq, std::mem::take(&mut sink.reports), sink.title.take())
        };
        self.last_output.store(shared.uptime_ms().max(1), Ordering::Relaxed);

        if let Some(title) = title {
            let mut meta = self.meta.lock().unwrap();
            if !meta.title_fixed && !title.trim().is_empty() && meta.title != title {
                meta.title = title;
                drop(meta);
                shared.touch("pane.title");
            }
        }
        if !reports.is_empty() {
            let mut detect = self.detect.lock().unwrap();
            for report in reports {
                detect.apply_report(report, paddock_proto::StateSource::Osc);
            }
            drop(detect);
            shared.kick();
        }
        if shared.hub.wants_output() {
            shared.hub.publish(&Event::PaneOutput {
                pane: self.id.clone(),
                seq,
                data: base64::engine::general_purpose::STANDARD.encode(bytes),
            });
        }
        shared.output_seen();
    }

    pub fn is_alive(&self) -> bool {
        self.meta.lock().unwrap().alive
    }

    /// Sends bytes to the program, as if typed.
    pub fn write(&self, shared: &Shared, bytes: &[u8]) -> Result<u32, RpcError> {
        if bytes.is_empty() {
            return Ok(0);
        }
        let mut writer = self.writer.lock().unwrap();
        let Some(w) = writer.as_mut() else {
            return Err(RpcError::new(paddock_proto::ErrorKind::PaneDead, format!("pane {} has exited", self.id)));
        };
        w.write_all(bytes)
            .and_then(|_| w.flush())
            .map_err(|e| RpcError::new(paddock_proto::ErrorKind::PaneDead, format!("pane {}: {e}", self.id)))?;
        self.last_input.store(shared.uptime_ms().max(1), Ordering::Relaxed);
        self.typed.fetch_add(1, Ordering::Relaxed);
        Ok(bytes.len() as u32)
    }

    /// Remembers what the pane shows now. Call it right before sending a
    /// command whose output someone may wait for.
    pub fn mark_baseline(&self) {
        let lines = self.read_text(BASELINE_LINES, ReadSource::RecentUnwrapped);
        *self.baseline.lock().unwrap() = Some(lines);
    }

    /// The text recorded by the last `mark_baseline`.
    pub fn baseline(&self) -> Option<Vec<String>> {
        self.baseline.lock().unwrap().clone()
    }

    /// Whether the program has asked the terminal for bracketed paste.
    pub fn bracketed_paste(&self) -> bool {
        self.term.lock().unwrap().parser.screen().bracketed_paste()
    }

    pub fn resize(&self, shared: &Shared, rows: u16, cols: u16) -> Result<(), RpcError> {
        let rows = rows.clamp(2, 1000);
        let cols = cols.clamp(2, 2000);
        {
            let mut meta = self.meta.lock().unwrap();
            if meta.rows == rows && meta.cols == cols {
                return Ok(());
            }
            meta.rows = rows;
            meta.cols = cols;
        }
        {
            // The emulator first: whatever the program writes because of the
            // new size then finds it in place.
            let mut term = self.term.lock().unwrap();
            let scrollback = self.scrollback;
            crate::reflow::resize(&mut term.parser, rows, cols, |rows, cols| {
                vt100::Parser::new_with_callbacks(rows, cols, scrollback, OscSink::default())
            });
        }
        if let Some(master) = self.master.lock().unwrap().as_ref() {
            master.resize(PtySize { rows, cols, pixel_width: 0, pixel_height: 0 }).map_err(internal)?;
        }
        // Programs repaint after a resize. Count it like a keystroke so the
        // repaint is not mistaken for the agent doing work.
        self.last_input.store(shared.uptime_ms().max(1), Ordering::Relaxed);
        shared.hub.publish(&Event::PaneResized { pane: self.id.clone(), rows, cols });
        Ok(())
    }

    /// Process group in the foreground of the pane's terminal.
    #[cfg(unix)]
    pub fn foreground_pgid(&self) -> Option<i32> {
        self.master.lock().unwrap().as_ref().and_then(|m| m.process_group_leader())
    }

    #[cfg(not(unix))]
    pub fn foreground_pgid(&self) -> Option<i32> {
        None
    }

    /// Checks whether the process has ended. Returns the exit code the first
    /// time it sees that it has.
    pub fn poll_exit(&self) -> Option<Option<i32>> {
        let mut child = self.child.lock().unwrap();
        let status = match child.as_mut()?.try_wait() {
            Ok(Some(status)) => status,
            _ => return None,
        };
        *child = None;
        drop(child);
        let code = status.exit_code() as i32;
        let mut meta = self.meta.lock().unwrap();
        meta.alive = false;
        meta.exit_code = Some(code);
        drop(meta);
        // Nothing can be written any more; the terminal itself stays so the
        // last output can still be read.
        *self.writer.lock().unwrap() = None;
        Some(Some(code))
    }

    /// Hangs up the terminal and makes sure the process goes away.
    pub fn close(&self) {
        *self.writer.lock().unwrap() = None;
        // Dropping the master hangs up the terminal: the kernel sends SIGHUP
        // to the foreground process group.
        *self.master.lock().unwrap() = None;
        let child = self.child.lock().unwrap().take();
        if let Some(mut child) = child {
            std::thread::spawn(move || {
                for _ in 0..20 {
                    if matches!(child.try_wait(), Ok(Some(_))) {
                        return;
                    }
                    std::thread::sleep(std::time::Duration::from_millis(50));
                }
                let _ = child.kill();
                let _ = child.wait();
            });
        }
        let mut meta = self.meta.lock().unwrap();
        meta.alive = false;
    }

    /// The pane's screen as escape sequences.
    pub fn snapshot(&self, scrollback: u32) -> PaneSnapshot {
        let mut term = self.term.lock().unwrap();
        let seq = term.seq;
        let screen = term.parser.screen_mut();
        screen.set_scrollback(usize::MAX);
        let scrollback_len = screen.scrollback();
        let offset = (scrollback as usize).min(scrollback_len);
        screen.set_scrollback(offset);
        let mut data = Vec::new();
        if screen.alternate_screen() {
            data.extend_from_slice(b"\x1b[?1049h");
        }
        data.extend_from_slice(&screen.state_formatted());
        let (rows, cols) = screen.size();
        let (cursor_row, cursor_col) = screen.cursor_position();
        let snapshot = PaneSnapshot {
            pane: self.id.clone(),
            rows,
            cols,
            data: base64::engine::general_purpose::STANDARD.encode(&data),
            seq,
            alternate_screen: screen.alternate_screen(),
            cursor_row,
            cursor_col,
            hide_cursor: screen.hide_cursor() || offset > 0,
            scrollback_len: scrollback_len as u32,
            scrollback: offset as u32,
        };
        screen.set_scrollback(0);
        snapshot
    }

    /// Text of the pane, newest `max_lines` lines.
    pub fn read_text(&self, max_lines: usize, source: ReadSource) -> Vec<String> {
        let mut term = self.term.lock().unwrap();
        let screen = term.parser.screen_mut();
        let (rows, cols) = screen.size();
        let rows = rows as usize;
        let unwrap = source == ReadSource::RecentUnwrapped;

        // Physical rows, oldest first, each with its "continues on the next
        // row" flag.
        let mut physical: Vec<(String, bool)> = Vec::new();
        let window = |screen: &vt100::Screen, take: usize| -> Vec<(String, bool)> {
            screen.rows(0, cols).enumerate().take(take).map(|(i, text)| (text, screen.row_wrapped(i as u16))).collect()
        };

        if source == ReadSource::Visible {
            screen.set_scrollback(0);
            physical = window(screen, rows);
        } else {
            screen.set_scrollback(usize::MAX);
            let total = screen.scrollback();
            // Walk up from the live screen one screenful at a time until
            // there are enough lines. A logical line can span several rows,
            // so keep a margin before stopping.
            let mut offset = 0usize;
            loop {
                screen.set_scrollback(offset);
                // With `offset` rows scrolled back the window starts at
                // row `total - offset`. The previous window started `rows`
                // lower, except for the last step, which may overlap it.
                let rest = total % rows;
                let take = if offset > 0 && offset == total && rest != 0 { rest } else { rows };
                let mut chunk = window(screen, take);
                chunk.append(&mut physical);
                physical = chunk;
                let logical = physical.iter().filter(|(_, wrapped)| !*wrapped || !unwrap).count();
                if offset >= total || logical > max_lines + rows {
                    break;
                }
                offset = (offset + rows).min(total);
            }
            screen.set_scrollback(0);
        }
        drop(term);

        let mut lines: Vec<String> = Vec::new();
        let mut current = String::new();
        let mut continuing = false;
        for (text, wrapped) in physical {
            if unwrap {
                if continuing {
                    current.push_str(&text);
                } else {
                    current = text;
                }
                if wrapped {
                    continuing = true;
                } else {
                    lines.push(std::mem::take(&mut current).trim_end().to_string());
                    continuing = false;
                }
            } else {
                lines.push(text.trim_end().to_string());
            }
        }
        if continuing {
            lines.push(current.trim_end().to_string());
        }
        while lines.last().is_some_and(|l| l.is_empty()) {
            lines.pop();
        }
        let skip = lines.len().saturating_sub(max_lines);
        lines.split_off(skip)
    }

    /// The last `max` non-empty lines on the visible screen. This is what
    /// screen rules are matched against.
    pub fn bottom_region(&self, max: usize) -> Vec<String> {
        let term = self.term.lock().unwrap();
        let screen = term.parser.screen();
        let (_, cols) = screen.size();
        let mut lines: Vec<String> =
            screen.rows(0, cols).map(|l| l.trim_end().to_string()).filter(|l| !l.trim().is_empty()).collect();
        let skip = lines.len().saturating_sub(max);
        lines.split_off(skip)
    }
}
