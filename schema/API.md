# paddock JSON-RPC API

Generated from `crates/paddock-proto`. Do not edit by hand: run `agent-ctl api schema --markdown`.

One JSON object per line. Example:

```json
{"jsonrpc":"2.0","id":1,"method":"pane.split","params":{"pane":"p1","direction":"right"}}
{"jsonrpc":"2.0","id":1,"result":{"id":"p2","tab":"t1", "...":"..."}}
```

## server

### `server.ping`

Liveness check. Also returns the daemon's version and uptime.

No parameters.

Returns: `PingResult`

### `server.info`

Where the daemon keeps its socket, config and state, and how much it is running.

No parameters.

Returns: `ServerInfo`

### `server.shutdown`

Stop the daemon. Every pane's process ends with it, so `force` is required while panes are alive.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `force` | boolean |  | Required when panes are still running, because stopping the daemon ends every process it owns. |
| `forget` | boolean |  | Also forget the saved workspaces, so the next start is empty. Without it the daemon reopens them when it starts again. |

Returns: `Empty`

### `server.reload_config`

Re-read the config directory (agents.json, config.json, mods, layouts).

No parameters.

Returns: `ReloadConfigResult`

## api

### `api.schema`

This API as an OpenRPC document.

No parameters.

Returns: any

## tree

### `tree.get`

The whole hierarchy with states and rollups, in one call.

No parameters.

Returns: `Tree`

## focus

### `focus.set`

Point the UI at a session, workspace, tab or pane. The most specific field given wins.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string |  |  |
| `workspace` | string |  |  |
| `tab` | string |  |  |
| `pane` | string |  |  |

Returns: `Focus`

## session

### `session.create`

Create a session, the top-level namespace.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string |  |  |

Returns: `SessionInfo`

### `session.list`

List sessions with everything in them.

No parameters.

Returns: `SessionListResult`

### `session.get`

One session.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string | yes | Session id or name. |

Returns: `SessionInfo`

### `session.rename`

Rename a session.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string | yes |  |
| `name` | string | yes |  |

Returns: `SessionInfo`

### `session.close`

Close a session and every pane in it.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string | yes | Session id or name. |

Returns: `CloseResult`

## workspace

### `workspace.create`

Open a workspace on a project directory, optionally in a new git worktree and with a saved layout.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string |  | Session id or name. Defaults to the focused session. |
| `name` | string |  | Defaults to the directory name. |
| `path` | string |  | Project directory. Defaults to the daemon's home directory. |
| `worktree` | `WorktreeSpec` |  |  |
| `layout` | string |  | Name of a saved layout to open. Without it the workspace gets one tab with one shell. |
| `focus` | boolean |  | Bring the new workspace in front of the user. |

Returns: `WorkspaceInfo`

### `workspace.list`

List workspaces.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string |  |  |

Returns: `WorkspaceListResult`

### `workspace.get`

One workspace.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string | yes | Workspace id or name. |

Returns: `WorkspaceInfo`

### `workspace.rename`

Rename a workspace.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string | yes |  |
| `name` | string | yes |  |

Returns: `WorkspaceInfo`

### `workspace.close`

Close a workspace and its panes, optionally removing its git worktree.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string | yes |  |
| `remove_worktree` | boolean |  | Also run `git worktree remove` when the workspace is a worktree. |
| `force` | boolean |  | Passed to `git worktree remove --force` (discards uncommitted changes). |

Returns: `CloseResult`

## worktree

### `worktree.create`

Run `git worktree add` so an agent gets its own checkout, and open a workspace on it.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `repo` | string | yes | Any directory inside the repository. |
| `branch` | string | yes |  |
| `base` | string |  |  |
| `path` | string |  |  |
| `open` | boolean |  | Open a workspace on the new worktree. On by default. |
| `session` | string |  |  |
| `name` | string |  | Workspace name. Defaults to `<repo name>/<branch>`. |
| `layout` | string |  |  |
| `focus` | boolean |  |  |

Returns: `WorktreeCreateResult`

### `worktree.list`

List a repository's worktrees and which workspaces are open on them.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `repo` | string | yes |  |

Returns: `WorktreeListResult`

### `worktree.remove`

Run `git worktree remove` and close the workspace that was open on it.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string |  | Remove the worktree behind this workspace, and close the workspace. |
| `path` | string |  | Or name the worktree by its path. |
| `force` | boolean |  |  |

Returns: `WorktreeRemoveResult`

## tab

### `tab.create`

Add a tab with one pane to a workspace.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string |  | Workspace id or name. Defaults to the focused workspace. |
| `name` | string |  |  |
| `command` | array of string |  | Command for the tab's first pane. Defaults to the shell. |
| `cwd` | string |  |  |
| `env` | object |  |  |
| `focus` | boolean |  |  |

Returns: `TabInfo`

### `tab.list`

List tabs.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string |  |  |

Returns: `TabListResult`

### `tab.get`

One tab.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `tab` | string | yes | Tab id, or `<workspace>/<tab name>`. |

Returns: `TabInfo`

### `tab.rename`

Rename a tab.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `tab` | string | yes |  |
| `name` | string | yes |  |

Returns: `TabInfo`

### `tab.close`

Close a tab and its panes.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `tab` | string | yes | Tab id, or `<workspace>/<tab name>`. |

Returns: `CloseResult`

## pane

### `pane.split`

Create a new PTY pane beside (`right`) or below (`down`) an existing one.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  | The pane to split. Defaults to the focused pane. |
| `direction` | `Direction` | yes |  |
| `ratio` | number |  | Share of the space the existing pane keeps. Defaults to 0.5. |
| `command` | array of string |  | Command for the new pane. Defaults to the shell. |
| `cwd` | string |  | Defaults to the working directory of the pane being split. |
| `env` | object |  |  |
| `title` | string |  |  |
| `focus` | boolean |  | Move the UI's focus to the new pane. |

Returns: `PaneInfo`

### `pane.list`

List panes, optionally limited to a session, workspace or tab.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string |  |  |
| `workspace` | string |  |  |
| `tab` | string |  |  |

Returns: `PaneListResult`

### `pane.get`

One pane.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  | Pane id. Defaults to the focused pane. |

Returns: `PaneInfo`

### `pane.close`

Close a pane. Its process gets SIGHUP.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  | Pane id. Defaults to the focused pane. |

Returns: `CloseResult`

### `pane.resize`

Set a pane's terminal size in rows and columns.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string | yes |  |
| `rows` | integer | yes |  |
| `cols` | integer | yes |  |

Returns: `Empty`

### `pane.adjust`

Move the divider of the split that contains a pane.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `direction` | any | yes | Which split to change: `right` moves a vertical divider, `down` a horizontal one. |
| `delta` | number | yes | Added to the split's ratio. Positive grows the left or upper side. |

Returns: `TabInfo`

### `pane.rename`

Set a pane's title.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `title` | string | yes |  |

Returns: `PaneInfo`

### `pane.send_text`

Type text into a pane, optionally followed by Enter.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `text` | string | yes |  |
| `enter` | boolean |  | Press Enter after the text. |
| `paste` | boolean |  | Wrap the text in bracketed-paste markers. Defaults to doing so when the program in the pane has asked for bracketed paste. |

Returns: `WriteResult`

### `pane.send_keys`

Press named keys in a pane.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `keys` | array of string | yes | Key names such as `Enter`, `Escape`, `Tab`, `Up`, `C-c`, `M-x`, `F5`, or literal text. See `paddock_proto::keys`. |

Returns: `WriteResult`

### `pane.write`

Write raw bytes to a pane's terminal. What a UI sends for keystrokes.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string | yes |  |
| `data` | string | yes | Raw bytes for the pane's terminal, base64-encoded. |

Returns: `WriteResult`

### `pane.run`

Type a shell command into a pane and press Enter.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `command` | string | yes | A shell command line. It is typed into the pane followed by Enter. |

Returns: `WriteResult`

### `pane.read`

Recent terminal output of a pane as plain text.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `lines` | integer |  | How many lines from the end. Defaults to 100. |
| `source` | any |  |  |

Returns: `ReadResult`

### `pane.snapshot`

The pane's screen as escape sequences, for a UI that is attaching.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string | yes |  |
| `scrollback` | integer |  | Rows to scroll back from the live screen. 0 or absent is the live screen. |

Returns: `PaneSnapshot`

### `pane.wait_output`

Block until a line of the pane's output matches a regular expression.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `regex` | string | yes | Regular expression, matched against each unwrapped line. |
| `timeout_ms` | integer |  | Defaults to 60000. 0 waits without limit. |
| `lines` | integer |  | How many recent lines to search. Defaults to 200. |
| `include_existing` | boolean |  | Also accept a line that was already on screen. Off by default: only lines that appeared after the last command was sent to the pane with `pane.run`, `pane.send_text` (with `enter`) or `agent.prompt` count, or after this call started if there was none. That way a result left over from an earlier run is not mistaken for the new one. |

Returns: `WaitOutputResult`

### `pane.report_state`

Report an agent's state from a hook. Overrides detection until the next report or until the program exits.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |
| `state` | `AgentState` | yes |  |
| `agent` | string |  | Agent kind, if the reporter knows it. |
| `message` | string |  |  |
| `ttl_ms` | integer |  | Forget the report after this long and fall back to detection. |
| `until_input` | boolean |  | Forget the report as soon as something is typed into the pane. For "blocked": agents have a hook for asking, but none for being answered. |
| `reporter_pid` | integer |  | Process id of the program making the call, when it runs inside the pane. A report holds for as long as the program in the pane's foreground stays the same. A reporter that is itself that program (`agent-ctl status set` typed at a prompt) is about to exit, so the daemon then ties the report to whatever has the foreground next. |

Returns: `StateInfo`

### `pane.clear_state`

Drop the reported state and go back to detection.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `pane` | string |  |  |

Returns: `StateInfo`

## layout

### `layout.list`

Names of the saved layouts in the config directory.

No parameters.

Returns: `LayoutListResult`

### `layout.export`

A workspace's current tabs and splits as a layout.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string | yes |  |

Returns: `LayoutSpec`

### `layout.save`

Export a workspace's arrangement to `layouts/<name>.json`.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string | yes |  |
| `name` | string | yes | Written to `layouts/<name>.json` in the config directory. |

Returns: `LayoutSaveResult`

### `layout.apply`

Add a layout's tabs and panes to a workspace.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `workspace` | string | yes | Workspace to add the layout's tabs to. |
| `name` | string |  | Name of a file in `layouts/`, without `.json`. |
| `spec` | `LayoutSpec` |  | Or the layout itself. |

Returns: `WorkspaceInfo`

## agent

### `agent.start`

Launch a named agent CLI in a pane.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | yes | Unique name: lowercase letter, then up to 31 of `a-z 0-9 _ -`. |
| `kind` | string | yes | A key of `agents.json` (`claude`, `codex`, `opencode`, `aider`, ...), or any label when `command` is given. |
| `pane` | string |  | Pane to start in. Its shell must be idle at the prompt. Without it a new pane is split off `from_pane`. |
| `from_pane` | string |  | Pane to split when `pane` is absent. Defaults to the focused pane. |
| `split` | `Direction` |  | Direction of that split. Defaults to `right`. |
| `args` | array of string |  | Extra arguments appended to the kind's launch command. |
| `command` | string |  | Replaces the kind's launch command. |
| `cwd` | string |  |  |

Returns: `AgentEntry`

### `agent.list`

Named agents and their states.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `session` | string |  |  |
| `workspace` | string |  |  |

Returns: `AgentListResult`

### `agent.get`

One agent, by name or pane id.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes | Agent name or pane id. |

Returns: `AgentEntry`

### `agent.prompt`

Inject a prompt into an agent's terminal, optionally blocking until it leaves `working`.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes |  |
| `text` | string | yes | The instruction. It is pasted into the agent's terminal. |
| `wait` | boolean |  | Block until the agent stops working: it reaches one of `until`. |
| `until` | array of `AgentState` |  | States that end the wait. Defaults to `blocked`, `done` and `idle`. |
| `timeout_ms` | integer |  | Defaults to 600000 (ten minutes). 0 waits without limit. |
| `submit` | boolean |  | Press Enter after pasting. On by default. |
| `force` | boolean |  | Inject even when the agent is blocked on a question. |

Returns: `AgentPromptResult`

### `agent.read`

Recent unwrapped terminal output of an agent.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes |  |
| `lines` | integer |  |  |
| `source` | any |  |  |

Returns: `ReadResult`

### `agent.wait`

Block until an agent reaches one of the given states.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes |  |
| `until` | array of `AgentState` | yes | The wait ends when the agent is in any of these states. `done` and `idle` both mean "at rest" and each satisfies the other. |
| `timeout_ms` | integer |  | Defaults to 600000. 0 waits without limit. |

Returns: `WaitResult`

### `agent.send_keys`

Press named keys in an agent's pane, for example to answer a permission prompt.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes |  |
| `keys` | array of string | yes |  |

Returns: `WriteResult`

### `agent.stop`

Interrupt an agent with Ctrl-C, or close its pane with `kill`.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes |  |
| `kill` | boolean |  | Close the pane instead of sending Ctrl-C. |

Returns: `AgentEntry`

### `agent.rename`

Rename an agent.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes |  |
| `name` | string | yes |  |

Returns: `AgentEntry`

### `agent.explain`

Why the agent is in its current state: the process seen, the rule matched, the screen text used.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `agent` | string | yes | Agent name or pane id. |

Returns: `AgentExplain`

## events

### `events.subscribe`

Turn this connection into an event stream. After the response, the daemon sends `event` notifications.

| Parameter | Type | Required | Description |
| --- | --- | --- | --- |
| `topics` | array of `Topic` |  | Defaults to `tree` and `state`. |
| `panes` | array of string |  | Limit `state` and `output` events to these panes. |
| `ui` | boolean |  | Set by interactive UIs. While one is attached, a pane that finishes in the focused tab goes straight to `idle` instead of `done`. |

Returns: `SubscribeResult`

## Events

Sent as `{"jsonrpc":"2.0","method":"event","params":{...}}` after `events.subscribe`.

| Type | Fields | Description |
| --- | --- | --- |
| `tree.changed` | `rev`, `reason` | Something in the hierarchy changed: fetch `tree.get` again. |
| `focus.changed` | `focus` |  |
| `pane.created` | `pane`, `tab`, `workspace`, `session` |  |
| `pane.closed` | `pane`, `tab`, `workspace`, `session` |  |
| `pane.exited` | `pane`, `exit_code` | The pane's process ended. The pane stays until it is closed. |
| `pane.resized` | `pane`, `rows`, `cols` |  |
| `pane.output` | `pane`, `seq`, `data` | Bytes the pane's program wrote, base64-encoded. `seq` increases by one per event for each pane. |
| `pane.state_changed` | `pane`, `tab`, `workspace`, `session`, `agent`, `kind`, `old`, `new` |  |
| `agent.detected` | `pane`, `kind`, `name` | Foreground process inspection recognised an agent CLI in a pane. |
| `agent.exited` | `pane`, `kind`, `name` | The agent's process left the pane's foreground. |
| `config.reloaded` | `warnings` |  |
| `events.lost` |  | This subscriber fell behind; the stream ends after this event. |
| `server.shutdown` |  | The daemon is stopping. |

## Errors

| Code | Kind |
| --- | --- |
| -32700 | `parse_error` |
| -32600 | `invalid_request` |
| -32601 | `method_not_found` |
| -32602 | `invalid_params` |
| -32603 | `internal` |
| -32001 | `not_found` |
| -32002 | `already_exists` |
| -32003 | `agent_blocked` |
| -32004 | `pane_dead` |
| -32005 | `git` |
| -32006 | `invalid_state` |
| -32007 | `events_lost` |
| -32008 | `unsupported` |
