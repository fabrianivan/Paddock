//! The UI itself, in a real terminal: keys and clicks go in, and what a person
//! would see comes out of a terminal emulator.
#![cfg(unix)]

use portable_pty::{native_pty_system, Child, CommandBuilder, PtySize};
use std::io::{Read, Write};
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

const ROWS: u16 = 30;
const COLS: u16 = 110;
const PREFIX: &str = "\x02";

struct Dirs {
    dir: PathBuf,
}

impl Dirs {
    fn new(name: &str) -> Dirs {
        let dir = std::env::temp_dir().join(format!("pdu-{}-{name}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(dir.join("config")).unwrap();
        std::fs::create_dir_all(dir.join("projects/shop")).unwrap();
        std::fs::create_dir_all(dir.join("projects/shipping")).unwrap();
        // Copies go to a file, so that the test leaves the clipboard alone.
        let config = serde_json::json!({
            "detection": { "poll_ms": 50, "process_poll_ms": 100 },
            "ui": { "copy_command": format!("cat > {}", dir.join("copied").display()) }
        });
        std::fs::write(dir.join("config/config.json"), config.to_string()).unwrap();
        let bin = Path::new(env!("CARGO_BIN_EXE_paddock")).parent().unwrap();
        for program in ["core-server", "agent-ctl"] {
            if !bin.join(program).exists() {
                let status = Command::new(env!("CARGO")).args(["build", "-p", program]).status().unwrap();
                assert!(status.success(), "could not build {program} for the UI tests");
            }
        }
        Dirs { dir }
    }

    fn env(&self) -> Vec<(&'static str, String)> {
        let path = |p: &str| self.dir.join(p).to_string_lossy().into_owned();
        vec![
            ("PADDOCK_SOCKET", path("s.sock")),
            ("PADDOCK_CONFIG_DIR", path("config")),
            ("PADDOCK_STATE_DIR", path("state")),
            ("SHELL", "/bin/sh".into()),
            ("PS1", "$ ".into()),
            ("TERM", "xterm-256color".into()),
            ("ENV", String::new()),
        ]
    }

    fn ctl(&self, args: &[&str]) -> String {
        let bin = Path::new(env!("CARGO_BIN_EXE_paddock")).with_file_name("agent-ctl");
        let output = Command::new(bin).args(args).envs(self.env()).env_remove("PADDOCK_PANE_ID").output().unwrap();
        String::from_utf8_lossy(&output.stdout).into_owned()
    }

    fn open(&self, args: &[&str]) -> Ui {
        let size = PtySize { rows: ROWS, cols: COLS, pixel_width: 0, pixel_height: 0 };
        let pair = native_pty_system().openpty(size).unwrap();
        let mut command = CommandBuilder::new(env!("CARGO_BIN_EXE_paddock"));
        command.args(args);
        command.cwd(self.dir.join("projects/shop"));
        for (key, value) in self.env() {
            command.env(key, value);
        }
        command.env_remove("PADDOCK_PANE_ID");
        let child = pair.slave.spawn_command(command).unwrap();
        let terminal = Arc::new(Mutex::new((vt100::Parser::new(ROWS, COLS, 0), Vec::new())));
        let mut reader = pair.master.try_clone_reader().unwrap();
        let writer = pair.master.take_writer().unwrap();
        let sink = terminal.clone();
        std::thread::spawn(move || {
            let mut buf = [0u8; 8192];
            while let Ok(n) = reader.read(&mut buf) {
                if n == 0 {
                    break;
                }
                let mut sink = sink.lock().unwrap();
                sink.0.process(&buf[..n]);
                sink.1.extend_from_slice(&buf[..n]);
            }
        });
        Ui { child, writer, terminal, _master: pair.master }
    }
}

impl Drop for Dirs {
    fn drop(&mut self) {
        self.ctl(&["server", "stop", "--force"]);
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

struct Ui {
    child: Box<dyn Child + Send + Sync>,
    writer: Box<dyn Write + Send>,
    /// The emulated screen, and every byte the UI wrote.
    terminal: Arc<Mutex<(vt100::Parser, Vec<u8>)>>,
    _master: Box<dyn portable_pty::MasterPty + Send>,
}

impl Ui {
    fn screen(&self) -> String {
        self.terminal.lock().unwrap().0.screen().contents()
    }

    fn wrote(&self, needle: &str) -> bool {
        String::from_utf8_lossy(&self.terminal.lock().unwrap().1).contains(needle)
    }

    fn until(&self, what: &str, mut condition: impl FnMut(&str) -> bool) {
        let deadline = Instant::now() + Duration::from_secs(20);
        while Instant::now() < deadline {
            if condition(&self.screen()) {
                return;
            }
            std::thread::sleep(Duration::from_millis(30));
        }
        panic!("timed out waiting for {what}; the screen shows:\n{}", self.screen());
    }

    fn shows(&self, text: &str) {
        self.until(&format!("`{text}`"), |s| s.contains(text));
    }

    fn hides(&self, text: &str) {
        self.until(&format!("`{text}` to go"), |s| !s.contains(text));
    }

    fn keys(&mut self, keys: &str) {
        self.writer.write_all(keys.as_bytes()).unwrap();
        self.writer.flush().unwrap();
        std::thread::sleep(Duration::from_millis(60));
    }

    /// A left click, at a 1-based column and row as terminals count them.
    fn click(&mut self, col: usize, row: usize) {
        self.keys(&format!("\x1b[<0;{col};{row}M\x1b[<0;{col};{row}m"));
    }

    fn ends(&mut self) {
        let deadline = Instant::now() + Duration::from_secs(10);
        while Instant::now() < deadline {
            if self.child.try_wait().unwrap().is_some() {
                return;
            }
            std::thread::sleep(Duration::from_millis(30));
        }
        panic!("the UI did not end:\n{}", self.screen());
    }
}

impl Drop for Ui {
    fn drop(&mut self) {
        let _ = self.child.kill();
    }
}

#[test]
fn a_person_can_split_run_copy_detach_and_come_back() {
    let dirs = Dirs::new("tour");
    let mut ui = dirs.open(&["."]);
    ui.shows("▸ shop");
    ui.shows("p1 sh ○ idle");
    ui.shows("ctrl+b ? help");

    // A running command names its pane, in the sidebar and on the border.
    ui.keys("printf 'one %s three\\n' two\r");
    ui.shows("one two three");
    ui.keys(&format!("{PREFIX}v"));
    ui.shows("p2 sh");
    ui.keys("sleep 300\r");
    ui.shows("p2 sleep 300 ● working");
    ui.shows("     ● sleep 300");

    // Splitting wraps a long line instead of cutting it, and closing the
    // split puts it back on one row.
    ui.keys(&format!("{PREFIX}h"));
    let long = "the start of a line that needs more room than half a window has to its end";
    ui.keys(&format!("echo {}\r", long.replace("room", "ro''om")));
    ui.shows("window has to");
    ui.until("the end of the line on the next row", |s| {
        s.lines().any(|l| l.contains("the start of a line") && !l.contains("to its end")) && s.contains("its end")
    });
    ui.keys(&format!("{PREFIX}z"));
    ui.shows(long);
    ui.keys(&format!("{PREFIX}z"));
    ui.until("the split again", |s| s.contains("● sleep 300") && !s.contains(long));
    ui.keys(&format!("{PREFIX}l"));

    // A double click in the other pane copies the word and focuses the pane.
    let screen = ui.screen();
    let (row, line) = screen.lines().enumerate().find(|(_, l)| l.contains("one two three")).unwrap();
    let col = line[..line.find("two").unwrap()].chars().count() + 1;
    ui.click(col, row + 1);
    ui.click(col, row + 1);
    ui.shows("copied 3 characters");
    let copied = dirs.dir.join("copied");
    ui.until("the copy", |_| std::fs::read_to_string(&copied).is_ok_and(|t| t == "two"));

    // Tabs, and the help.
    ui.keys(&format!("{PREFIX}c"));
    ui.shows("p3 sh");
    ui.keys(&format!("{PREFIX}?"));
    ui.shows("Split the focused pane; new pane on the right");
    ui.keys("\x1b");
    ui.hides("Split the focused pane");

    // An agent asks for something in the other tab.
    dirs.ctl(&["status", "set", "blocked", "--pane", "p1", "--agent", "claude", "--message", "Deploy now?"]);
    ui.shows("needs you in shop: Deploy now?");
    assert!(ui.wrote("needs you in shop: Deploy now?\x07"), "no notification was sent");
    ui.keys(&format!("{PREFIX}a"));
    ui.shows("▲ blocked");

    // Leaving keeps everything; coming back shows the same screen.
    ui.keys(&format!("{PREFIX}q"));
    ui.ends();
    assert!(dirs.ctl(&["tree"]).contains("sleep 300"));
    let ui = dirs.open(&[]);
    ui.shows("one two three");
    ui.shows("p2 sleep 300 ● working");
}

#[test]
fn dialogs_help_instead_of_getting_in_the_way() {
    let dirs = Dirs::new("dialogs");
    let mut ui = dirs.open(&["."]);
    ui.shows("p1 sh");

    // The list of kinds is readable to its end.
    ui.keys(&format!("{PREFIX}A"));
    ui.shows("Start agent");
    ui.shows("qwen");
    ui.keys("\x1b");
    ui.hides("Start agent");

    // Tab completes a directory: as far as it can, with the choices, then whole.
    ui.keys(&format!("{PREFIX}W"));
    ui.shows("New workspace");
    ui.keys("\x15");
    ui.keys(&format!("{}/s\t", dirs.dir.join("projects").display()));
    ui.shows("shipping shop");
    ui.keys("i\t\r");
    ui.shows("▸ shipping");

    // An agent that is not installed does not pass for an idle one, and a new
    // agent's pane has the focus.
    ui.keys(&format!("{PREFIX}A"));
    ui.shows("Start agent");
    ui.keys("goose helper\r");
    ui.shows("helper not running");
    ui.keys("echo typed-here\r");
    ui.until("the typing to land in the new pane", |s| {
        s.lines().any(|l| l.rfind("typed-here").is_some_and(|at| l[..at].chars().count() > 65))
    });
}
