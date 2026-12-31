# Paddock

Paddock takes a Jira ticket or a GitHub issue, has a coding agent build it on your own machine, and waits for your approval before anything is pushed. Every agent runs in a terminal you can watch, answer and take over.

```
Jira ticket / GitHub issue / your own words
        │
        ▼
 workspace ─► agent ─► checks ─► your approval ─► push, draft pull request, Jira comment
     └──────── each job in its own terminal workspace ────────┘
```

![A job in Paddock's terminal: what the agent did, the checks, the changes, and the question whether to approve](docs/jobs.png)

<sub>The real terminal on demo projects, drawn from its contents. The agent is a stand-in script, so its text is made up. The checks and the list of changes are real.</sub>

It has two sides that also work alone:

- **The terminal** ([terminal/](terminal/README.md)): a daemon that owns the agents' terminals, so they keep running when you close the window. Workspaces per project or git worktree, split panes, and a sidebar that says which agent is working and which one needs you. For any agent CLI: Claude Code, Codex and others.
- **Jobs** ([docs/jobs.md](docs/jobs.md)): tickets from several companies' Jira and GitHub on one dashboard, built in isolated git worktrees, tested, reviewed by you, then pushed. For one person, or as a shared server for a group.

## Install

You need [Rust](https://rustup.rs), Python 3.11 or later, Node 20 or later, and git. macOS or Linux.

```sh
./install.sh                # everything; the commands go to ~/.cargo/bin
./install.sh --terminal     # or only the terminal side, which needs nothing but Rust
```

Run it again to update.

## Start

```sh
paddock ~/code/my-project   # the terminal: split it, start agents, leave, come back
```

For jobs, in the folder where the settings should live:

```sh
paddock setup               # connects Jira, GitHub and Claude, and checks each key
paddock serve               # the dashboard, on http://127.0.0.1:21312
paddock build WEB-12        # or press Build in the dashboard
```

Open `paddock` in another terminal to watch the job. When it is ready, read `/diff` and type `/approve` in its pane, or use the dashboard. Anything else you type goes to the agent as a follow-up.

To try the whole path without calling Claude: `ALCHEMICA_AGENT_BACKEND=dry-run paddock serve`.

## What is where

| | |
|---|---|
| `terminal/` | The daemon, the `agent-ctl` command line and the terminal UI (Rust) |
| `alchemica/` | The jobs server and its commands (Python) |
| `web/`, `desktop/` | The dashboard (React), and a window for it on Mac and Windows (Tauri) |
| `deploy/` | Running it as a shared server for a group |
| `cmd/`, `internal/` | A rewrite of the jobs side in Go, begun and not finished. Nothing uses it yet |

Paddock was two projects, paddock and alchemica. Settings of the jobs side keep their old names (`alchemica.toml`, `ALCHEMICA_…`), so an existing setup keeps working.

No licence has been chosen for this code yet.
