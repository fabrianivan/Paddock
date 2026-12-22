//! Plain-text output for people. `--json` bypasses all of this.

use paddock_proto::*;

fn badge(state: AgentState) -> &'static str {
    match state {
        AgentState::Working => "●",
        AgentState::Blocked => "▲",
        AgentState::Done => "✔",
        AgentState::Idle => "○",
    }
}

fn rollup(r: &Rollup) -> String {
    let mut parts = Vec::new();
    for (count, label) in [(r.blocked, "blocked"), (r.done, "done"), (r.working, "working"), (r.idle, "idle")] {
        if count > 0 {
            parts.push(format!("{count} {label}"));
        }
    }
    if parts.is_empty() {
        "empty".into()
    } else {
        parts.join(", ")
    }
}

fn pane_label(p: &PaneInfo) -> String {
    match &p.agent {
        Some(a) => match &a.name {
            Some(name) => format!("{}:{name}", a.kind),
            None => a.kind.clone(),
        },
        None => p.title.clone(),
    }
}

/// Shortens `text` to `width` characters, marking the cut with an ellipsis.
fn clip(text: &str, width: usize) -> String {
    if text.chars().count() <= width {
        return text.to_string();
    }
    let mut out: String = text.chars().take(width.saturating_sub(1)).collect();
    out.push('…');
    out
}

fn pane_line(p: &PaneInfo) -> String {
    let mut line =
        format!("{:<5} {:<22} {} {:<8}", p.id, clip(&pane_label(p), 22), badge(p.state.state), p.state.state);
    if let Some(message) = &p.state.message {
        line.push_str(&format!(" {message}"));
    }
    if !p.alive {
        line.push_str(&format!(" [exited {}]", p.exit_code.map(|c| c.to_string()).unwrap_or_else(|| "?".into())));
    }
    line.trim_end().to_string()
}

pub fn tree(tree: &Tree) -> String {
    let mut out = String::new();
    for s in &tree.sessions {
        out.push_str(&format!("◆ {} ({})\n", s.name, s.id));
        if s.workspaces.is_empty() {
            out.push_str("  (no workspaces: agent-ctl workspace create --path <dir>)\n");
        }
        for w in &s.workspaces {
            let branch = w.branch.as_ref().map(|b| format!("  ⎇ {b}")).unwrap_or_default();
            out.push_str(&format!(
                "  ▸ {} ({})  {}{}  [{}]\n",
                w.name,
                w.id,
                paddock_config::display_path(std::path::Path::new(&w.path)),
                branch,
                rollup(&w.rollup)
            ));
            for t in &w.tabs {
                let focused = tree.focus.tab.as_deref() == Some(t.id.as_str());
                out.push_str(&format!(
                    "      {} {} ({}){}\n",
                    badge(t.rollup.state),
                    t.name,
                    t.id,
                    if focused { "  ← in view" } else { "" }
                ));
                for p in &t.panes {
                    out.push_str(&format!("          {}\n", pane_line(p)));
                }
            }
        }
    }
    out
}

pub fn sessions(sessions: &[SessionInfo]) -> String {
    sessions
        .iter()
        .map(|s| format!("{:<5} {:<20} {} workspace(s)  [{}]", s.id, s.name, s.workspaces.len(), rollup(&s.rollup)))
        .collect::<Vec<_>>()
        .join("\n")
}

pub fn workspaces(workspaces: &[WorkspaceInfo]) -> String {
    workspaces
        .iter()
        .map(|w| {
            format!(
                "{:<5} {:<24} {}{}  [{}]",
                w.id,
                w.name,
                paddock_config::display_path(std::path::Path::new(&w.path)),
                w.worktree
                    .as_ref()
                    .map(|wt| format!("  (worktree of {}, branch {})", wt.repo, wt.branch))
                    .unwrap_or_default(),
                rollup(&w.rollup)
            )
        })
        .collect::<Vec<_>>()
        .join("\n")
}

pub fn tabs(tabs: &[TabInfo]) -> String {
    tabs.iter()
        .map(|t| {
            format!("{:<5} {:<5} {:<16} {} pane(s)  [{}]", t.id, t.workspace, t.name, t.panes.len(), rollup(&t.rollup))
        })
        .collect::<Vec<_>>()
        .join("\n")
}

pub fn panes(panes: &[PaneInfo]) -> String {
    panes.iter().map(pane_line).collect::<Vec<_>>().join("\n")
}

pub fn agents(agents: &[AgentEntry]) -> String {
    if agents.is_empty() {
        return "no named agents (agent-ctl agent start <name> --kind <kind>)".into();
    }
    agents
        .iter()
        .map(|a| {
            format!(
                "{:<16} {:<10} {:<5} {} {:<8}{}{}",
                a.name,
                a.kind,
                a.pane,
                badge(a.state.state),
                a.state.state,
                if a.running { "" } else { " (not running)" },
                a.state.message.as_ref().map(|m| format!(" {m}")).unwrap_or_default()
            )
        })
        .collect::<Vec<_>>()
        .join("\n")
}

pub fn focus(f: &Focus) -> String {
    format!(
        "session {} workspace {} tab {} pane {}",
        f.session.as_deref().unwrap_or("-"),
        f.workspace.as_deref().unwrap_or("-"),
        f.tab.as_deref().unwrap_or("-"),
        f.pane.as_deref().unwrap_or("-")
    )
}

pub fn wait(w: &WaitResult) -> String {
    if w.timed_out {
        format!("timed out after {} ms; still {}", w.elapsed_ms, w.state.state)
    } else {
        match &w.state.message {
            Some(message) => format!("{} ({message})", w.state.state),
            None => w.state.state.to_string(),
        }
    }
}

pub fn server_info(i: &ServerInfo) -> String {
    format!(
        "running: pid {}, version {}\nsocket: {}\nconfig: {}\nstate:  {}\n{} session(s), {} workspace(s), {} tab(s), {} pane(s), {} named agent(s), {} UI client(s)",
        i.pid, i.version, i.socket, i.config_dir, i.state_dir, i.sessions, i.workspaces, i.tabs, i.panes, i.agents, i.ui_clients
    )
}

pub fn explain(e: &AgentExplain) -> String {
    let mut out = format!("pane {}: {} (from {:?})\n", e.pane, e.state.state, e.state.source).to_lowercase();
    if let Some(rule) = &e.state.rule {
        out.push_str(&format!("rule: {rule}\n"));
    }
    if let Some(message) = &e.state.message {
        out.push_str(&format!("message: {message}\n"));
    }
    match &e.agent {
        Some(a) => out.push_str(&format!(
            "agent: {}{} (found by {:?}, {})\n",
            a.kind,
            a.name.as_ref().map(|n| format!(" `{n}`")).unwrap_or_default(),
            a.detected_by,
            if a.running { "running" } else { "not running" }
        )),
        None => out.push_str("agent: none recognised\n"),
    }
    match &e.foreground {
        Some(p) => out.push_str(&format!("foreground: {} (pid {}) {}\n", p.name, p.pid, p.argv.join(" "))),
        None => out.push_str("foreground: unknown\n"),
    }
    out.push_str(&format!("shell at prompt: {}\n", if e.shell_idle { "yes" } else { "no" }));
    if let Some(ms) = e.last_output_ms_ago {
        out.push_str(&format!("last output: {ms} ms ago\n"));
    }
    if let Some(ms) = e.last_input_ms_ago {
        out.push_str(&format!("last input: {ms} ms ago\n"));
    }
    out.push_str("decisions:\n");
    for note in &e.notes {
        out.push_str(&format!("  - {note}\n"));
    }
    if !e.region.is_empty() {
        out.push_str("screen text the rules saw:\n");
        for line in &e.region {
            out.push_str(&format!("  | {line}\n"));
        }
    }
    out
}

pub fn event(event: &Event) -> String {
    match event {
        Event::TreeChanged { rev, reason } => format!("tree.changed rev={rev} {reason}"),
        Event::FocusChanged { focus: f } => format!("focus.changed {}", focus(f)),
        Event::PaneCreated { pane, tab, .. } => format!("pane.created {pane} in {tab}"),
        Event::PaneClosed { pane, .. } => format!("pane.closed {pane}"),
        Event::PaneExited { pane, exit_code } => {
            format!("pane.exited {pane} code={}", exit_code.map(|c| c.to_string()).unwrap_or_else(|| "?".into()))
        }
        Event::PaneResized { pane, rows, cols } => format!("pane.resized {pane} {rows}x{cols}"),
        Event::PaneOutput { pane, seq, data } => format!("pane.output {pane} seq={seq} {} bytes (base64)", data.len()),
        Event::PaneStateChanged { pane, agent, old, new, .. } => format!(
            "pane.state_changed {pane}{} {old} -> {}{}",
            agent.as_ref().map(|a| format!(" ({a})")).unwrap_or_default(),
            new.state,
            new.message.as_ref().map(|m| format!(": {m}")).unwrap_or_default()
        ),
        Event::AgentDetected { pane, kind, .. } => format!("agent.detected {kind} in {pane}"),
        Event::AgentExited { pane, kind, .. } => format!("agent.exited {kind} in {pane}"),
        Event::ConfigReloaded { warnings } => format!("config.reloaded {} problem(s)", warnings.len()),
        Event::EventsLost {} => "events.lost".into(),
        Event::ServerShutdown {} => "server.shutdown".into(),
    }
}
