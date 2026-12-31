# Records how alchemica's first version (alchemica/commands.py) parsed random command lines, for
# the Go port's differential test (TestMatchesPython in internal/commands).
#
#   .venv/bin/python internal/commands/testdata/gen_python_commands.py > internal/commands/testdata/python_commands.json
import json, pathlib, random, sys

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parents[3]))
from alchemica.commands import HELP, CommandError, parse  # noqa: E402
from alchemica.config import Settings, Workspace  # noqa: E402

S = Settings(workspaces=[Workspace(id="alchemica", org="code-alchemica"), Workspace(id="acme", org="acme-logistics")])
FIXED = ["build WEB-123", "WEB-123", "kerjain web-123 in web-app", "build acme:OPS-7", "build Acme:ops-7 in warehouse",
         "build WEB-9 in acme/other on develop: use the v2 API", "build api#42 --publish", "work on code-alchemica/api#7 --review",
         "build acme:warehouse#3", "task api: add a /health endpoint\nreturning 200", "task acme:warehouse: add pallet scanning",
         "run e2e on 3f2a", "step 3f2a lint", "companies", "build globex:WEB-1", "approve 3f2a", "ship 3f2a91bc", "stop abc",
         "msg 3f2a also add a unit test", "help", "make me a sandwich", "", "   ", "--publish", "build WEB-1 --publish --review",
         "build WEB-1 --publishing", "build WEB-1 --publishé", "build WEB-1　--publish", "build web-١٢", "build api#١٢",
         "task in api: x", "TASK API: X", "Approve 3F2A", "msg 3f2a: hi", "msg 3f2a :hi", "build WEB-1 -- note", "build WEB-1: a\nb",
         "do WEB-1 from main", "fix acme:wms-31 in acme-logistics/warehouse on release/1.2 -- quickly", "work  on   WEB-1",
         "build WEB-1 in wärehouse", "build é:WEB-1", "status", "LS", "tasks", "sites", "?", "H", "step 3f2a l.i-n_t", "run e2e for 3f2a91bc"]
WORDS = ["build", "task", "run", "step", "msg", "approve", "cancel", "retry", "WEB-12", "web-3", "api#4", "acme:", "acme:OPS-7",
         "in", "on", "from", "web-app", "acme/warehouse", ":", "--", "--publish", "--review", "3f2a", "abc", "e2e", "for", "do",
         "work on", "kerjain", "x", "é", "\n", " ", "  ", "\t", "Acme:", "alchemica:", "globex:", "main", "release/1.2", "#", "-"]
rng = random.Random(5)
texts = list(FIXED)
for _ in range(1500):
    texts.append(" ".join(rng.choice(WORDS) for _ in range(rng.randint(1, 6))))
SP = [" ", "  ", "\t", "\u3000", " \n "]


def sp():
    return rng.choice(SP)


def pick(*options):
    return rng.choice(options)


for _ in range(900):  # well-formed commands, with odd spacing, case and Unicode
    kind = rng.randint(0, 3)
    if kind == 0:
        t = pick("", "build" + sp(), "Build" + sp(), "work" + sp() + "on" + sp(), "kerjain" + sp(), "fix" + sp(), "implement" + sp())
        t += pick("", "acme:", "Acme:", "alchemica:", "globex:", "a-b_c:", "é:")
        t += pick("WEB-12", "web-3", "OPS_X-7", "api#42", "acme/api#7", "a.b/c-d#1", "wärehouse#3", "api#١٢", "W-1", "WEB-")
        if rng.random() < 0.4:
            t += sp() + "in" + sp() + pick("web-app", "acme/warehouse", "wärehouse", "a/b/c", "x.y")
        if rng.random() < 0.4:
            t += sp() + pick("on", "from", "ON") + sp() + pick("develop", "release/1.2", "feat.x-y")
        if rng.random() < 0.4:
            t += pick(":", " --", "--", " : ") + pick(" use the v2 API", "a\nb", "", " multi  space ")
    elif kind == 1:
        t = pick("task", "TASK", "Task") + sp() + pick("", "in" + sp()) + pick("", "acme:", "globex:") + pick("api", "acme/warehouse", "wä") + pick(":", " : ", ":") + pick(" add x", "\nline two", "")
    elif kind == 2:
        t = pick("approve", "ship", "publish", "stop", "cancel", "retry", "rerun", "msg", "tell", "say", "reply", "message") + sp() + pick("3f2a", "abc", "3F2A", "3f2a91bc", "3f2a91bc0", "zz")
        if t.split()[0] in ("msg", "tell", "say", "reply", "message"):
            t += pick(" ", ": ", " : ", ":") + pick("hi", "also\nthis", "")
    else:
        t = pick("run", "step") + sp() + pick("e2e", "l.i-n_t", "é") + sp() + pick("on", "in", "for") + sp() + pick("3f2a", "abc")
        if rng.random() < 0.3:
            t = "step" + sp() + pick("3f2a", "ab") + sp() + pick("lint", "e2e.x")
    for flag in ("--publish", "--review"):
        if rng.random() < 0.15:
            t += pick(" ", "\t") + flag + pick("", "x", ".", "é")
    texts.append(t)
out = []
seen = set()
for t in texts:
    if t in seen:
        continue
    seen.add(t)
    try:
        c = parse(t, S)
        out.append({"text": t, "action": c.action, "job": c.job, "say": c.text, "spec": c.spec.to_dict() if c.spec else None})
    except CommandError as e:
        out.append({"text": t, "error": str(e).replace(HELP, "{HELP}")})  # the help, once is enough
sys.stdout.write("[\n" + ",\n".join(json.dumps(c, ensure_ascii=False) for c in out) + "\n]\n")
