"""Atlassian Document Format (Jira Cloud rich text) <-> plain Markdown-ish text."""

from __future__ import annotations

from typing import Any


def adf_to_text(node: Any) -> str:
    if node is None:
        return ""
    if isinstance(node, str):  # Jira Server / v2 API already returns text
        return node
    return _block(node).strip()


def _inline(nodes: list[dict[str, Any]] | None) -> str:
    out: list[str] = []
    for n in nodes or []:
        t = n.get("type")
        if t == "text":
            text = n.get("text", "")
            for m in n.get("marks", []) or []:
                mt = m.get("type")
                if mt == "code":
                    text = f"`{text}`"
                elif mt == "strong":
                    text = f"**{text}**"
                elif mt == "em":
                    text = f"_{text}_"
                elif mt == "link":
                    href = (m.get("attrs") or {}).get("href", "")
                    text = f"[{text}]({href})" if href and href != text else text
            out.append(text)
        elif t == "hardBreak":
            out.append("\n")
        elif t == "mention":
            out.append((n.get("attrs") or {}).get("text") or "@someone")
        elif t == "emoji":
            out.append((n.get("attrs") or {}).get("text") or (n.get("attrs") or {}).get("shortName", ""))
        elif t in ("inlineCard", "blockCard"):
            out.append((n.get("attrs") or {}).get("url", ""))
        elif t == "status":
            out.append(f"[{(n.get('attrs') or {}).get('text', '')}]")
        elif t == "date":
            out.append(str((n.get("attrs") or {}).get("timestamp", "")))
        elif "content" in n:
            out.append(_inline(n["content"]))
    return "".join(out)


def _block(node: dict[str, Any], depth: int = 0) -> str:
    t = node.get("type")
    content = node.get("content") or []
    if t == "doc":
        return "\n\n".join(s for s in (_block(c, depth) for c in content) if s.strip())
    if t == "paragraph":
        return _inline(content)
    if t == "heading":
        level = (node.get("attrs") or {}).get("level", 2)
        return f"{'#' * level} {_inline(content)}"
    if t in ("bulletList", "orderedList"):
        lines = []
        for i, item in enumerate(content, 1):
            marker = f"{i}." if t == "orderedList" else "-"
            body = "\n".join(_block(c, depth + 1) for c in item.get("content") or [])
            body = body.replace("\n", "\n" + "  " * (depth + 1))
            lines.append(f"{'  ' * depth}{marker} {body}")
        return "\n".join(lines)
    if t == "taskList":
        lines = []
        for item in content:
            done = (item.get("attrs") or {}).get("state") == "DONE"
            lines.append(f"{'  ' * depth}- [{'x' if done else ' '}] {_inline(item.get('content'))}")
        return "\n".join(lines)
    if t == "codeBlock":
        lang = (node.get("attrs") or {}).get("language") or ""
        return f"```{lang}\n{_inline(content)}\n```"
    if t == "blockquote":
        inner = "\n\n".join(_block(c, depth) for c in content)
        return "\n".join("> " + line for line in inner.splitlines())
    if t == "panel":
        kind = (node.get("attrs") or {}).get("panelType", "info").upper()
        inner = "\n\n".join(_block(c, depth) for c in content)
        return f"[{kind}] {inner}"
    if t == "rule":
        return "---"
    if t == "table":
        rows = []
        for r_i, row in enumerate(content):
            cells = [" ".join(_block(c, depth) for c in cell.get("content") or []) for cell in row.get("content") or []]
            rows.append("| " + " | ".join(c.replace("\n", " ") for c in cells) + " |")
            if r_i == 0:
                rows.append("|" + "---|" * len(cells))
        return "\n".join(rows)
    if t in ("mediaSingle", "mediaGroup", "media"):
        return "[attachment]"
    if t in ("expand", "nestedExpand"):
        title = (node.get("attrs") or {}).get("title", "")
        inner = "\n\n".join(_block(c, depth) for c in content)
        return f"{title}\n{inner}" if title else inner
    if content:
        if all(c.get("type") in _INLINE for c in content):
            return _inline(content)
        return "\n\n".join(_block(c, depth) for c in content)
    return _inline([node])


_INLINE = {"text", "hardBreak", "mention", "emoji", "inlineCard", "status", "date"}


def text_to_adf(text: str) -> dict[str, Any]:
    """Plain text (with bare URLs) -> ADF document, one paragraph per blank-line-separated block."""
    paragraphs = []
    for block in text.strip().split("\n\n"):
        nodes: list[dict[str, Any]] = []
        for li, line in enumerate(block.split("\n")):
            if li:
                nodes.append({"type": "hardBreak"})
            for wi, word in enumerate(line.split(" ")):
                piece = word if wi == 0 else " " + word
                if word.startswith(("http://", "https://")):
                    if wi:
                        nodes.append({"type": "text", "text": " "})
                    nodes.append({"type": "text", "text": word, "marks": [{"type": "link", "attrs": {"href": word}}]})
                elif piece:
                    if nodes and nodes[-1]["type"] == "text" and not nodes[-1].get("marks"):
                        nodes[-1]["text"] += piece
                    else:
                        nodes.append({"type": "text", "text": piece})
        paragraphs.append({"type": "paragraph", "content": nodes or [{"type": "text", "text": " "}]})
    return {"type": "doc", "version": 1, "content": paragraphs}
