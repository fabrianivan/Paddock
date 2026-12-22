//! The client's copy of each pane's screen.
//!
//! The daemon owns the real terminal. The UI keeps a small emulator per pane,
//! primed from a snapshot when it attaches and kept current by the stream of
//! output events. Nothing here is authoritative: throw it away and the next
//! snapshot rebuilds it.

use base64::Engine as _;
use paddock_proto::PaneSnapshot;
use ratatui::buffer::Buffer;
use ratatui::layout::Rect;
use ratatui::style::{Color, Modifier, Style};

pub struct PaneView {
    pub parser: vt100::Parser,
    /// Sequence number of the last output event applied.
    pub seq: u64,
    /// The size last asked of the daemon for this pane, so the same request
    /// is not sent on every frame.
    pub requested: Option<(u16, u16)>,
}

fn decode(data: &str) -> Vec<u8> {
    base64::engine::general_purpose::STANDARD.decode(data).unwrap_or_default()
}

impl PaneView {
    pub fn from_snapshot(snapshot: &PaneSnapshot) -> PaneView {
        let mut parser = vt100::Parser::new(snapshot.rows.max(1), snapshot.cols.max(1), 0);
        parser.process(&decode(&snapshot.data));
        PaneView { parser, seq: snapshot.seq, requested: None }
    }

    /// Applies one `pane.output` event. Events the snapshot already
    /// contained are skipped.
    pub fn feed(&mut self, seq: u64, data: &str) {
        if seq <= self.seq {
            return;
        }
        self.parser.process(&decode(data));
        self.seq = seq;
    }

    pub fn resize(&mut self, rows: u16, cols: u16) {
        if self.parser.screen().size() != (rows, cols) {
            self.parser.screen_mut().set_size(rows.max(1), cols.max(1));
        }
    }
}

fn color(c: vt100::Color) -> Color {
    match c {
        vt100::Color::Default => Color::Reset,
        vt100::Color::Idx(i) => Color::Indexed(i),
        vt100::Color::Rgb(r, g, b) => Color::Rgb(r, g, b),
    }
}

/// Paints an emulator's screen into `area`.
pub fn render_screen(screen: &vt100::Screen, area: Rect, buf: &mut Buffer) {
    let (rows, cols) = screen.size();
    for row in 0..rows.min(area.height) {
        let mut col = 0;
        while col < cols.min(area.width) {
            let Some(cell) = screen.cell(row, col) else { break };
            let Some(target) = buf.cell_mut((area.x + col, area.y + row)) else { break };
            if cell.is_wide_continuation() {
                // The wide character to the left covers this cell.
                target.reset();
                target.set_symbol("");
                col += 1;
                continue;
            }
            let mut style = Style::default().fg(color(cell.fgcolor())).bg(color(cell.bgcolor()));
            let mut modifier = Modifier::empty();
            if cell.bold() {
                modifier |= Modifier::BOLD;
            }
            if cell.dim() {
                modifier |= Modifier::DIM;
            }
            if cell.italic() {
                modifier |= Modifier::ITALIC;
            }
            if cell.underline() {
                modifier |= Modifier::UNDERLINED;
            }
            if cell.inverse() {
                modifier |= Modifier::REVERSED;
            }
            style = style.add_modifier(modifier);
            target.reset();
            if cell.has_contents() {
                target.set_symbol(cell.contents());
            } else {
                target.set_symbol(" ");
            }
            target.set_style(style);
            col += 1;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn text_of(buf: &Buffer, area: Rect) -> Vec<String> {
        (0..area.height)
            .map(|y| (0..area.width).map(|x| buf[(area.x + x, area.y + y)].symbol().to_string()).collect::<String>())
            .collect()
    }

    #[test]
    fn snapshot_then_stream_renders_text_and_colour() {
        let painted = b"\x1b[31mred\x1b[m plain";
        let snapshot = PaneSnapshot {
            pane: "p1".into(),
            rows: 3,
            cols: 12,
            data: base64::engine::general_purpose::STANDARD.encode(painted),
            seq: 5,
            alternate_screen: false,
            cursor_row: 0,
            cursor_col: 9,
            hide_cursor: false,
            scrollback_len: 0,
            scrollback: 0,
        };
        let mut view = PaneView::from_snapshot(&snapshot);
        // Already part of the snapshot: must not be applied twice.
        view.feed(5, &base64::engine::general_purpose::STANDARD.encode(b"DUPLICATE"));
        view.feed(6, &base64::engine::general_purpose::STANDARD.encode(b"\r\nnext"));
        let area = Rect::new(2, 1, 12, 3);
        let mut buf = Buffer::empty(Rect::new(0, 0, 20, 6));
        render_screen(view.parser.screen(), area, &mut buf);
        let lines = text_of(&buf, area);
        assert_eq!(lines[0], "red plain   ");
        assert_eq!(lines[1], "next        ");
        assert_eq!(buf[(2, 1)].fg, Color::Indexed(1));
        assert_eq!(buf[(6, 1)].fg, Color::Reset);
        // Nothing outside the pane's area is touched.
        assert_eq!(buf[(0, 0)].symbol(), " ");
    }

    #[test]
    fn a_pane_larger_than_its_area_is_clipped() {
        let mut parser = vt100::Parser::new(4, 10, 0);
        parser.process(b"0123456789\r\nabcdefghij");
        let area = Rect::new(0, 0, 4, 1);
        let mut buf = Buffer::empty(Rect::new(0, 0, 6, 2));
        render_screen(parser.screen(), area, &mut buf);
        assert_eq!(text_of(&buf, Rect::new(0, 0, 6, 2)), vec!["0123  ", "      "]);
    }
}
