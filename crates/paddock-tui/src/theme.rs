//! `theme.json` resolved into terminal colours.

use paddock_config::{BorderStyle, ColorSpec, Theme};
use paddock_proto::AgentState;
use ratatui::style::{Color, Modifier, Style};
use ratatui::widgets::BorderType;
use std::collections::BTreeMap;

pub struct Palette {
    colors: BTreeMap<String, Color>,
    glyphs: BTreeMap<String, String>,
    pub border: BorderType,
}

fn to_color(spec: ColorSpec) -> Color {
    match spec {
        ColorSpec::Reset => Color::Reset,
        ColorSpec::Indexed(i) => Color::Indexed(i),
        ColorSpec::Rgb(r, g, b) => Color::Rgb(r, g, b),
        ColorSpec::Ansi(n) => match n {
            0 => Color::Black,
            1 => Color::Red,
            2 => Color::Green,
            3 => Color::Yellow,
            4 => Color::Blue,
            5 => Color::Magenta,
            6 => Color::Cyan,
            7 => Color::Gray,
            8 => Color::DarkGray,
            9 => Color::LightRed,
            10 => Color::LightGreen,
            11 => Color::LightYellow,
            12 => Color::LightBlue,
            13 => Color::LightMagenta,
            14 => Color::LightCyan,
            _ => Color::White,
        },
    }
}

impl Palette {
    pub fn new(theme: &Theme) -> Palette {
        // Start from the built-in theme so a key missing from the user's
        // file still has a colour.
        let mut merged = Theme { border: theme.border, ..Theme::default() };
        merged.colors.extend(theme.colors.clone());
        merged.glyphs.extend(theme.glyphs.clone());
        Palette {
            colors: merged
                .colors
                .iter()
                .filter_map(|(k, v)| ColorSpec::parse(v).map(|c| (k.clone(), to_color(c))))
                .collect(),
            glyphs: merged.glyphs,
            border: match merged.border {
                BorderStyle::Plain => BorderType::Plain,
                BorderStyle::Rounded => BorderType::Rounded,
                BorderStyle::Double => BorderType::Double,
                BorderStyle::Thick => BorderType::Thick,
            },
        }
    }

    pub fn color(&self, key: &str) -> Color {
        self.colors.get(key).copied().unwrap_or(Color::Reset)
    }

    pub fn fg(&self, key: &str) -> Style {
        Style::default().fg(self.color(key))
    }

    pub fn glyph(&self, key: &str) -> &str {
        self.glyphs.get(key).map(String::as_str).unwrap_or("?")
    }

    pub fn state_glyph(&self, state: AgentState) -> &str {
        self.glyph(state.as_str())
    }

    pub fn state_style(&self, state: AgentState) -> Style {
        let style = self.fg(state.as_str());
        if state == AgentState::Blocked {
            style.add_modifier(Modifier::BOLD)
        } else {
            style
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn user_theme_overrides_and_missing_keys_fall_back() {
        let mut theme = Theme::default();
        theme.colors.clear();
        theme.colors.insert("blocked".into(), "#ff0000".into());
        theme.colors.insert("working".into(), "not-a-colour".into());
        theme.glyphs.clear();
        theme.glyphs.insert("done".into(), "OK".into());
        let palette = Palette::new(&theme);
        assert_eq!(palette.color("blocked"), Color::Rgb(255, 0, 0));
        assert_eq!(palette.color("accent"), Color::Cyan, "taken from the built-in theme");
        assert_eq!(palette.color("working"), Color::Reset, "an unparseable colour is dropped");
        assert_eq!(palette.state_glyph(AgentState::Done), "OK");
        assert_eq!(palette.state_glyph(AgentState::Idle), "○");
    }
}
