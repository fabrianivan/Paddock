//! Turning a tab's split tree into rectangles on screen.

use paddock_proto::{Direction, Layout};
use ratatui::layout::Rect;

/// Smallest pane the UI will draw: a border and one cell.
const MIN: u16 = 3;

/// Assigns a rectangle to every pane of `layout` inside `area`.
pub fn place(layout: &Layout, area: Rect, out: &mut Vec<(String, Rect)>) {
    match layout {
        Layout::Pane { pane } => out.push((pane.clone(), area)),
        Layout::Split { direction, ratio, first, second } => {
            let total = match direction {
                Direction::Right => area.width,
                Direction::Down => area.height,
            };
            if total < 2 * MIN {
                // Not enough room for both: show the first only.
                place(first, area, out);
                return;
            }
            let a = ((total as f32 * ratio).round() as u16).clamp(MIN, total - MIN);
            let (ra, rb) = match direction {
                Direction::Right => (
                    Rect::new(area.x, area.y, a, area.height),
                    Rect::new(area.x + a, area.y, area.width - a, area.height),
                ),
                Direction::Down => (
                    Rect::new(area.x, area.y, area.width, a),
                    Rect::new(area.x, area.y + a, area.width, area.height - a),
                ),
            };
            place(first, ra, out);
            place(second, rb, out);
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Side {
    Left,
    Right,
    Up,
    Down,
}

/// The pane next to `from` in the given direction: the nearest one that
/// overlaps it on the other axis.
pub fn neighbour(rects: &[(String, Rect)], from: &str, side: Side) -> Option<String> {
    let (_, origin) = rects.iter().find(|(id, _)| id == from)?;
    let overlap = |a0: u16, a1: u16, b0: u16, b1: u16| a0.max(b0) < a1.min(b1);
    rects
        .iter()
        .filter(|(id, _)| id != from)
        .filter_map(|(id, r)| {
            let (ahead, distance, shares_axis) = match side {
                Side::Left => (
                    r.right() <= origin.left(),
                    origin.left().saturating_sub(r.right()),
                    overlap(r.top(), r.bottom(), origin.top(), origin.bottom()),
                ),
                Side::Right => (
                    r.left() >= origin.right(),
                    r.left().saturating_sub(origin.right()),
                    overlap(r.top(), r.bottom(), origin.top(), origin.bottom()),
                ),
                Side::Up => (
                    r.bottom() <= origin.top(),
                    origin.top().saturating_sub(r.bottom()),
                    overlap(r.left(), r.right(), origin.left(), origin.right()),
                ),
                Side::Down => (
                    r.top() >= origin.bottom(),
                    r.top().saturating_sub(origin.bottom()),
                    overlap(r.left(), r.right(), origin.left(), origin.right()),
                ),
            };
            (ahead && shares_axis).then_some((distance, id.clone()))
        })
        .min_by_key(|(distance, _)| *distance)
        .map(|(_, id)| id)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn leaf(id: &str) -> Box<Layout> {
        Box::new(Layout::Pane { pane: id.into() })
    }

    fn three() -> Layout {
        // p1 | (p2 over p3)
        Layout::Split {
            direction: Direction::Right,
            ratio: 0.5,
            first: leaf("p1"),
            second: Box::new(Layout::Split {
                direction: Direction::Down,
                ratio: 0.25,
                first: leaf("p2"),
                second: leaf("p3"),
            }),
        }
    }

    #[test]
    fn rectangles_tile_the_area() {
        let mut out = Vec::new();
        place(&three(), Rect::new(10, 2, 80, 40), &mut out);
        assert_eq!(
            out,
            vec![
                ("p1".to_string(), Rect::new(10, 2, 40, 40)),
                ("p2".to_string(), Rect::new(50, 2, 40, 10)),
                ("p3".to_string(), Rect::new(50, 12, 40, 30)),
            ]
        );
        let covered: u32 = out.iter().map(|(_, r)| r.width as u32 * r.height as u32).sum();
        assert_eq!(covered, 80 * 40);
    }

    #[test]
    fn tiny_areas_keep_every_pane_at_least_drawable_or_drop_the_second() {
        let mut out = Vec::new();
        place(&three(), Rect::new(0, 0, 7, 20), &mut out);
        assert!(out.iter().all(|(_, r)| r.width >= MIN && r.height >= MIN), "{out:?}");
        let mut out = Vec::new();
        place(&three(), Rect::new(0, 0, 4, 4), &mut out);
        assert_eq!(out.len(), 1);
    }

    #[test]
    fn neighbours_follow_the_picture() {
        let mut out = Vec::new();
        place(&three(), Rect::new(0, 0, 80, 40), &mut out);
        assert_eq!(neighbour(&out, "p1", Side::Right).as_deref(), Some("p2"));
        assert_eq!(neighbour(&out, "p2", Side::Down).as_deref(), Some("p3"));
        assert_eq!(neighbour(&out, "p3", Side::Up).as_deref(), Some("p2"));
        assert_eq!(neighbour(&out, "p3", Side::Left).as_deref(), Some("p1"));
        assert_eq!(neighbour(&out, "p1", Side::Left), None);
        assert_eq!(neighbour(&out, "p2", Side::Up), None);
    }
}
