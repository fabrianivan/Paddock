# paddock

A persistent, local-first runtime and terminal workspace manager for AI coding agents, modelled on [Herdr](https://herdr.dev).

A background daemon owns every terminal. The terminal UI is only a client: close it, crash it or restart it and the agents keep running. Agents inside the panes can drive the same daemon through a command-line tool, so one agent can split a pane, start a helper, prompt it and wait for it to finish.

| Binary | What it is |
| --- | --- |
| `core-server` | The headless daemon. Owns the pseudo-terminals, the processes and the workspace state, and serves the socket. |
| `agent-ctl` | The command-line companion. Every feature of the daemon, for people, scripts and agents. |
| `paddock` | The terminal UI: sidebar with live status badges, tab bar, split panes. |

Everything is written in Rust. The UI uses Ratatui.

## Build

You need:

- **Rust 1.88 or newer**, installed with [rustup](https://rustup.rs). 1.88 is the oldest version the dependencies accept; paddock itself has only been built with 1.97.0. So `rust-toolchain.toml` names that version, and with rustup cargo fetches it by itself the first time you build here.
- **A C linker.** On macOS that is the Xcode Command Line Tools: `xcode-select --install`. On Linux, `gcc` or `clang` from your distribution.
- Nothing else to build. To run, paddock needs `git` for worktrees, and Node.js only if you write JavaScript mods.

```sh
cargo build --release          # the three binaries land in target/release/
cargo test --workspace         # 78 tests; the end-to-end ones start real daemons and terminals
```

Keep the three binaries in one directory: `agent-ctl` and `paddock` start `core-server` from the directory they are in when no daemon is running.

If the build fails:

| What cargo says | Why | Fix |
| --- | --- | --- |
| `requires rustc 1.88`, or `feature edition2024 is required` | The compiler is older than the dependencies accept | `rustup update stable`, or let rustup fetch the pinned one (it does so by itself unless `RUSTUP_TOOLCHAIN` is set) |
| `could not download file` for toolchain `1.97.0` | rustup cannot reach the network to fetch the pinned compiler | With Rust 1.88 or newer already installed: `RUSTUP_TOOLCHAIN=stable cargo build --release` |
| `linker cc not found`, or `xcrun: error: invalid active developer path` | No C linker | macOS: `xcode-select --install` |
| `cargo: command not found` | Rust is not installed | Install rustup, open a new terminal, build again |

Anything else is a fault in paddock. It has been built on Linux only so far, so on macOS the first lines of the error are exactly what is needed to fix it.

## Quick start

```sh
paddock ~/code/my-project      # opens the UI; starts the daemon if needed
```

Inside the UI the prefix key is `ctrl+b` (as in tmux). The most useful keys:

| Keys | Action |
| --- | --- |
| `ctrl+b v` / `ctrl+b -` | Split the pane to the right / downwards |
| `ctrl+b` arrows or `h j k l` | Move between panes |
| `ctrl+b c`, `n`, `p`, `1`…`9` | New tab, next, previous, go to tab |
| `ctrl+b W` | New workspace (asks for a directory) |
| `ctrl+b g` | New git worktree of this workspace (asks for a branch) |
| `ctrl+b A` | Start an agent in a new pane (asks for `kind` or `kind name`) |
| `ctrl+b a` | Jump to the next pane that is blocked or done |
| `ctrl+b w` | Move to the sidebar (enter opens, esc leaves) |
| `ctrl+b [` | Scroll back (`q` leaves) |
| `ctrl+b z` | Zoom the pane |
| `ctrl+b d` or `q` | Detach: leave the UI, keep everything running |
| `ctrl+b ?` | All key bindings |

Run `paddock` again to reattach. `agent-ctl server stop --force` ends the daemon and every pane.

## What survives what

| Event | What happens |
| --- | --- |
| The UI is closed, crashes or its terminal goes away | Nothing. Every process keeps running in the daemon; `paddock` shows the same screens again. |
| The daemon stops, crashes, or the machine reboots | The processes end with it. At the next start the daemon reopens the sessions, workspaces, tabs, splits, pane titles and directories, with fresh shells. |

The arrangement is kept in `~/.local/state/paddock/workspaces.json`, written a moment after every change. By default nothing is run by itself at a restart; `"restore": { "agents": true, "commands": true }` in `config.json` also starts named agents and command panes again. `agent-ctl server stop --force --forget` stops without keeping anything.

## The hierarchy

```
session        top-level namespace                         s1
└─ workspace   a project directory or a git worktree       w1
   └─ tab      a named group of panes ("Agents", "Tests")  t1
      └─ pane  one terminal: a shell, a command, an agent  p1
```

Ids are short and stable (`s1`, `w1`, `t1`, `p1`). Names work too, and a tab can be addressed as `<workspace>/<tab>`.

Worktrees are built in, so agents working on the same repository do not edit the same files:

```sh
agent-ctl worktree create --branch fix-header         # new branch, new checkout, new workspace
agent-ctl workspace create --path . --worktree spike  # the same, as part of creating a workspace
agent-ctl worktree list
agent-ctl worktree remove <path>
```

## Agent states

Every pane is in one of four states, and tabs, workspaces and sessions show the state of their neediest pane (blocked, then done, then working, then idle):

| State | Meaning |
| --- | --- |
| `working` | Generating or running tools |
| `blocked` | Waiting for the user: a permission, an approval, an answer |
| `done` | Finished, and nobody has looked yet |
| `idle` | Nothing going on (or finished and already seen) |

The daemon works the state out from three sources, most trusted first:

1. **A report from the program**, as an escape sequence (`ESC ] 7501 ; <state> BEL`) or over the socket (`agent-ctl status set blocked`). See [docs/status-protocol.md](docs/status-protocol.md).
2. **Screen rules**: regular expressions for each agent kind, matched against the bottom lines of its screen. Built-in kinds: Claude Code, Codex, OpenCode, Aider, Gemini CLI, Cursor, Copilot CLI, Amp, Goose, Qwen. They live in plain JSON and can be changed or extended.
3. **Process and activity**: which program is in the foreground of the pane's terminal, and whether it printed something recently.

Which agent runs in a pane is detected from the foreground process group, so starting `claude` by hand in a shell pane is recognised without any setup. On Linux this reads `/proc`; on macOS and the BSDs it asks `ps`. `agent-ctl agent explain <pane>` shows exactly why a pane is in its state.

## Orchestration from inside a pane

A program in a pane finds the daemon through `$PADDOCK_SOCKET` and its own place through `$PADDOCK_PANE_ID`, so commands need no ids from outside:

```sh
pane=$(agent-ctl pane split --direction right)             # prints the new pane's id
agent-ctl agent start reviewer --kind codex --pane "$pane"
agent-ctl agent prompt reviewer "Review the diff on this branch." --wait
agent-ctl agent read reviewer --lines 120                  # recent output, soft wraps undone
agent-ctl agent wait reviewer --until blocked --until done
agent-ctl agent send-keys reviewer y Enter                 # answer its question
```

`agent prompt --wait` types the prompt into the agent's terminal and blocks until the agent has left `working` again, then prints the state it ended in. A wait that times out exits with code 124. Add `--json` to any command for machine-readable output.

`agent-ctl --help` lists everything; `agent-ctl tree` prints the whole hierarchy with states.

## The socket API

JSON-RPC 2.0, one JSON object per line, over a Unix domain socket (`$XDG_RUNTIME_DIR/paddock/core-server.sock`, or `/tmp/paddock-<uid>/core-server.sock`) or, on Windows, the named pipe `\\.\pipe\paddock-core-server-<user>`.

```sh
printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"tree.get","params":{}}' \
  | nc -U "$PADDOCK_SOCKET"
```

- [schema/API.md](schema/API.md): every method and event, readable.
- [schema/openrpc.json](schema/openrpc.json): the same as an OpenRPC document with JSON Schemas. Both are generated from the code (`agent-ctl api schema`), and a test fails if they drift.

## Configuration

All settings are plain text in `~/.config/paddock/`: `config.json`, `keybindings.json`, `theme.json`, `agents.json`, `layouts/*.json`, and mods as `mods/*.json` or `mods/*.js`. The daemon also writes an `AGENTS.md` there, and a JSON Schema for each file, so that a coding agent running inside paddock can change the app itself when asked ("make the borders rounded", "add a key that opens lazygit", "show git status in the sidebar").

Edits apply to the running UI within about a second. A file that does not parse is reported and ignored, and the previous settings stay in force.

Mods bundle changes that belong together: hooks that run on an event, extra key bindings, sidebar sections, theme tweaks. A mod is a JSON file or a JavaScript file in `mods/`. In a `.js` mod, hooks, key bindings and sidebar sections can be functions that call the daemon:

```js
// ~/.config/paddock/mods/waiting.js
module.exports = {
  sidebar: [{
    title: "Waiting",
    command: async (focus, paddock) => {
      const { agents } = await paddock.call("agent.list", {});
      return agents.filter((a) => a.state.state === "blocked").map((a) => a.name).join("\n") || "nobody";
    },
  }],
  keybindings: {
    "prefix G": async function openGitLog(focus, paddock) {
      await paddock.call("pane.split", { pane: focus.pane, direction: "down", command: ["git", "log", "--oneline"] });
    },
  },
};
```

JavaScript mods run on Node.js, which must be on `PATH`; paddock itself embeds no JavaScript engine, and JSON mods need nothing.

## What has been verified, and what has not

Run and seen working on Linux (x86-64):

- The build and all 78 tests, including 25 end-to-end tests against a real daemon with real terminals: processes surviving a client disconnect and a reattach, workspaces coming back after the daemon restarts, the status protocol, screen rules, process detection, prompt and wait, worktrees, layouts, hooks, JavaScript mods, config reloads.
- The same end-to-end tests with the daemon forced onto the `ps`-based process inspection that macOS uses (`PADDOCK_PROCINFO=ps`).
- `agent-ctl` against the daemon, including the orchestration flow above run from inside a pane.
- The UI in a real terminal (under tmux): sidebar badges, splits, tabs, detach and reattach, scrollback, prompts, a new worktree, live config edits, mouse clicks and wheel, full-screen programs (vim, top, less), colours and wide characters, a 300,000-line flood of output, and resizing down to 30 columns.
- The real Claude Code binary (2.1) started in a pane is recognised as `claude` from its process. It was signed out, so its working and permission screens were not seen.

Written but not run:

- **macOS beyond the build.** `cargo build --release` is reported to work on a Mac (December 27, 2026), but the tests and the UI have not been run there. The code a Mac uses (process inspection through `ps`, working directories through `lsof`) was compiled and passes the test suite on Linux with the Linux-only branches switched off and the temp folder behind a symlink, as macOS has it. Its `ps` invocation was written against the BSD `ps` rules, so a first run on macOS may still turn up something. `.github/workflows/ci.yml` builds and tests on macOS as soon as the code is on GitHub. One thing is Linux only by design: naming an agent's kind through `PADDOCK_AGENT` in a program's environment, because another process's environment is only readable through `/proc`.
- **Windows.** The named-pipe transport and the detached start are written, but nothing was compiled for Windows. Detecting the foreground process is not implemented there, so on Windows only reports and screen rules would set a state.
- **The agent CLIs in a signed-in session.** The screen rules for Claude Code, Codex and the others were written from how those tools look, and tested only against a stand-in agent. Expect to adjust `agents.json`; `agent-ctl agent explain` shows what a pane's rules saw.

Not built yet:

- Ready-made hook integrations for each agent CLI ([docs/status-protocol.md](docs/status-protocol.md) has a sketch for Claude Code).
- Bringing a pane's old scrollback back after a daemon restart.
- A tightened security descriptor on the Windows pipe.

## Layout of the repository

```
crates/paddock-proto    the wire schema: methods, events, model, OSC 7501
crates/paddock-config   config files, defaults, validation, AGENTS.md generator
crates/paddock-client   socket transport, typed client, daemon autostart
crates/core-server      the daemon: PTYs, detection engine, saved workspaces, git, hooks
crates/agent-ctl        the CLI
crates/paddock-tui      the UI (binary: paddock)
schema/                 generated API reference
docs/                   architecture and status protocol
tests/fixtures/         the stand-in agent used by the tests
```

More detail: [docs/architecture.md](docs/architecture.md).

No licence has been chosen for this code yet.
