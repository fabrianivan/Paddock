//! Keyboard and mouse: from crossterm events to binding keys, and to the
//! bytes a terminal would send to the program in a pane.

use paddock_config::{Key, KeyName};
use paddock_proto::keys::ctrl_byte;
use ratatui::crossterm::event::{
    KeyCode, KeyEvent, KeyEventKind, KeyModifiers, MouseButton, MouseEvent, MouseEventKind,
};

/// The key as written in `keybindings.json`, or `None` for events that are
/// not key presses.
pub fn to_key(event: &KeyEvent) -> Option<Key> {
    if event.kind == KeyEventKind::Release {
        return None;
    }
    let name = match event.code {
        KeyCode::Char(c) => KeyName::Char(c),
        KeyCode::Enter => KeyName::Enter,
        KeyCode::Esc => KeyName::Esc,
        KeyCode::Tab | KeyCode::BackTab => KeyName::Tab,
        KeyCode::Backspace => KeyName::Backspace,
        KeyCode::Up => KeyName::Up,
        KeyCode::Down => KeyName::Down,
        KeyCode::Left => KeyName::Left,
        KeyCode::Right => KeyName::Right,
        KeyCode::Home => KeyName::Home,
        KeyCode::End => KeyName::End,
        KeyCode::PageUp => KeyName::PageUp,
        KeyCode::PageDown => KeyName::PageDown,
        KeyCode::Insert => KeyName::Insert,
        KeyCode::Delete => KeyName::Delete,
        KeyCode::F(n) => KeyName::F(n),
        _ => return None,
    };
    let key = Key {
        ctrl: event.modifiers.contains(KeyModifiers::CONTROL),
        alt: event.modifiers.contains(KeyModifiers::ALT),
        shift: event.modifiers.contains(KeyModifiers::SHIFT) || event.code == KeyCode::BackTab,
        name,
    };
    Some(key.normalized())
}

/// xterm's modifier parameter: 1 + shift + 2*alt + 4*ctrl.
fn modifier_param(key: &Key) -> u8 {
    1 + u8::from(key.shift) + 2 * u8::from(key.alt) + 4 * u8::from(key.ctrl)
}

/// The bytes a terminal sends for `key`. `app_cursor` is the pane's
/// "application cursor keys" mode, which changes the arrow keys.
pub fn encode(key: &Key, app_cursor: bool) -> Vec<u8> {
    let m = modifier_param(key);
    let csi = |final_byte: char| -> Vec<u8> {
        if m > 1 {
            format!("\x1b[1;{m}{final_byte}").into_bytes()
        } else if app_cursor {
            format!("\x1bO{final_byte}").into_bytes()
        } else {
            format!("\x1b[{final_byte}").into_bytes()
        }
    };
    let tilde = |code: u8| -> Vec<u8> {
        if m > 1 {
            format!("\x1b[{code};{m}~").into_bytes()
        } else {
            format!("\x1b[{code}~").into_bytes()
        }
    };
    let with_alt = |mut bytes: Vec<u8>| -> Vec<u8> {
        if key.alt {
            bytes.insert(0, 0x1b);
        }
        bytes
    };
    match key.name {
        KeyName::Char(c) => {
            let mut bytes = Vec::new();
            match (key.ctrl, ctrl_byte(c)) {
                (true, Some(b)) => bytes.push(b),
                _ => {
                    let mut buf = [0u8; 4];
                    bytes.extend_from_slice(c.encode_utf8(&mut buf).as_bytes());
                }
            }
            with_alt(bytes)
        }
        KeyName::Enter => with_alt(vec![b'\r']),
        KeyName::Esc => with_alt(vec![0x1b]),
        KeyName::Tab if key.shift => b"\x1b[Z".to_vec(),
        KeyName::Tab => with_alt(vec![b'\t']),
        KeyName::Backspace => with_alt(vec![if key.ctrl { 0x08 } else { 0x7f }]),
        KeyName::Up => csi('A'),
        KeyName::Down => csi('B'),
        KeyName::Right => csi('C'),
        KeyName::Left => csi('D'),
        KeyName::Home => csi('H'),
        KeyName::End => csi('F'),
        KeyName::Insert => tilde(2),
        KeyName::Delete => tilde(3),
        KeyName::PageUp => tilde(5),
        KeyName::PageDown => tilde(6),
        KeyName::F(n @ 1..=4) => {
            let final_byte = (b'P' + (n - 1)) as char;
            if m > 1 {
                format!("\x1b[1;{m}{final_byte}").into_bytes()
            } else {
                format!("\x1bO{final_byte}").into_bytes()
            }
        }
        KeyName::F(n) => {
            let code = match n {
                5 => 15,
                6 => 17,
                7 => 18,
                8 => 19,
                9 => 20,
                10 => 21,
                11 => 23,
                12 => 24,
                _ => return Vec::new(),
            };
            tilde(code)
        }
    }
}

/// A mouse event in SGR encoding, with `col` and `row` relative to the
/// pane (0-based). `None` for events programs do not get told about.
pub fn encode_mouse_sgr(event: &MouseEvent, col: u16, row: u16) -> Option<Vec<u8>> {
    let button_code = |b: MouseButton| match b {
        MouseButton::Left => 0,
        MouseButton::Middle => 1,
        MouseButton::Right => 2,
    };
    let (code, release) = match event.kind {
        MouseEventKind::Down(b) => (button_code(b), false),
        MouseEventKind::Up(b) => (button_code(b), true),
        MouseEventKind::Drag(b) => (button_code(b) + 32, false),
        MouseEventKind::ScrollUp => (64, false),
        MouseEventKind::ScrollDown => (65, false),
        _ => return None,
    };
    let mut code = code;
    if event.modifiers.contains(KeyModifiers::SHIFT) {
        code += 4;
    }
    if event.modifiers.contains(KeyModifiers::ALT) {
        code += 8;
    }
    if event.modifiers.contains(KeyModifiers::CONTROL) {
        code += 16;
    }
    Some(format!("\x1b[<{code};{};{}{}", col + 1, row + 1, if release { 'm' } else { 'M' }).into_bytes())
}

#[cfg(test)]
mod tests {
    use super::*;
    use paddock_config::parse_key;

    fn enc(text: &str, app: bool) -> Vec<u8> {
        encode(&parse_key(text).unwrap(), app)
    }

    #[test]
    fn plain_and_control_characters() {
        assert_eq!(enc("a", false), b"a");
        assert_eq!(enc("ctrl+c", false), vec![3]);
        assert_eq!(enc("alt+x", false), b"\x1bx");
        assert_eq!(enc("enter", false), b"\r");
        assert_eq!(enc("backspace", false), vec![0x7f]);
        assert_eq!(enc("shift+tab", false), b"\x1b[Z");
        assert_eq!(enc("é", false), "é".as_bytes());
    }

    #[test]
    fn cursor_keys_follow_application_mode_and_modifiers() {
        assert_eq!(enc("up", false), b"\x1b[A");
        assert_eq!(enc("up", true), b"\x1bOA");
        assert_eq!(enc("ctrl+right", false), b"\x1b[1;5C");
        assert_eq!(enc("shift+alt+left", true), b"\x1b[1;4D");
        assert_eq!(enc("pageup", false), b"\x1b[5~");
        assert_eq!(enc("ctrl+delete", false), b"\x1b[3;5~");
        assert_eq!(enc("f1", false), b"\x1bOP");
        assert_eq!(enc("f5", false), b"\x1b[15~");
        assert_eq!(enc("shift+f5", false), b"\x1b[15;2~");
    }

    #[test]
    fn crossterm_events_map_to_binding_keys() {
        let ev = KeyEvent::new(KeyCode::Char('b'), KeyModifiers::CONTROL);
        assert_eq!(to_key(&ev), Some(parse_key("ctrl+b").unwrap()));
        let ev = KeyEvent::new(KeyCode::Char('X'), KeyModifiers::SHIFT);
        assert_eq!(to_key(&ev), Some(parse_key("X").unwrap()));
        let ev = KeyEvent::new(KeyCode::BackTab, KeyModifiers::SHIFT);
        assert_eq!(to_key(&ev), Some(parse_key("shift+tab").unwrap()));
    }

    #[test]
    fn sgr_mouse() {
        let ev = MouseEvent {
            kind: MouseEventKind::Down(MouseButton::Left),
            column: 0,
            row: 0,
            modifiers: KeyModifiers::NONE,
        };
        assert_eq!(encode_mouse_sgr(&ev, 4, 2).unwrap(), b"\x1b[<0;5;3M");
        let ev = MouseEvent { kind: MouseEventKind::ScrollUp, column: 0, row: 0, modifiers: KeyModifiers::NONE };
        assert_eq!(encode_mouse_sgr(&ev, 0, 0).unwrap(), b"\x1b[<64;1;1M");
    }
}
