//! The escape-sequence status protocol.
//!
//! A program running in a pane reports its own state by printing an
//! Operating System Command sequence to its terminal:
//!
//! ```text
//! ESC ] 7501 ; <state> [ ; key=value ]... BEL
//! ```
//!
//! * `<state>` is `working`, `blocked`, `done` or `idle`.
//! * Optional fields: `agent=<kind>`, `message=<text>`, `ttl=<milliseconds>`.
//! * The terminator is BEL (`0x07`) or ST (`ESC \`).
//! * In values, `;`, `%` and control bytes are percent-encoded (`%3B`).
//! * `ESC ] 7501 ; clear BEL` withdraws the report.
//!
//! From a shell: `printf '\033]7501;blocked;message=needs approval\007'`.
//! Terminals that do not know the sequence ignore it, so it is safe to emit
//! outside paddock too.

use crate::model::AgentState;

/// The OSC number. Herdr's core uses the same one for the same purpose.
pub const OSC_STATUS: &str = "7501";

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StatusReport {
    Set {
        state: AgentState,
        agent: Option<String>,
        message: Option<String>,
        ttl_ms: Option<u64>,
    },
    Clear,
}

/// Builds the escape sequence for a report.
pub fn encode(state: AgentState, agent: Option<&str>, message: Option<&str>, ttl_ms: Option<u64>) -> String {
    let mut out = format!("\x1b]{OSC_STATUS};{}", state.as_str());
    if let Some(agent) = agent {
        out.push_str(";agent=");
        out.push_str(&escape(agent));
    }
    if let Some(message) = message {
        out.push_str(";message=");
        out.push_str(&escape(message));
    }
    if let Some(ttl) = ttl_ms {
        out.push_str(&format!(";ttl={ttl}"));
    }
    out.push('\x07');
    out
}

pub fn encode_clear() -> String {
    format!("\x1b]{OSC_STATUS};clear\x07")
}

/// Parses the `;`-separated parameters of an OSC sequence, the first being
/// the OSC number. Returns `None` if this is not a valid status report.
pub fn parse(params: &[&[u8]]) -> Option<StatusReport> {
    let (number, rest) = params.split_first()?;
    if *number != OSC_STATUS.as_bytes() {
        return None;
    }
    let mut state = None;
    let mut agent = None;
    let mut message = None;
    let mut ttl_ms = None;
    for (i, raw) in rest.iter().enumerate() {
        let field = String::from_utf8_lossy(raw);
        let field = field.trim();
        match field.split_once('=') {
            Some(("state", v)) => state = AgentState::parse(v),
            Some(("agent", v)) => agent = Some(unescape(v)),
            Some(("message", v)) => message = Some(unescape(v)),
            Some(("ttl", v)) => ttl_ms = v.parse().ok(),
            Some(_) => {}
            None if i == 0 && field == "clear" => return Some(StatusReport::Clear),
            None if i == 0 => state = AgentState::parse(field),
            None => {}
        }
    }
    Some(StatusReport::Set { state: state?, agent, message, ttl_ms })
}

fn escape(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for c in value.chars() {
        if c == ';' || c == '%' || c.is_control() {
            let mut buf = [0u8; 4];
            for b in c.encode_utf8(&mut buf).bytes() {
                out.push_str(&format!("%{b:02X}"));
            }
        } else {
            out.push(c);
        }
    }
    out
}

fn unescape(value: &str) -> String {
    let bytes = value.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' && i + 2 < bytes.len() {
            let hex = |b: u8| (b as char).to_digit(16).map(|d| d as u8);
            if let (Some(hi), Some(lo)) = (hex(bytes[i + 1]), hex(bytes[i + 2])) {
                out.push(hi * 16 + lo);
                i += 3;
                continue;
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn split(seq: &str) -> Vec<Vec<u8>> {
        let body = seq.trim_start_matches("\x1b]").trim_end_matches('\x07');
        body.split(';').map(|s| s.as_bytes().to_vec()).collect()
    }

    fn parse_seq(seq: &str) -> Option<StatusReport> {
        let parts = split(seq);
        let refs: Vec<&[u8]> = parts.iter().map(|p| p.as_slice()).collect();
        parse(&refs)
    }

    #[test]
    fn round_trip_with_awkward_message() {
        let seq = encode(AgentState::Blocked, Some("claude"), Some("run `rm -rf x; ls` 100%?"), Some(5000));
        assert_eq!(
            parse_seq(&seq),
            Some(StatusReport::Set {
                state: AgentState::Blocked,
                agent: Some("claude".into()),
                message: Some("run `rm -rf x; ls` 100%?".into()),
                ttl_ms: Some(5000),
            })
        );
    }

    #[test]
    fn bare_state_and_key_value_state() {
        assert!(matches!(
            parse_seq("\x1b]7501;working\x07"),
            Some(StatusReport::Set { state: AgentState::Working, .. })
        ));
        assert!(matches!(
            parse_seq("\x1b]7501;state=done\x07"),
            Some(StatusReport::Set { state: AgentState::Done, .. })
        ));
        assert_eq!(parse_seq(&encode_clear()), Some(StatusReport::Clear));
    }

    #[test]
    fn other_osc_numbers_and_bad_states_are_ignored() {
        assert_eq!(parse_seq("\x1b]0;my title\x07"), None);
        assert_eq!(parse_seq("\x1b]7501;sleeping\x07"), None);
        assert_eq!(parse_seq("\x1b]7501\x07"), None);
    }

    #[test]
    fn unescape_tolerates_stray_percent() {
        assert_eq!(unescape("50%"), "50%");
        assert_eq!(unescape("a%3Bb"), "a;b");
        assert_eq!(unescape("%zz"), "%zz");
    }
}
