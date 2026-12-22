//! Key notation used in `keybindings.json`.
//!
//! A key is modifiers joined with `+` and then a key name: `ctrl+b`,
//! `alt+left`, `shift+tab`, `v`, `?`, `f5`. A binding is one or more keys
//! separated by spaces; the word `prefix` stands for the prefix key:
//! `prefix v`, `prefix ctrl+b`, `alt+right`.
//!
//! Letters are case-sensitive: `X` means shift + x, and `shift+x` is read as
//! `X`.

use std::fmt;

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum KeyName {
    Char(char),
    Enter,
    Esc,
    Tab,
    Backspace,
    Up,
    Down,
    Left,
    Right,
    Home,
    End,
    PageUp,
    PageDown,
    Insert,
    Delete,
    F(u8),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct Key {
    pub ctrl: bool,
    pub alt: bool,
    /// Only meaningful for non-character keys. For characters, shift is part
    /// of the character itself.
    pub shift: bool,
    pub name: KeyName,
}

impl Key {
    pub fn new(name: KeyName) -> Self {
        Key { ctrl: false, alt: false, shift: false, name }.normalized()
    }

    /// Folds shift into character keys so that `shift+x` and `X` compare equal.
    pub fn normalized(mut self) -> Self {
        if let KeyName::Char(c) = self.name {
            if self.shift && c.is_ascii_lowercase() {
                self.name = KeyName::Char(c.to_ascii_uppercase());
            }
            if self.ctrl && c.is_ascii_uppercase() && !self.shift {
                // Terminals cannot tell ctrl+B from ctrl+b.
                self.name = KeyName::Char(c.to_ascii_lowercase());
            }
            self.shift = false;
        }
        self
    }
}

impl fmt::Display for Key {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.ctrl {
            f.write_str("ctrl+")?;
        }
        if self.alt {
            f.write_str("alt+")?;
        }
        if self.shift {
            f.write_str("shift+")?;
        }
        match self.name {
            KeyName::Char(' ') => f.write_str("space"),
            KeyName::Char(c) => write!(f, "{c}"),
            KeyName::Enter => f.write_str("enter"),
            KeyName::Esc => f.write_str("esc"),
            KeyName::Tab => f.write_str("tab"),
            KeyName::Backspace => f.write_str("backspace"),
            KeyName::Up => f.write_str("up"),
            KeyName::Down => f.write_str("down"),
            KeyName::Left => f.write_str("left"),
            KeyName::Right => f.write_str("right"),
            KeyName::Home => f.write_str("home"),
            KeyName::End => f.write_str("end"),
            KeyName::PageUp => f.write_str("pageup"),
            KeyName::PageDown => f.write_str("pagedown"),
            KeyName::Insert => f.write_str("insert"),
            KeyName::Delete => f.write_str("delete"),
            KeyName::F(n) => write!(f, "f{n}"),
        }
    }
}

/// Parses one key such as `ctrl+b`.
pub fn parse_key(text: &str) -> Result<Key, String> {
    let text = text.trim();
    if text.is_empty() {
        return Err("empty key".into());
    }
    let mut key = Key { ctrl: false, alt: false, shift: false, name: KeyName::Esc };
    // A lone "+" or a trailing "+" (as in "ctrl++") is the plus key itself.
    let (mods, name) = if text == "+" {
        ("", "+")
    } else if let Some(stripped) = text.strip_suffix("++") {
        (stripped, "+")
    } else {
        match text.rfind('+') {
            Some(i) => (&text[..i], &text[i + 1..]),
            None => ("", text),
        }
    };
    for m in mods.split('+').filter(|m| !m.is_empty()) {
        match m.to_ascii_lowercase().as_str() {
            "ctrl" | "control" | "c" => key.ctrl = true,
            "alt" | "meta" | "option" | "m" => key.alt = true,
            "shift" | "s" => key.shift = true,
            other => return Err(format!("unknown modifier `{other}` in `{text}`")),
        }
    }
    let mut chars = name.chars();
    key.name = match (chars.next(), chars.next()) {
        (Some(c), None) => KeyName::Char(c),
        _ => match name.to_ascii_lowercase().as_str() {
            "enter" | "return" => KeyName::Enter,
            "esc" | "escape" => KeyName::Esc,
            "tab" => KeyName::Tab,
            "backspace" => KeyName::Backspace,
            "space" => KeyName::Char(' '),
            "up" => KeyName::Up,
            "down" => KeyName::Down,
            "left" => KeyName::Left,
            "right" => KeyName::Right,
            "home" => KeyName::Home,
            "end" => KeyName::End,
            "pageup" | "pgup" => KeyName::PageUp,
            "pagedown" | "pgdn" => KeyName::PageDown,
            "insert" => KeyName::Insert,
            "delete" | "del" => KeyName::Delete,
            "minus" => KeyName::Char('-'),
            "plus" => KeyName::Char('+'),
            lower => match lower.strip_prefix('f').and_then(|n| n.parse::<u8>().ok()) {
                Some(n) if (1..=24).contains(&n) => KeyName::F(n),
                _ => return Err(format!("unknown key `{name}` in `{text}`")),
            },
        },
    };
    Ok(key.normalized())
}

/// Parses a binding such as `prefix v` into its keys.
pub fn parse_sequence(text: &str, prefix: Key) -> Result<Vec<Key>, String> {
    let mut keys = Vec::new();
    for part in text.split_whitespace() {
        if part.eq_ignore_ascii_case("prefix") {
            keys.push(prefix);
        } else {
            keys.push(parse_key(part)?);
        }
    }
    if keys.is_empty() {
        return Err("empty binding".into());
    }
    Ok(keys)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_common_keys() {
        let k = parse_key("ctrl+b").unwrap();
        assert!(k.ctrl && !k.alt && k.name == KeyName::Char('b'));
        assert_eq!(parse_key("shift+x").unwrap(), parse_key("X").unwrap());
        assert_eq!(parse_key("alt+left").unwrap().name, KeyName::Left);
        assert_eq!(parse_key("-").unwrap().name, KeyName::Char('-'));
        assert_eq!(parse_key("+").unwrap().name, KeyName::Char('+'));
        assert_eq!(parse_key("ctrl++").unwrap().name, KeyName::Char('+'));
        assert_eq!(parse_key("F5").unwrap().name, KeyName::F(5));
        assert_eq!(parse_key("space").unwrap().name, KeyName::Char(' '));
        assert!(parse_key("hyper+x").is_err());
        assert!(parse_key("nokey").is_err());
    }

    #[test]
    fn sequences_expand_prefix() {
        let prefix = parse_key("ctrl+a").unwrap();
        let seq = parse_sequence("prefix v", prefix).unwrap();
        assert_eq!(seq, vec![prefix, parse_key("v").unwrap()]);
        assert_eq!(seq[0].to_string(), "ctrl+a");
    }
}
