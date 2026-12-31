//! Resizing a pane's emulator without losing text.
//!
//! The emulator's own resize cuts rows at the new width and drops the bottom
//! rows when the screen gets lower, for good. Here the text is laid out again
//! instead, as terminals do: lines that wrapped are joined and wrapped anew,
//! and rows that no longer fit go up into the scrollback.
//!
//! One limit comes from the emulator: a row left one column short because a
//! double-width character did not fit is not marked as wrapped, so a line
//! stays broken there. No text is lost.

use std::fmt::Write as _;
use vt100::{Color, Parser, Screen};

/// One line as the program printed it, however many rows it takes.
#[derive(Default)]
struct Line {
    cells: Vec<Cell>,
}

#[derive(Clone, PartialEq, Default)]
struct Style {
    fg: Color,
    bg: Color,
    bold: bool,
    dim: bool,
    italic: bool,
    underline: bool,
    inverse: bool,
}

struct Cell {
    /// Empty for a cell nothing was printed in.
    text: String,
    wide: bool,
    style: Style,
}

impl Cell {
    fn width(&self) -> usize {
        1 + usize::from(self.wide)
    }
}

impl Line {
    /// How many rows the first `cells` cells take at this width, and the
    /// column after the last of them.
    fn layout(&self, cells: usize, cols: usize) -> (usize, usize) {
        let (mut rows, mut col) = (1, 0);
        for cell in self.cells.iter().take(cells) {
            if col + cell.width() > cols {
                rows += 1;
                col = 0;
            }
            col += cell.width();
        }
        (rows, col)
    }
}

/// Where the cursor is: a line, and how many of its cells come before it.
struct Cursor {
    line: usize,
    cell: usize,
}

struct Text {
    lines: Vec<Line>,
    cursor: Cursor,
    /// The first line that starts on the screen rather than in the scrollback.
    first_on_screen: usize,
    /// Whether the text reached the bottom of the screen.
    full: bool,
}

fn style_of(cell: &vt100::Cell) -> Style {
    Style {
        fg: cell.fgcolor(),
        bg: cell.bgcolor(),
        bold: cell.bold(),
        dim: cell.dim(),
        italic: cell.italic(),
        underline: cell.underline(),
        inverse: cell.inverse(),
    }
}

/// Reads the grid that is showing, with its scrollback.
fn read(screen: &mut Screen) -> Text {
    let (rows, cols) = screen.size();
    let (cursor_row, cursor_col) = screen.cursor_position();
    screen.set_scrollback(usize::MAX);
    let above = screen.scrollback();

    let mut text =
        Text { lines: Vec::new(), cursor: Cursor { line: 0, cell: 0 }, first_on_screen: usize::MAX, full: false };
    let mut line = Line::default();
    let mut continues = false;
    let mut last_used = 0;
    let total = above + rows as usize;
    let mut shown = usize::MAX;
    for index in 0..total {
        // Row `index` counted from the oldest. The window over the scrollback
        // moves a screenful at a time.
        let window = (index / rows as usize * rows as usize).min(above);
        if window != shown {
            screen.set_scrollback(above - window);
            shown = window;
        }
        let row = (index - window) as u16;
        let on_screen = index.checked_sub(above);
        if !continues && on_screen.is_some() && text.first_on_screen == usize::MAX {
            text.first_on_screen = text.lines.len();
        }
        let before = line.cells.len();
        let has_cursor = on_screen == Some(cursor_row as usize);
        let mut kept = before;
        for col in 0..cols {
            let Some(cell) = screen.cell(row, col) else { break };
            if has_cursor && col == cursor_col {
                text.cursor = Cursor { line: text.lines.len(), cell: line.cells.len() };
                kept = kept.max(line.cells.len());
            }
            if cell.is_wide_continuation() {
                continue;
            }
            line.cells.push(Cell { text: cell.contents().to_string(), wide: cell.is_wide(), style: style_of(cell) });
            if cell.has_contents() {
                kept = line.cells.len();
            }
        }
        if has_cursor && cursor_col >= cols {
            text.cursor = Cursor { line: text.lines.len(), cell: line.cells.len() };
            kept = line.cells.len();
        }
        // Nothing was printed in the rest of the row.
        line.cells.truncate(kept);
        if kept > before || has_cursor {
            last_used = index;
        }
        continues = screen.row_wrapped(row);
        if !continues {
            text.lines.push(std::mem::take(&mut line));
        }
    }
    if continues {
        text.lines.push(line);
    }
    screen.set_scrollback(0);
    text.full = last_used + 1 == total;
    let end = text.lines.iter().rposition(|l| !l.cells.is_empty()).map_or(0, |i| i + 1).max(text.cursor.line + 1);
    text.lines.truncate(end);
    text.first_on_screen = text.first_on_screen.min(end);
    text
}

fn color(out: &mut String, c: Color, base: u8) {
    let _ = match c {
        Color::Default => Ok(()),
        Color::Idx(i) => write!(out, ";{};5;{i}", base + 8),
        Color::Rgb(r, g, b) => write!(out, ";{};2;{r};{g};{b}", base + 8),
    };
}

fn sgr(style: &Style) -> String {
    let mut out = String::from("\x1b[0");
    for (on, code) in [(style.bold, 1), (style.dim, 2), (style.italic, 3), (style.underline, 4), (style.inverse, 7)] {
        if on {
            let _ = write!(out, ";{code}");
        }
    }
    color(&mut out, style.fg, 30);
    color(&mut out, style.bg, 40);
    out.push('m');
    out
}

/// Prints the text into an empty emulator of the new size and puts the cursor
/// back where it was in it.
fn write<C: vt100::Callbacks>(text: &Text, to: &mut Parser<C>) {
    let (rows, cols) = to.screen().size();
    let (rows, cols) = (rows as usize, cols as usize);
    let heights: Vec<usize> = text.lines.iter().map(|l| l.layout(l.cells.len(), cols).0).collect();
    let screen_height: usize = heights[text.first_on_screen..].iter().sum();
    let height: usize = heights.iter().sum();
    // A screen that was not full (after `clear`, for example) keeps its first
    // line at the top; otherwise the bottom stays at the bottom.
    let pad = if text.full || text.first_on_screen == 0 { 0 } else { rows.saturating_sub(screen_height) };

    let mut out = String::new();
    let mut style = Style::default();
    for (i, line) in text.lines.iter().enumerate() {
        if i > 0 {
            out.push_str("\r\n");
        }
        for cell in &line.cells {
            if cell.style != style {
                out.push_str(&sgr(&cell.style));
                style = cell.style.clone();
            }
            out.push_str(if cell.text.is_empty() { " " } else { &cell.text });
        }
        if style != Style::default() {
            // New rows are filled with the current background.
            out.push_str("\x1b[0m");
            style = Style::default();
        }
        if out.len() > 1 << 16 {
            to.process(out.as_bytes());
            out.clear();
        }
    }
    out.push_str(&"\r\n".repeat(pad));
    to.process(out.as_bytes());

    let line = &text.lines[text.cursor.line];
    let natural = pad == 0 && text.cursor.line + 1 == text.lines.len() && text.cursor.cell == line.cells.len();
    if !natural {
        let (cursor_rows, col) = match line.cells.get(text.cursor.cell) {
            // On a character: wherever that one goes.
            Some(under) => {
                let (row, end) = line.layout(text.cursor.cell + 1, cols);
                (row, end - under.width())
            }
            None => line.layout(text.cursor.cell, cols),
        };
        let index = heights[..text.cursor.line].iter().sum::<usize>() + cursor_rows - 1;
        let top = (height + pad).saturating_sub(rows);
        to.process(format!("\x1b[{};{}H", index.saturating_sub(top) + 1, col.min(cols - 1) + 1).as_bytes());
    }
}

/// Gives the emulator a new size. `fresh` makes an empty one of a given size.
pub fn resize<C: vt100::Callbacks>(
    parser: &mut Parser<C>,
    rows: u16,
    cols: u16,
    fresh: impl Fn(u16, u16) -> Parser<C>,
) {
    if parser.screen().size() == (rows, cols) {
        return;
    }
    let mut next = fresh(rows, cols);
    let modes = parser.screen().input_mode_formatted();
    let attributes = parser.screen().attributes_formatted();
    let hidden = parser.screen().hide_cursor();
    let alternate = parser.screen().alternate_screen();
    if alternate {
        parser.process(b"\x1b[?47l"); // look at the normal screen underneath
    }
    write(&read(parser.screen_mut()), &mut next);
    if alternate {
        // A full-screen program draws itself again at the new size. Until it
        // has, show what fits of the old picture.
        parser.process(b"\x1b[?47h");
        parser.screen_mut().set_size(rows, cols);
        next.process(b"\x1b[?1049h");
        next.process(&parser.screen().contents_formatted());
    }
    next.process(&modes);
    next.process(&attributes);
    if hidden {
        next.process(b"\x1b[?25l");
    }
    *parser = next;
}

#[cfg(test)]
mod tests {
    use super::*;

    fn term(rows: u16, cols: u16, input: &str) -> Parser {
        let mut p = Parser::new(rows, cols, 1000);
        p.process(input.as_bytes());
        p
    }

    fn to(p: &mut Parser, rows: u16, cols: u16) {
        resize(p, rows, cols, |r, c| Parser::new(r, c, 1000));
        assert_eq!(p.screen().size(), (rows, cols));
    }

    fn all(p: &mut Parser) -> String {
        let (rows, cols) = p.screen().size();
        p.screen_mut().set_scrollback(usize::MAX);
        let above = p.screen().scrollback();
        let mut out = String::new();
        for i in 0..above {
            p.screen_mut().set_scrollback(above - i);
            out.push_str(&p.screen().rows(0, cols).next().unwrap());
            out.push(if p.screen().row_wrapped(0) { '~' } else { '|' });
        }
        p.screen_mut().set_scrollback(0);
        out.push('#');
        for (i, row) in p.screen().rows(0, cols).take(rows as usize).enumerate() {
            out.push_str(&row);
            out.push(if p.screen().row_wrapped(i as u16) { '~' } else { '|' });
        }
        out
    }

    #[test]
    fn narrower_and_back_keeps_every_character() {
        let mut p = term(4, 20, "one two three four\r\n$ ");
        to(&mut p, 4, 10);
        assert_eq!(all(&mut p), "#one two th~ree four|$ ||");
        assert_eq!(p.screen().cursor_position(), (2, 2));
        to(&mut p, 4, 20);
        assert_eq!(all(&mut p), "#one two three four|$ |||");
        assert_eq!(p.screen().cursor_position(), (1, 2));
    }

    #[test]
    fn a_lower_screen_keeps_the_newest_rows() {
        let mut p = term(4, 10, "a\r\nb\r\nc\r\n$ ");
        to(&mut p, 2, 10);
        assert_eq!(all(&mut p), "a|b|#c|$ |");
        assert_eq!(p.screen().cursor_position(), (1, 2));
        to(&mut p, 4, 10);
        assert_eq!(all(&mut p), "#a|b|c|$ |");
        assert_eq!(p.screen().cursor_position(), (3, 2));
    }

    #[test]
    fn a_cleared_screen_does_not_pull_the_past_back() {
        let mut p = term(3, 10, "1\r\n2\r\n3\r\n4\r\n5\x1b[2J\x1b[H$ ");
        assert_eq!(all(&mut p), "1|2|#$ |||");
        to(&mut p, 5, 8);
        assert_eq!(all(&mut p), "1|2|#$ |||||");
        assert_eq!(p.screen().cursor_position(), (0, 2));
    }

    #[test]
    fn colours_wide_characters_and_gaps_survive() {
        let mut p = term(3, 12, "\x1b[1;31mred\x1b[0m \x1b[48;2;1;2;3m日本語\x1b[0m\x1b[3Cx");
        to(&mut p, 3, 5);
        assert_eq!(all(&mut p), "#red |日本|語 x|");
        let cell = p.screen().cell(0, 0).unwrap();
        assert!(cell.bold() && cell.fgcolor() == Color::Idx(1));
        assert_eq!(p.screen().cell(1, 0).unwrap().bgcolor(), Color::Rgb(1, 2, 3));
        to(&mut p, 3, 14);
        assert_eq!(all(&mut p), "#red |日本|語 x|");
    }

    #[test]
    fn a_full_screen_program_and_what_is_under_it() {
        let mut p = term(3, 12, "$ vim a long name\x1b[?2004h\x1b[?1049h\x1b[HFILE\x1b[?1h\x1b[?25l");
        to(&mut p, 3, 6);
        assert!(p.screen().alternate_screen() && p.screen().hide_cursor());
        assert!(p.screen().application_cursor() && p.screen().bracketed_paste());
        assert_eq!(p.screen().rows(0, 6).next().unwrap(), "FILE");
        to(&mut p, 3, 20);
        p.process(b"\x1b[?1049l");
        assert_eq!(all(&mut p), "#$ vim a long name|||");
        assert_eq!(p.screen().cursor_position(), (0, 17));
    }

    #[test]
    fn a_cursor_in_the_middle_stays_on_its_character() {
        let mut p = term(4, 10, "abcdefghijklmn\r\nxyz\x1b[1;4H");
        to(&mut p, 8, 3);
        assert_eq!(p.screen().cursor_position().1, 0);
        p.process(b"D");
        to(&mut p, 4, 20);
        assert_eq!(all(&mut p), "#abcDefghijklmn|xyz|||");
        assert_eq!(p.screen().cursor_position(), (0, 4));
    }

    #[test]
    fn every_size_keeps_the_text() {
        let text = "the quick brown fox\r\n\r\n  jumps over the lazy dog\r\nend";
        let whole = |p: &mut Parser| all(p).replace(['~', '#'], "").trim_end_matches('|').to_string();
        let mut p = term(6, 40, text);
        let want = whole(&mut p);
        for (rows, cols) in [(6, 7), (2, 3), (9, 33), (2, 2), (30, 100), (2, 11), (5, 40)] {
            to(&mut p, rows, cols);
            assert_eq!(whole(&mut p), want, "{rows}x{cols}");
        }
    }
}
