# The status protocol

A program running in a pane can tell paddock what it is doing. A report from the program outranks everything paddock works out by looking at the screen.

There are two forms. Both carry the same information.

## 1. Escape sequence (OSC 7501)

Print this to the terminal:

```
ESC ] 7501 ; <state> [ ; agent=<kind> ] [ ; message=<text> ] [ ; ttl=<ms> ] BEL
```

- `<state>` is `working`, `blocked`, `done` or `idle`.
- `agent` names the kind (`claude`, `codex`, …) when the program knows it.
- `message` is a short text for the sidebar, for example what the agent is asking.
- `ttl` makes the report expire after that many milliseconds. Detection takes over again afterwards.
- `ESC ] 7501 ; clear BEL` withdraws the report.
- The terminator may be `BEL` (`\007`) or `ESC \`.
- In a value, write `;` as `%3B`, `%` as `%25`, and control characters as `%XX`.

```sh
printf '\033]7501;working\007'
printf '\033]7501;blocked;agent=mybot;message=Run the migration?\007'
printf '\033]7501;done\007'
```

`agent-ctl status emit <state> [--message …]` prints a correctly escaped sequence, for scripts that prefer not to build it by hand.

The sequence travels with the program's output, so it works over ssh and inside containers, where the socket is out of reach. Terminals that do not know the number ignore it.

## 2. Over the socket

```sh
agent-ctl status set blocked --message "Run the migration?"
agent-ctl status set working
agent-ctl status clear
agent-ctl status get            # what paddock currently shows for this pane
```

This is the method `pane.report_state` (and `pane.clear_state`). Inside a pane the command finds the daemon through `$PADDOCK_SOCKET` and the pane through `$PADDOCK_PANE_ID`, so it needs no arguments. It suits agent CLIs that can run a command at certain moments ("hooks").

## How a report is treated

- It holds until the next report, a `clear`, its `ttl`, the next thing typed into the pane (only with `--until-input`), or until the program that was in the foreground when it arrived is no longer in the foreground. A report therefore cannot outlive the agent that made it: when the agent exits back to the shell, the report is dropped.
- `agent-ctl status set` typed by hand at a shell prompt is itself the foreground program for a moment. The daemon knows that (the command sends its process id) and ties the report to the shell instead, so the badge stays until the next command runs in that pane.
- `working` and `blocked` are shown as reported.
- `done` is shown as `done` until someone looks at the pane, then as `idle`, the same as a `done` that paddock detected itself.
- `idle` is shown as `idle`.

`agent-ctl agent explain <pane>` shows the report in force and where it came from.

## Hooks for Claude Code and Codex

`agent-ctl integration install claude` (or `codex`) writes one hook per event into the agent's settings file. Each runs `agent-ctl hook <kind>`, which reads the event from stdin and reports:

| Event | Report |
| --- | --- |
| `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `PostToolUseFailure` | `working`, for 20 seconds; then the screen decides until the next event |
| `PermissionRequest` | `blocked`, with the tool and its command as the message, until something is typed |
| `PreToolUse` of `AskUserQuestion` or `ExitPlanMode` | `blocked`, with the question |
| `Notification` of a permission prompt or a dialog | `blocked`, with its text |
| `Stop` | `done` |
| `StopFailure` | `done`, with the error |
| `SessionStart`, `Interrupt`, `SessionEnd` | withdraws the report |

In `auto`, `dontAsk` and `bypassPermissions` mode a `PermissionRequest` is not reported, because the agent settles it by itself.

The installed command is `[ -z "$PADDOCK_CTL" ] || "$PADDOCK_CTL" hook claude || true`. `PADDOCK_CTL` is set in every pane to the `agent-ctl` that belongs to the daemon, so the hooks need nothing on `PATH`, do nothing outside paddock, and never fail in the agent's face. Codex asks you to trust new hooks once: open `/hooks` in it.

Another agent CLI with hooks can call `agent-ctl status set` directly:

```sh
agent-ctl status set blocked --until-input --agent mybot --message "Run the migration?"
```

Outside paddock that does nothing either: with no `$PADDOCK_PANE_ID` it exits with code 0 without contacting or starting a daemon.

Without any hooks paddock still classifies the agent from its screen, using the rules for its kind in `agents.json`.
