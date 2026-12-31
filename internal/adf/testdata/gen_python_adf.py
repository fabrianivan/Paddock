# Records how alchemica's first version (alchemica/adf.py) turned random ADF documents into text,
# and text into ADF, for the Go port's differential test (TestMatchesPython in internal/adf).
#
#   .venv/bin/python internal/adf/testdata/gen_python_adf.py > internal/adf/testdata/python_adf.json
import json, pathlib, random, sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[3]))
from alchemica.adf import adf_to_text, text_to_adf  # noqa: E402

rng = random.Random(7)
WORDS = ["fix", "the", "Login", "page", "", " ", "  ", "a\nb", "straße", "İzmir", "日本", "🙂", "x\ty", "`code`", "**b**",
         "https://x.test/pull/1", "http://a.b", "line\r\nend", " ", "trailing ", " leading", "\n\n", "-", "1."]


def text():
    return "".join(rng.choice(WORDS) for _ in range(rng.randint(0, 4)))


def marks():
    out = []
    for _ in range(rng.randint(0, 2)):
        kind = rng.choice(["code", "strong", "em", "link", "underline"])
        m = {"type": kind}
        if kind == "link":
            m["attrs"] = rng.choice([{"href": "https://x.test"}, {"href": ""}, {}, None])
        out.append(m)
    return rng.choice([out, out, None])


def inline_node(depth):
    kind = rng.choice(["text"] * 5 + ["hardBreak", "mention", "emoji", "inlineCard", "blockCard", "status", "date", "weird"])
    if kind == "text":
        n = {"type": "text", "text": text()}
        m = marks()
        if m is not None:
            n["marks"] = m
        if rng.random() < 0.05:
            del n["text"]
        return n
    if kind == "mention":
        return {"type": kind, "attrs": rng.choice([{"text": "@Sam"}, {"text": ""}, {}, None])}
    if kind == "emoji":
        return {"type": kind, "attrs": rng.choice([{"text": "😀", "shortName": ":grin:"}, {"shortName": ":x:"}, {}, None])}
    if kind in ("inlineCard", "blockCard"):
        return {"type": kind, "attrs": rng.choice([{"url": "https://a.test/b"}, {}])}
    if kind == "status":
        return {"type": kind, "attrs": rng.choice([{"text": "IN PROGRESS"}, {}])}
    if kind == "date":
        return {"type": kind, "attrs": rng.choice([{"timestamp": "1700000000000"}, {"timestamp": 1700000000000},
                                                   {"timestamp": 1.5}, {"timestamp": 1e16}, {"timestamp": 123.0},
                                                   {"timestamp": 1.5e-07}, {"timestamp": 0.0001}, {}])}
    if kind == "weird":
        n = {"type": "inlineExtension"}
        if depth < 3 and rng.random() < 0.7:
            n["content"] = [inline_node(depth + 1) for _ in range(rng.randint(0, 2))]
        return n
    return {"type": kind}


def inlines(depth):
    return [inline_node(depth) for _ in range(rng.randint(0, 4))]


def block_node(depth):
    choices = ["paragraph"] * 4 + ["heading", "codeBlock", "rule", "mediaSingle", "media"]
    if depth < 2:
        choices += ["bulletList", "orderedList", "taskList", "blockquote", "panel", "table", "expand", "nestedExpand", "layout", "weirdLeaf"]
    kind = rng.choice(choices)
    if kind == "paragraph":
        n = {"type": kind}
        if rng.random() < 0.9:
            n["content"] = inlines(depth)
        return n
    if kind == "heading":
        return {"type": kind, "attrs": rng.choice([{"level": 1}, {"level": 3}, {"level": 6}, {}, None]), "content": inlines(depth)}
    if kind == "codeBlock":
        return {"type": kind, "attrs": rng.choice([{"language": "python"}, {"language": None}, {}, None]),
                "content": [{"type": "text", "text": text()}]}
    if kind in ("bulletList", "orderedList"):
        return {"type": kind, "content": [{"type": "listItem", "content": [block_node(depth + 1) for _ in range(rng.randint(0, 2))]}
                                          for _ in range(rng.randint(0, 3))]}
    if kind == "taskList":
        return {"type": kind, "content": [{"type": "taskItem", "attrs": rng.choice([{"state": "DONE"}, {"state": "TODO"}, {}]),
                                           "content": inlines(depth)} for _ in range(rng.randint(0, 3))]}
    if kind in ("blockquote", "layout"):
        return {"type": kind, "content": [block_node(depth + 1) for _ in range(rng.randint(0, 3))]}
    if kind == "panel":
        return {"type": kind, "attrs": rng.choice([{"panelType": "warning"}, {"panelType": "straße"}, {}]),
                "content": [block_node(depth + 1) for _ in range(rng.randint(0, 2))]}
    if kind == "table":
        return {"type": kind, "content": [{"type": "tableRow", "content": [
            {"type": rng.choice(["tableHeader", "tableCell"]), "content": [block_node(depth + 1) for _ in range(rng.randint(0, 2))]}
            for _ in range(rng.randint(0, 3))]} for _ in range(rng.randint(0, 3))]}
    if kind in ("expand", "nestedExpand"):
        return {"type": kind, "attrs": rng.choice([{"title": "Details"}, {"title": ""}, {}]),
                "content": [block_node(depth + 1) for _ in range(rng.randint(0, 2))]}
    if kind == "weirdLeaf":
        return rng.choice([{"type": "extension", "attrs": {}}, {"type": "text", "text": "loose"}, {"type": "hardBreak"}])
    return {"type": kind}


cases = []
for _ in range(800):
    doc = {"type": "doc", "version": 1, "content": [block_node(0) for _ in range(rng.randint(0, 5))]}
    cases.append({"adf": doc, "text": adf_to_text(doc)})
for value in (None, "already text", "  spaced  "):
    cases.append({"adf": value, "text": adf_to_text(value)})
back = []
for _ in range(300):
    t = "".join(rng.choice(WORDS + ["\n", "\n\n", " "]) for _ in range(rng.randint(0, 8)))
    back.append({"text": t, "adf": text_to_adf(t)})
out = sys.stdout  # one case per line: small, and still readable in a diff
out.write('{"to_text": [\n' + ",\n".join(json.dumps(c, ensure_ascii=False) for c in cases) + "\n],\n")
out.write('"to_adf": [\n' + ",\n".join(json.dumps(c, ensure_ascii=False) for c in back) + "\n]}\n")
