//! Everything paddock reads from disk.
//!
//! All of it is plain JSON, or for mods JSON or JavaScript, in one directory (`~/.config/paddock/` unless
//! `PADDOCK_CONFIG_DIR` says otherwise), so a person or a coding agent can
//! change the app's layout and behaviour with a text edit:
//!
//! | File | Read by | Holds |
//! | --- | --- | --- |
//! | `config.json` | daemon, UI | shell, scrollback, detection timings, sidebar |
//! | `keybindings.json` | UI | prefix key and key-to-action bindings |
//! | `theme.json` | UI | colours, glyphs, border style |
//! | `agents.json` | daemon | agent kinds: how to launch, detect and read them |
//! | `layouts/*.json` | daemon | saved arrangements of tabs and panes |
//! | `mods/*.json`, `mods/*.js` | daemon, UI | hooks, extra keys, sidebar sections, theme tweaks |
//! | `AGENTS.md`, `schema/` | agents | generated reference for all of the above |

pub mod agents_md;
pub mod keys;
pub mod load;
pub mod paths;
pub mod types;

pub use keys::{parse_key, parse_sequence, Key, KeyName};
pub use load::{
    builtin_agents, init_dir, load, mod_files, ColorSpec, CompiledAgents, CompiledKind, CompiledRule, Loaded,
    EVENT_TYPES,
};
pub use paths::*;
pub use types::*;
