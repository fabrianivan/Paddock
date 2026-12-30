//! Selecting text with the mouse and putting it on the clipboard.
//!
//! The UI takes over the mouse, so the terminal's own selection would run
//! straight across the sidebar and neighbouring panes. This one stays inside
//! a pane, joins lines the pane only wrapped, and works on scrolled-back text.

use base64::Engine as _;
use std::io::Write;
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

/// Two clicks on one spot within this time select a word, three a line.
const MULTI_CLICK: Duration = Duration::from_millis(400);

pub type Cell = (u16, u16);

pub struct Selection {
    pub pane: String,
    /// The screen as it was when the button went down, so that output
    /// arriving meanwhile does not move the text under the pointer.
    pub screen: vt100::Screen,
    anchor: Cell,
    head: Cell,
    /// A click alone selects nothing.
    pub dragged: bool,
}

impl Selection {
    pub fn new(pane: String, screen: vt100::Screen, at: Cell) -> Selection {
        Selection { pane, screen, anchor: at, head: at, dragged: false }
    }

    pub fn drag_to(&mut self, at: Cell) {
        if at != self.head {
            self.head = at;
            self.dragged = true;
        }
    }

    /// First and last selected cell, both included, in reading order.
    pub fn range(&self) -> (Cell, Cell) {
        (self.anchor.min(self.head), self.anchor.max(self.head))
    }

    pub fn contains(&self, cell: Cell) -> bool {
        let (start, end) = self.range();
        self.dragged && cell >= start && cell <= end
    }

    pub fn text(&self) -> String {
        let (start, end) = self.range();
        // A wide character owns two cells; take it whole from either.
        let end_col = match self.screen.cell(end.0, end.1) {
            Some(cell) if cell.is_wide() => end.1 + 2,
            _ => end.1 + 1,
        };
        let start_col = match self.screen.cell(start.0, start.1) {
            Some(cell) if cell.is_wide_continuation() => start.1.saturating_sub(1),
            _ => start.1,
        };
        let text = self.screen.contents_between(start.0, start_col, end.0, end_col);
        text.lines().map(str::trim_end).collect::<Vec<_>>().join("\n")
    }

    /// Grows a click into the word under it. Paths and URLs count as words.
    pub fn word(&mut self) {
        let (row, col) = self.anchor;
        let (_, cols) = self.screen.size();
        let part = |c: u16| {
            self.screen.cell(row, c).is_some_and(|cell| {
                cell.is_wide_continuation()
                    || cell.contents().chars().any(|ch| ch.is_alphanumeric() || "_-./~:@%+=#?&".contains(ch))
            })
        };
        if !part(col) {
            return;
        }
        let first = (0..col).rev().take_while(|c| part(*c)).last().unwrap_or(col);
        let last = (col + 1..cols).take_while(|c| part(*c)).last().unwrap_or(col);
        self.anchor = (row, first);
        self.head = (row, last);
        self.dragged = true;
    }

    /// Grows a click into its line, with the rows it wrapped over.
    pub fn line(&mut self) {
        let (rows, cols) = self.screen.size();
        let mut first = self.anchor.0;
        while first > 0 && self.screen.row_wrapped(first - 1) {
            first -= 1;
        }
        let mut last = self.anchor.0;
        while last + 1 < rows && self.screen.row_wrapped(last) {
            last += 1;
        }
        self.anchor = (first, 0);
        self.head = (last, cols.saturating_sub(1));
        self.dragged = true;
    }
}

/// Counts clicks that follow each other on the same spot.
#[derive(Default)]
pub struct Clicks {
    last: Option<(u16, u16, Instant)>,
    count: u8,
}

impl Clicks {
    pub fn press(&mut self, x: u16, y: u16) -> u8 {
        let again = self.last.is_some_and(|(px, py, at)| (px, py) == (x, y) && at.elapsed() < MULTI_CLICK);
        self.count = if again && self.count < 3 { self.count + 1 } else { 1 };
        self.last = Some((x, y, Instant::now()));
        self.count
    }
}

/// Copies through the terminal (OSC 52, which also works over ssh) and, on
/// this machine, through its clipboard program: Terminal.app and some others
/// do not know the sequence. `command` replaces both.
pub fn copy(text: &str, command: Option<&str>) -> Result<(), String> {
    if let Some(command) = command {
        return pipe("sh", &["-c", command], text).map_err(|e| format!("{command}: {e}"));
    }
    let encoded = base64::engine::general_purpose::STANDARD.encode(text);
    let mut out = std::io::stdout();
    write!(out, "\x1b]52;c;{encoded}\x07").and_then(|_| out.flush()).map_err(|e| e.to_string())?;
    let set = |name: &str| std::env::var_os(name).is_some_and(|v| !v.is_empty());
    if set("SSH_CONNECTION") || set("SSH_TTY") {
        return Ok(());
    }
    // Best effort: the sequence above may already have done it.
    if cfg!(target_os = "macos") {
        let _ = pipe("pbcopy", &[], text);
    } else if set("WAYLAND_DISPLAY") {
        let _ = pipe("wl-copy", &[], text);
    } else if set("DISPLAY") {
        let _ = pipe("xclip", &["-selection", "clipboard"], text);
    }
    Ok(())
}

fn pipe(program: &str, args: &[&str], text: &str) -> std::io::Result<()> {
    let mut child =
        Command::new(program).args(args).stdin(Stdio::piped()).stdout(Stdio::null()).stderr(Stdio::null()).spawn()?;
    let stdin = child.stdin.take();
    let text = text.to_string();
    // A command that is slow to read must not hold up the UI.
    std::thread::spawn(move || {
        if let Some(mut stdin) = stdin {
            let _ = stdin.write_all(text.as_bytes());
        }
        let _ = child.wait();
    });
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn screen(rows: u16, cols: u16, text: &str) -> vt100::Screen {
        let mut parser = vt100::Parser::new(rows, cols, 0);
        parser.process(text.as_bytes());
        parser.screen().clone()
    }

    fn select(screen: vt100::Screen, from: Cell, to: Cell) -> String {
        let mut s = Selection::new("p1".into(), screen, from);
        s.drag_to(to);
        s.text()
    }

    #[test]
    fn a_drag_copies_what_it_covers_in_either_direction() {
        let s = screen(4, 20, "first line\r\nsecond line\r\nthird");
        assert_eq!(select(s.clone(), (0, 6), (1, 5)), "line\nsecond");
        assert_eq!(select(s.clone(), (1, 5), (0, 6)), "line\nsecond");
        assert_eq!(select(s.clone(), (1, 0), (1, 19)), "second line", "no trailing blanks");
        let click = Selection::new("p1".into(), s, (0, 0));
        assert!(!click.dragged && !click.contains((0, 0)));
    }

    #[test]
    fn wrapped_lines_are_joined_and_wide_characters_stay_whole() {
        let s = screen(4, 10, "0123456789abcdef\r\nend");
        assert_eq!(select(s, (0, 0), (2, 2)), "0123456789abcdef\nend");
        let s = screen(2, 10, "a日本b");
        assert_eq!(select(s.clone(), (0, 2), (0, 3)), "日本");
        assert_eq!(select(s, (0, 0), (0, 1)), "a日");
    }

    #[test]
    fn double_click_takes_a_word_and_triple_a_line() {
        let s = screen(4, 24, "see src/main.rs:12, then\r\n0123456789012345678901234567");
        let mut word = Selection::new("p1".into(), s.clone(), (0, 8));
        word.word();
        assert_eq!(word.text(), "src/main.rs:12");
        let mut blank = Selection::new("p1".into(), s.clone(), (0, 3));
        blank.word();
        assert!(!blank.dragged);
        let mut line = Selection::new("p1".into(), s, (2, 1));
        line.line();
        assert_eq!(line.text(), "0123456789012345678901234567");
        let mut clicks = Clicks::default();
        assert_eq!((clicks.press(1, 1), clicks.press(1, 1), clicks.press(1, 1)), (1, 2, 3));
        assert_eq!(clicks.press(2, 1), 1);
    }
}
