# Architecture

```
            ┌───────────────┐   ┌──────────────┐   ┌──────────────────────────┐
            │ paddock (UI)  │   │  agent-ctl   │   │ agents inside the panes  │
            └──────┬────────┘   └──────┬───────┘   │   (run agent-ctl too)    │
                   │  JSON-RPC 2.0, one object per line                        │
                   └───────────┬───────┴───────────┴────────────┬─────────────┘
                               ▼                                 │
        Unix socket / Windows named pipe                         │ OSC 7501 in the
                               │                                 │ terminal output
                     ┌─────────▼─────────────────────────────────▼──┐
                     │                 core-server                  │
                     │  sessions ▸ workspaces ▸ tabs ▸ panes        │
                     │  one PTY + terminal emulator per pane        │
                     │  detection engine · git worktrees · hooks    │
                     └──────────────────────────────────────────────┘
```

## Why the pieces are separate

The daemon is the only process that holds pseudo-terminals. Clients hold nothing: a UI asks for a snapshot of each pane's screen, then follows a stream of output events. That is what makes detaching free. Killing the UI closes a socket and nothing else; a new UI draws the same screens from fresh snapshots.

Because the UI is an ordinary client, everything it can do is in the API, and so available to `agent-ctl` and to agents.

## Crates

| Crate | Role |
| --- | --- |
| `paddock-proto` | The contract. Rust types for every method, result and event, with JSON Schemas derived from them. `schema/openrpc.json` and `schema/API.md` are generated from this crate. |
| `paddock-config` | Reads and validates `~/.config/paddock/`, holds the built-in defaults, generates `AGENTS.md` and the schema files. |
| `paddock-client` | Socket transport for both platforms, a typed blocking client, and starting the daemon on demand. |
| `core-server` | The daemon. |
| `agent-ctl` | The CLI. A thin layer: parse arguments, call a method, print. |
| `paddock-tui` | The UI. |

## The daemon

Threads, not an async runtime:

- one **reader thread per pane**, feeding PTY output into a terminal emulator (`vt100`) and broadcasting it as `pane.output` events;
- the **detection engine**, which re-reads every pane a few times a second and immediately after output, input or a report;
- a **reader and a writer thread per connection**. The writer has a bounded queue; a client too slow to keep up loses events and is told so (`events.lost`), then asks for snapshots again. A stuck client cannot stall the daemon;
- a thread for **hooks** and one waiting for **signals**;
- calls that block by design (`agent.prompt` with `wait`, `agent.wait`, `pane.wait_output`, git operations) each run on their own thread, so a connection can keep making other calls meanwhile.

State lives behind one lock for the tree (sessions, workspaces, tabs, layouts, agent names) and small locks per pane. The tree lock is never held across anything slow.

### Panes

A pane is a PTY (`portable-pty`), a child process, an emulator with scrollback, and its detection state. Its environment tells the program where it is: `PADDOCK=1`, `PADDOCK_SOCKET`, `PADDOCK_PANE_ID`, `PADDOCK_TAB_ID`, `PADDOCK_WORKSPACE_ID`, `PADDOCK_SESSION_ID`.

A pane running a shell closes when the shell exits. A pane created with a command stays, so its output and exit code can still be read.

`pane.read` returns text rather than rows: lines the terminal wrapped are joined again, which is what a program reading another program's output wants.

### Detection

For each pane the engine gathers evidence and takes the first that applies:

1. a report from the program (OSC 7501 or `pane.report_state`);
2. screen rules of the agent's kind, then generic rules, matched against the bottom lines of the screen;
3. for an agent, recent output that is not just an echo of typing; for a plain shell, whether a command is in the foreground.

That gives *working*, *blocked* or *at rest*. At rest becomes `done` if work just finished and nobody has seen it, and `idle` once the pane was shown in a UI or typed into. A short debounce keeps a brief pause in an agent's output from flashing as `done`.

Which agent is running is read from the foreground process group of the pane's terminal: the names and command lines in that group are matched against `detect` in `agents.json`. On Linux this reads `/proc`. On macOS and the BSDs it runs `ps -A -ww -o pid= -o pgid= -o args=` (one `-o` per column, because BSD `ps` reads everything after the first `=` of a list as a header). `PADDOCK_PROCINFO=ps` forces that path on Linux, which is how the test suite covers it.

Every change is an event (`pane.state_changed`), and tabs, workspaces and sessions carry a rollup: blocked, then done, then working, then idle.

`agent.explain` returns the evidence for a pane: the report in force, the lines the rules saw, which rule matched.

### Prompting an agent

`agent.prompt` refuses to type into an agent that is blocked on a question unless forced, pastes the text (bracketed paste when the program asked for it), presses the submit key after a short delay, and, with `wait`, blocks until the agent has started working and come to rest or to a question again. A grace period covers the moment between sending the prompt and the agent showing signs of work.

### Saved workspaces

The daemon keeps its processes only as long as it lives. What it can carry across a restart is the arrangement, and it does: `persist.rs` writes `<state dir>/workspaces.json` about half a second after any change to the tree (and every 30 seconds, to pick up shells that changed directory), replacing the file in one step. It holds, per session and workspace, the path and the tabs as a layout: splits, ratios, pane titles, directories, commands and agent names.

At start the daemon reads the file before it accepts its first client and reopens each workspace whose directory still exists, with fresh shells. Whether agents and commands are started again is a setting (`restore` in `config.json`), off by default so that a reboot never runs anything unasked. A stop saves first and then closes the panes, so the panes closing during a stop are not recorded as the user closing them. A file that cannot be read is ignored with a line in the log.

### Worktrees

`worktree.create` runs `git worktree add` (a new branch from a base, or an existing branch), by default under `~/.paddock/worktrees/<repository>/<branch>`, and opens a workspace on it. Removing goes through `git worktree remove`, so git's own refusal to discard uncommitted work applies unless forced.

## The UI

A single-threaded draw loop fed by three sources: terminal input, daemon events, and a one-second tick that also notices edited config files. Each visible pane has a local emulator that replays the daemon's snapshot and output stream, so drawing never waits on the daemon. Focus is kept by the daemon and shared, so `agent-ctl pane focus` moves the UI.

Key handling is a table built from `keybindings.json` and the mods: a sequence maps to a built-in action, a shell command, or a raw JSON-RPC call.

## Configuration and self-modification

`~/.config/paddock/` is the whole of the app's customisable behaviour, in JSON, with a JSON Schema per file and a generated `AGENTS.md` explaining it to a coding agent.

A mod may also be a JavaScript file. paddock does not embed a JavaScript engine. The config loader runs Node on a small generated script (`.runtime/mod.mjs`) that imports the mod and prints it as JSON, with every function replaced by a command line that calls the same script again for that one function. From there on a JavaScript mod is indistinguishable from a JSON mod: the daemon runs hook commands, the UI runs key and sidebar commands, and neither knows about JavaScript. A function reaches the daemon through `paddock.call`, a JSON-RPC client of a few lines inside that script. Unknown keys are errors. A file that fails validation is skipped and the last good value is kept, so an agent's bad edit degrades to a warning. `agent-ctl config check` gives the agent a way to test its edit before applying it.

## Security

The socket is created with mode 0600 in a directory with mode 0700: only the same user can connect. There is no further authentication, and anything that can connect can type into every pane, so the socket must not be exposed to other users or over the network. On Windows the pipe currently gets the default security descriptor, which is an open item.

Hooks, key bindings with `run`, and sidebar commands execute what the config files say. An agent allowed to edit the config directory can therefore make paddock run commands, which is the point of the feature and worth knowing.

## Open items

- macOS: build and run it there. The macOS code path is covered on Linux only.
- Windows: compile and test; foreground-process inspection; pipe permissions.
- Check the built-in screen rules against signed-in agent CLIs.
- Restore a pane's scrollback after a daemon restart.
