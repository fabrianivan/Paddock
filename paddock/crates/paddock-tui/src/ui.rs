//! Drawing: sidebar, tab bar, split panes, status line and overlays.

use crate::app::{App, Mode, Regions, Target};
use crate::geometry;
use crate::view::render_screen;
use paddock_config::SidebarSection;
use paddock_proto::*;
use ratatui::layout::{Alignment, Rect};
use ratatui::style::{Modifier, Style};
use ratatui::text::{Line, Span};
use ratatui::widgets::{Block, Borders, Clear, Paragraph};
use ratatui::Frame;

/// Decides where everything goes for a terminal of the given size.
pub fn layout(app: &mut App, area: Rect) {
    let mut regions = Regions::default();
    let mut body = area;
    if app.cfg.config.ui.status_bar && area.height > 3 {
        regions.status = Some(Rect::new(area.x, area.bottom() - 1, area.width, 1));
        body.height -= 1;
    }
    // The sidebar never takes more than a third of a narrow terminal, and
    // steps aside entirely when even that would be too thin to read.
    let width = app.cfg.config.ui.sidebar.width.clamp(12, 80).min(body.width / 3);
    if app.sidebar_visible && width >= 16 {
        regions.sidebar = Some(Rect::new(body.x, body.y, width, body.height));
        body.x += width;
        body.width -= width;
    }
    regions.tab_bar = Rect::new(body.x, body.y, body.width, 1.min(body.height));
    regions.main = Rect::new(body.x, body.y + regions.tab_bar.height, body.width, body.height - regions.tab_bar.height);

    if let Some(tab) = app.focused_tab() {
        let zoomed = app.zoomed.as_ref().filter(|z| tab.panes.iter().any(|p| p.id == **z));
        match (zoomed, &tab.layout) {
            (Some(pane), _) => regions.panes.push((pane.clone(), regions.main)),
            (None, Some(layout)) => geometry::place(layout, regions.main, &mut regions.panes),
            (None, None) => {}
        }
    }
    // Panes too small to hold a border and a cell are not drawn.
    regions.panes.retain(|(_, r)| r.width >= 3 && r.height >= 3);
    // Click targets come from the last frame drawn and stay valid until
    // the next one replaces them.
    regions.sidebar_rows = std::mem::take(&mut app.regions.sidebar_rows);
    regions.tabs = std::mem::take(&mut app.regions.tabs);
    app.regions = regions;
}

fn rollup_spans(app: &App, rollup: &Rollup) -> Vec<Span<'static>> {
    let mut spans = Vec::new();
    for (count, state) in
        [(rollup.blocked, AgentState::Blocked), (rollup.done, AgentState::Done), (rollup.working, AgentState::Working)]
    {
        if count > 0 {
            spans.push(Span::styled(
                format!(" {}{count}", app.palette.state_glyph(state)),
                app.palette.state_style(state),
            ));
        }
    }
    spans
}

fn truncate(text: &str, width: usize) -> String {
    if text.chars().count() <= width {
        text.to_string()
    } else {
        let mut out: String = text.chars().take(width.saturating_sub(1)).collect();
        out.push('…');
        out
    }
}

/// Breaks text at spaces into lines of at most `width` characters.
fn wrap(text: &str, width: usize) -> Vec<String> {
    let mut lines: Vec<String> = Vec::new();
    for word in text.split_whitespace() {
        match lines.last_mut() {
            Some(line) if line.chars().count() + 1 + word.chars().count() <= width => {
                line.push(' ');
                line.push_str(word);
            }
            _ => lines.push(word.to_string()),
        }
    }
    lines
}

fn section_header(app: &App, title: &str, width: u16) -> Line<'static> {
    let dashes = (width as usize).saturating_sub(title.chars().count() + 4);
    Line::from(Span::styled(format!("── {title} {}", "─".repeat(dashes)), app.palette.fg("dim")))
}

/// The sidebar's lines, each with what a click or Enter on it goes to.
fn sidebar_lines(app: &App, width: u16) -> Vec<(Line<'static>, Option<Target>)> {
    let p = &app.palette;
    let mut lines: Vec<(Line<'static>, Option<Target>)> = Vec::new();
    let name_width = (width as usize).saturating_sub(12).max(6);
    for section in &app.cfg.config.ui.sidebar.sections {
        match section {
            SidebarSection::Tree => {
                for session in &app.tree.sessions {
                    let mut spans = vec![Span::styled(
                        format!("{} {}", p.glyph("session"), session.name),
                        p.fg("accent").add_modifier(Modifier::BOLD),
                    )];
                    spans.extend(rollup_spans(app, &session.rollup));
                    lines.push((Line::from(spans), None));
                    if session.workspaces.is_empty() {
                        lines.push((Line::from(Span::styled("  no workspace yet", p.fg("dim"))), None));
                    }
                    for workspace in &session.workspaces {
                        let current = app.tree.focus.workspace.as_deref() == Some(workspace.id.as_str());
                        let marker =
                            if workspace.worktree.is_some() { p.glyph("worktree") } else { p.glyph("workspace") };
                        let mut style = p.fg("text");
                        if current {
                            style = style.add_modifier(Modifier::BOLD);
                        }
                        let mut spans =
                            vec![Span::styled(format!(" {marker} {}", truncate(&workspace.name, name_width)), style)];
                        spans.extend(rollup_spans(app, &workspace.rollup));
                        lines.push((Line::from(spans), Some(Target::Workspace(workspace.id.clone()))));
                        for tab in &workspace.tabs {
                            let in_view = app.tree.focus.tab.as_deref() == Some(tab.id.as_str());
                            let style =
                                if in_view { p.fg("accent").add_modifier(Modifier::BOLD) } else { p.fg("text") };
                            lines.push((
                                Line::from(vec![
                                    Span::styled(
                                        format!("   {} ", p.state_glyph(tab.rollup.state)),
                                        p.state_style(tab.rollup.state),
                                    ),
                                    Span::styled(truncate(&tab.name, name_width), style),
                                ]),
                                Some(Target::Tab(tab.id.clone())),
                            ));
                            if !app.cfg.config.ui.sidebar.show_panes {
                                continue;
                            }
                            for pane in &tab.panes {
                                let mut spans = vec![
                                    Span::styled(
                                        format!("     {} ", p.state_glyph(pane.state.state)),
                                        p.state_style(pane.state.state),
                                    ),
                                    Span::styled(truncate(&pane.label(), name_width), p.fg("dim")),
                                ];
                                if !pane.alive {
                                    spans.push(Span::styled(" exited", p.fg("dim")));
                                }
                                lines.push((Line::from(spans), Some(Target::Pane(pane.id.clone()))));
                            }
                        }
                    }
                }
            }
            SidebarSection::Agents => {
                if app.tree.agents.is_empty() {
                    continue;
                }
                lines.push((Line::default(), None));
                lines.push((section_header(app, "Agents", width), None));
                for agent in &app.tree.agents {
                    let mut spans = vec![
                        Span::styled(
                            format!(" {} ", p.state_glyph(agent.state.state)),
                            p.state_style(agent.state.state),
                        ),
                        Span::styled(truncate(&agent.name, name_width), p.fg("text")),
                        if agent.running {
                            Span::styled(format!(" {}", agent.state.state), p.state_style(agent.state.state))
                        } else {
                            Span::styled(" not running", p.fg("dim"))
                        },
                    ];
                    if let Some(message) = &agent.state.message {
                        let used: usize = spans.iter().map(|s| s.content.chars().count()).sum();
                        let room = (width as usize).saturating_sub(used + 1);
                        // A few characters of a message say nothing.
                        let message = if room < 6 { String::new() } else { truncate(message, room) };
                        spans.push(Span::styled(format!(" {message}"), p.fg("dim")));
                    }
                    lines.push((Line::from(spans), None));
                }
            }
            SidebarSection::Mods => {
                let mods = app.mods.lock().unwrap();
                for (command, output) in mods.commands.iter().zip(mods.outputs.iter()) {
                    lines.push((Line::default(), None));
                    lines.push((section_header(app, &command.title, width), None));
                    for text in output {
                        lines.push((Line::from(Span::styled(format!(" {text}"), p.fg("text"))), None));
                    }
                }
            }
        }
    }
    lines
}

fn draw_sidebar(app: &mut App, frame: &mut Frame, area: Rect) {
    let block = Block::default().borders(Borders::RIGHT).border_style(app.palette.fg("border"));
    let inner = block.inner(area);
    frame.render_widget(block, area);
    let selected = match &app.mode {
        Mode::Sidebar { selected } => app.sidebar_targets().get(*selected).cloned(),
        _ => None,
    };
    let lines = sidebar_lines(app, inner.width);
    // Keep the selected row on screen.
    let selected_row = selected.as_ref().and_then(|s| lines.iter().position(|(_, t)| t.as_ref() == Some(s)));
    let offset = selected_row.map(|row| row.saturating_sub(inner.height.saturating_sub(2) as usize)).unwrap_or(0);

    let mut rows = Vec::new();
    let mut rendered = Vec::new();
    for (i, (line, target)) in lines.into_iter().enumerate().skip(offset).take(inner.height as usize) {
        let y = inner.y + (i - offset) as u16;
        let line = if selected.is_some() && target == selected {
            // One style across the whole row: the badges' own colours would
            // vanish on the highlight.
            let mut text: String = line.spans.iter().map(|s| s.content.as_ref()).collect();
            let blank = (inner.width as usize).saturating_sub(text.chars().count());
            text.push_str(&" ".repeat(blank));
            Line::from(Span::styled(
                text,
                Style::default()
                    .fg(app.palette.color("sidebar_selected_fg"))
                    .bg(app.palette.color("sidebar_selected_bg"))
                    .add_modifier(Modifier::BOLD),
            ))
        } else {
            line
        };
        if let Some(target) = target {
            rows.push((y, target));
        }
        rendered.push(line);
    }
    frame.render_widget(Paragraph::new(rendered), inner);
    app.regions.sidebar_rows = rows;
}

fn draw_tab_bar(app: &mut App, frame: &mut Frame, area: Rect) {
    if area.height == 0 {
        return;
    }
    let p = &app.palette;
    let mut spans: Vec<Span<'static>> = Vec::new();
    let mut ranges = Vec::new();
    let mut x = area.x;
    let focused = app.tree.focus.tab.clone();
    if let Some(workspace) = app.focused_workspace() {
        for (i, tab) in workspace.tabs.iter().enumerate() {
            let active = focused.as_deref() == Some(tab.id.as_str());
            let label = format!(" {} {} ", i + 1, tab.name);
            let glyph = format!("{} ", p.state_glyph(tab.rollup.state));
            let width = (label.chars().count() + glyph.chars().count()) as u16;
            let style = if active {
                Style::default().fg(p.color("tab_active_fg")).bg(p.color("tab_active_bg")).add_modifier(Modifier::BOLD)
            } else {
                p.fg("tab_inactive_fg")
            };
            spans.push(Span::styled(label, style));
            spans.push(Span::styled(glyph, if active { style } else { p.state_style(tab.rollup.state) }));
            ranges.push((x, x + width, tab.id.clone()));
            x += width;
        }
        let mut right = format!(" {} ", workspace.name);
        if let Some(branch) = &workspace.branch {
            right.push_str(&format!("{} {branch} ", p.glyph("worktree")));
        }
        let used: usize = spans.iter().map(|s| s.content.chars().count()).sum();
        let room = (area.width as usize).saturating_sub(used);
        if right.chars().count() <= room {
            spans.push(Span::raw(" ".repeat(room - right.chars().count())));
            spans.push(Span::styled(right, p.fg("dim")));
        }
    }
    frame.render_widget(Paragraph::new(Line::from(spans)), area);
    app.regions.tabs = ranges;
}

fn draw_pane(app: &App, frame: &mut Frame, id: &str, area: Rect) {
    let p = &app.palette;
    let focused = app.focused_pane().as_deref() == Some(id) && matches!(app.mode, Mode::Normal | Mode::Scroll(_));
    let info = app.tree.pane(id);
    let scroll = match &app.mode {
        Mode::Scroll(state) if state.pane == id => Some(state),
        _ => None,
    };

    let mut title: Vec<Span<'static>> = vec![Span::styled(format!(" {id} "), p.fg("dim"))];
    if let Some(info) = info {
        let style = if focused { p.fg("accent").add_modifier(Modifier::BOLD) } else { p.fg("text") };
        title.push(Span::styled(truncate(&info.label(), (area.width as usize).saturating_sub(24).max(4)), style));
        title.push(Span::raw(" "));
        title.push(Span::styled(
            format!("{} {}", p.state_glyph(info.state.state), info.state.state),
            p.state_style(info.state.state),
        ));
        if !info.alive {
            title.push(Span::styled(
                format!(" exited {}", info.exit_code.map(|c| c.to_string()).unwrap_or_default()),
                p.fg("dim"),
            ));
        }
        title.push(Span::raw(" "));
    }
    let mut block = Block::bordered()
        .border_type(p.border)
        .border_style(p.fg(if focused { "border_focused" } else { "border" }))
        .title(Line::from(title));
    if let Some(state) = scroll {
        block = block.title(
            Line::from(Span::styled(
                format!(" scrolled back {} of {} · q returns ", state.offset, state.max),
                p.fg("accent"),
            ))
            .alignment(Alignment::Right),
        );
    } else if app.zoomed.as_deref() == Some(id) {
        block = block.title(Line::from(Span::styled(" zoomed ", p.fg("accent"))).alignment(Alignment::Right));
    } else if let Some(message) = info.and_then(|i| i.state.message.as_ref()) {
        block = block.title(
            Line::from(Span::styled(format!(" {} ", truncate(message, (area.width as usize / 2).max(8))), p.fg("dim")))
                .alignment(Alignment::Right),
        );
    }
    let inner = block.inner(area);
    frame.render_widget(block, area);

    let view = scroll.map(|s| &s.view).or_else(|| app.views.get(id));
    let selection = app.selection.as_ref().filter(|s| s.pane == id && s.dragged);
    match selection.map(|s| &s.screen).or_else(|| view.map(|v| v.parser.screen())) {
        Some(screen) => {
            render_screen(screen, inner, frame.buffer_mut());
            if let Some(selection) = selection {
                for (row, y) in (inner.y..inner.bottom()).enumerate() {
                    for (col, x) in (inner.x..inner.right()).enumerate() {
                        if selection.contains((row as u16, col as u16)) {
                            if let Some(cell) = frame.buffer_mut().cell_mut((x, y)) {
                                cell.modifier.toggle(Modifier::REVERSED);
                            }
                        }
                    }
                }
            }
            if focused && scroll.is_none() && !screen.hide_cursor() {
                let (row, col) = screen.cursor_position();
                if row < inner.height && col < inner.width {
                    frame.set_cursor_position((inner.x + col, inner.y + row));
                }
            }
        }
        None => frame.render_widget(Paragraph::new(Span::styled("attaching…", p.fg("dim"))), inner),
    }
}

fn draw_welcome(app: &App, frame: &mut Frame, area: Rect) {
    let prefix = app.prefix_label();
    let p = &app.palette;
    let lines = vec![
        Line::default(),
        Line::from(Span::styled("  paddock", p.fg("accent").add_modifier(Modifier::BOLD))),
        Line::default(),
        Line::from("  Nothing is open in this session yet."),
        Line::default(),
        Line::from(format!("  {prefix} W   open a workspace on a project directory")),
        Line::from(format!("  {prefix} ?   list every key")),
        Line::from(format!("  {prefix} q   leave (the daemon keeps running)")),
    ];
    frame.render_widget(Paragraph::new(lines), area);
}

fn draw_status(app: &App, frame: &mut Frame, area: Rect) {
    let p = &app.palette;
    let base = Style::default().fg(p.color("status_bar_fg")).bg(p.color("status_bar_bg"));
    let mut left: Vec<Span<'static>> = vec![Span::styled(
        " paddock ",
        Style::default().fg(p.color("tab_active_fg")).bg(p.color("accent")).add_modifier(Modifier::BOLD),
    )];
    let mode = match &app.mode {
        Mode::Normal if !app.pending.is_empty() => {
            Some(format!("{} …", app.pending.iter().map(|k| k.to_string()).collect::<Vec<_>>().join(" ")))
        }
        Mode::Normal => None,
        Mode::Sidebar { .. } => Some("SIDEBAR  ↑↓ move · enter open · esc back".into()),
        Mode::Scroll(_) => Some("SCROLL  ↑↓ line · PgUp/PgDn page · g top · q back".into()),
        Mode::Prompt(_) => Some("enter confirms · esc cancels".into()),
        Mode::Confirm { .. } => Some("y confirms · any other key cancels".into()),
        Mode::Help { .. } => Some("↑↓ scroll · any other key closes".into()),
    };
    if let Some(mode) = mode {
        left.push(Span::styled(format!(" {mode} "), p.fg("accent").add_modifier(Modifier::BOLD)));
    }
    if let Some((text, is_error, _)) = &app.message {
        let style = if *is_error { p.state_style(AgentState::Blocked) } else { base };
        let used: usize = left.iter().map(|s| s.content.chars().count()).sum();
        let room = (area.width as usize).saturating_sub(used + 2);
        left.push(Span::styled(format!(" {} ", truncate(text, room)), style));
    }

    let mut total = Rollup::default();
    for session in &app.tree.sessions {
        total.merge(&session.rollup);
    }
    let mut right = rollup_spans(app, &total);
    right.push(Span::styled(format!("  {} ? help ", app.prefix_label()), base));

    let left_width: usize = left.iter().map(|s| s.content.chars().count()).sum();
    let right_width: usize = right.iter().map(|s| s.content.chars().count()).sum();
    let gap = (area.width as usize).saturating_sub(left_width + right_width);
    let mut spans = left;
    if left_width + right_width <= area.width as usize {
        spans.push(Span::styled(" ".repeat(gap), base));
        spans.extend(right);
    }
    frame.render_widget(Paragraph::new(Line::from(spans)).style(base), area);
}

fn centered(area: Rect, width: u16, height: u16) -> Rect {
    let width = width.min(area.width.saturating_sub(2)).max(1);
    let height = height.min(area.height.saturating_sub(2)).max(1);
    Rect::new(area.x + (area.width - width) / 2, area.y + (area.height - height) / 2, width, height)
}

fn draw_overlay(app: &App, frame: &mut Frame, area: Rect) {
    let p = &app.palette;
    match &app.mode {
        Mode::Prompt(prompt) => {
            // The hint wraps, so the box grows with it.
            let width = 70.min(area.width.saturating_sub(2)).max(8);
            let hint = wrap(&prompt.hint, width as usize - 2);
            let rect = centered(area, width, 4 + hint.len().max(1) as u16);
            frame.render_widget(Clear, rect);
            let block = Block::bordered().border_type(p.border).border_style(p.fg("border_focused")).title(Line::from(
                Span::styled(format!(" {} ", prompt.title), p.fg("accent").add_modifier(Modifier::BOLD)),
            ));
            let inner = block.inner(rect);
            frame.render_widget(block, rect);
            // Show the end of a value that is longer than the box.
            let room = inner.width.saturating_sub(3) as usize;
            let chars: Vec<char> = prompt.value.chars().collect();
            let shown: String = chars[chars.len().saturating_sub(room)..].iter().collect();
            let mut lines =
                vec![Line::from(vec![Span::styled("> ", p.fg("accent")), Span::raw(shown.clone())]), Line::default()];
            lines.extend(hint.into_iter().map(|text| Line::from(Span::styled(text, p.fg("dim")))));
            frame.render_widget(Paragraph::new(lines), inner);
            frame.set_cursor_position((inner.x + 2 + shown.chars().count() as u16, inner.y));
        }
        Mode::Confirm { question, .. } => {
            let rect = centered(area, (question.chars().count() as u16 + 6).max(30), 5);
            frame.render_widget(Clear, rect);
            let block = Block::bordered().border_type(p.border).border_style(p.state_style(AgentState::Blocked));
            let inner = block.inner(rect);
            frame.render_widget(block, rect);
            let lines = vec![
                Line::from(format!(" {question}")),
                Line::default(),
                Line::from(vec![
                    Span::styled(" y", p.fg("accent").add_modifier(Modifier::BOLD)),
                    Span::raw(" yes    "),
                    Span::styled("n", p.fg("accent").add_modifier(Modifier::BOLD)),
                    Span::raw(" no"),
                ]),
            ];
            frame.render_widget(Paragraph::new(lines), inner);
        }
        Mode::Help { scroll } => {
            let lines = app.help_lines();
            let key_width =
                lines.iter().filter(|(_, what)| !what.is_empty()).map(|(k, _)| k.chars().count()).max().unwrap_or(8)
                    + 2;
            let rect = centered(area, 86, area.height.saturating_sub(4));
            frame.render_widget(Clear, rect);
            let block = Block::bordered()
                .border_type(p.border)
                .border_style(p.fg("border_focused"))
                .title(Line::from(Span::styled(" Keys ", p.fg("accent").add_modifier(Modifier::BOLD))))
                .title(
                    Line::from(Span::styled(
                        format!(" edit {}/keybindings.json ", paddock_config::display_path(&app.cfg.dir)),
                        p.fg("dim"),
                    ))
                    .alignment(Alignment::Right),
                );
            let inner = block.inner(rect);
            frame.render_widget(block, rect);
            let text: Vec<Line> = lines
                .into_iter()
                .map(|(keys, what)| {
                    if what.is_empty() {
                        // A group heading, or the blank line before one.
                        Line::from(Span::styled(format!(" {keys}"), p.fg("dim").add_modifier(Modifier::BOLD)))
                    } else {
                        Line::from(vec![
                            Span::styled(format!("   {keys:<key_width$}"), p.fg("accent")),
                            Span::raw(what),
                        ])
                    }
                })
                .collect();
            let max_scroll = (text.len() as u16).saturating_sub(inner.height);
            frame.render_widget(Paragraph::new(text).scroll(((*scroll).min(max_scroll), 0)), inner);
        }
        _ => {}
    }
}

pub fn draw(app: &mut App, frame: &mut Frame) {
    let area = frame.area();
    if let Some(sidebar) = app.regions.sidebar {
        draw_sidebar(app, frame, sidebar);
    }
    let tab_bar = app.regions.tab_bar;
    draw_tab_bar(app, frame, tab_bar);
    if app.regions.panes.is_empty() {
        draw_welcome(app, frame, app.regions.main);
    }
    for (id, rect) in app.regions.panes.clone() {
        draw_pane(app, frame, &id, rect);
    }
    if let Some(status) = app.regions.status {
        draw_status(app, frame, status);
    }
    draw_overlay(app, frame, area);
}
