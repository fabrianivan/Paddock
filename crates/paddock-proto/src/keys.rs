//! Key names for `pane.send_keys` and `agent.send_keys`.
//!
//! Names are case-insensitive. Anything that is not a key name is sent as
//! literal text.
//!
//! | Name | Sent |
//! | --- | --- |
//! | `Enter`, `Return` | carriage return |
//! | `Tab`, `BTab` (shift-tab) | |
//! | `Escape`, `Esc` | |
//! | `Space`, `Backspace` | |
//! | `Up`, `Down`, `Left`, `Right` | arrow keys |
//! | `Home`, `End`, `PageUp`, `PageDown`, `Insert`, `Delete` | |
//! | `F1` to `F12` | |
//! | `C-x` | Ctrl + x |
//! | `M-x` | Alt + x |

/// Turns a key name into the bytes a terminal would send for it.
pub fn encode_key(name: &str) -> Vec<u8> {
    let lower = name.to_ascii_lowercase();
    let fixed: Option<&[u8]> = match lower.as_str() {
        "enter" | "return" | "cr" => Some(b"\r"),
        "tab" => Some(b"\t"),
        "btab" | "s-tab" | "backtab" => Some(b"\x1b[Z"),
        "escape" | "esc" => Some(b"\x1b"),
        "space" => Some(b" "),
        "backspace" | "bspace" => Some(b"\x7f"),
        "up" => Some(b"\x1b[A"),
        "down" => Some(b"\x1b[B"),
        "right" => Some(b"\x1b[C"),
        "left" => Some(b"\x1b[D"),
        "home" => Some(b"\x1b[H"),
        "end" => Some(b"\x1b[F"),
        "pageup" | "pgup" | "ppage" => Some(b"\x1b[5~"),
        "pagedown" | "pgdn" | "npage" => Some(b"\x1b[6~"),
        "insert" | "ic" => Some(b"\x1b[2~"),
        "delete" | "dc" => Some(b"\x1b[3~"),
        "f1" => Some(b"\x1bOP"),
        "f2" => Some(b"\x1bOQ"),
        "f3" => Some(b"\x1bOR"),
        "f4" => Some(b"\x1bOS"),
        "f5" => Some(b"\x1b[15~"),
        "f6" => Some(b"\x1b[17~"),
        "f7" => Some(b"\x1b[18~"),
        "f8" => Some(b"\x1b[19~"),
        "f9" => Some(b"\x1b[20~"),
        "f10" => Some(b"\x1b[21~"),
        "f11" => Some(b"\x1b[23~"),
        "f12" => Some(b"\x1b[24~"),
        _ => None,
    };
    if let Some(bytes) = fixed {
        return bytes.to_vec();
    }
    let chars: Vec<char> = name.chars().collect();
    if chars.len() == 3 && chars[1] == '-' {
        let key = chars[2];
        match chars[0] {
            'C' | 'c' => {
                if let Some(b) = ctrl_byte(key) {
                    return vec![b];
                }
            }
            'M' | 'm' => {
                let mut out = vec![0x1b];
                let mut buf = [0u8; 4];
                out.extend_from_slice(key.encode_utf8(&mut buf).as_bytes());
                return out;
            }
            _ => {}
        }
    }
    name.as_bytes().to_vec()
}

/// The control byte for Ctrl + `key`, if there is one.
pub fn ctrl_byte(key: char) -> Option<u8> {
    match key {
        'a'..='z' => Some(key as u8 - b'a' + 1),
        'A'..='Z' => Some(key as u8 - b'A' + 1),
        '@' | ' ' | '2' => Some(0),
        '[' | '3' => Some(0x1b),
        '\\' | '4' => Some(0x1c),
        ']' | '5' => Some(0x1d),
        '^' | '6' => Some(0x1e),
        '_' | '7' | '/' => Some(0x1f),
        '?' | '8' => Some(0x7f),
        _ => None,
    }
}

pub fn encode_keys<S: AsRef<str>>(keys: &[S]) -> Vec<u8> {
    keys.iter().flat_map(|k| encode_key(k.as_ref())).collect()
}

/// Wraps text in bracketed-paste markers.
pub fn bracketed_paste(text: &str) -> Vec<u8> {
    let mut out = Vec::with_capacity(text.len() + 12);
    out.extend_from_slice(b"\x1b[200~");
    // A paste must not be able to end the paste early.
    out.extend_from_slice(text.replace("\x1b[201~", "").as_bytes());
    out.extend_from_slice(b"\x1b[201~");
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn named_keys() {
        assert_eq!(encode_key("Enter"), b"\r");
        assert_eq!(encode_key("C-c"), vec![3]);
        assert_eq!(encode_key("M-x"), b"\x1bx");
        assert_eq!(encode_key("Up"), b"\x1b[A");
        assert_eq!(encode_key("y"), b"y");
        assert_eq!(encode_key("hello world"), b"hello world");
        assert_eq!(encode_keys(&["y", "Enter"]), b"y\r");
    }

    #[test]
    fn paste_cannot_be_ended_from_inside() {
        let out = bracketed_paste("a\x1b[201~b");
        assert_eq!(out, b"\x1b[200~ab\x1b[201~");
    }
}
