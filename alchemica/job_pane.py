"""What runs inside a job's paddock pane: the agent, the checks and the steps, one after another.

Paddock (the server) and this process talk through two append-only files in the job's private
folder, so either side can be restarted without the other noticing:

- in.jsonl   server -> pane: {"type": "agent" | "exec", "n": 1, ...} to run something, "stop" to
             interrupt it, "event" for the job's progress, "reply" to something typed here
- out.jsonl  pane -> server: agent events, output lines and results for request n, and "action"
             for what was typed: /approve, /cancel, /retry, or a message for the agent

The pane says what it is doing with paddock's status sequence (OSC 7501), so the job shows as
working, blocked (it needs you) or done in paddock's sidebar.

    python -P -m alchemica.job_pane <folder>      # -P: never import from the job's own worktree
"""

from __future__ import annotations

import asyncio
import json
import os
import re
import select
import shutil
import signal
import subprocess
import sys
import textwrap
import threading
from dataclasses import asdict
from pathlib import Path
from typing import Any

try:
    import fcntl
except ImportError:  # Windows: paddock mode isn't offered there
    fcntl = None  # type: ignore[assignment]

BOLD, DIM, RED, GREEN, YELLOW, CYAN, RESET = ("\x1b[1m", "\x1b[2m", "\x1b[31m", "\x1b[32m", "\x1b[33m", "\x1b[36m", "\x1b[0m")
POLL = 0.1
KIND = "job"  # what paddock calls these panes: job:web-12-3f2a
MAX_STATUS = 80
IDLE_STATUSES = ("awaiting_approval", "done", "failed", "cancelled")
CLOSED = "The job's paddock pane was closed while it was running. Retry opens a new one."
HELP = """\
  /approve        push the branch and open the pull request
  /diff           everything this job changed
  /retry          run a failed or cancelled job again
  /cancel         stop the job (ctrl+c does the same while it runs)
  /close          close this workspace; the job and its files stay
  anything else   goes to the agent as a follow-up"""


# ---- the files both sides use ------------------------------------------------------------------


def append(path: Path, obj: dict[str, Any]) -> None:
    """One JSON object per line, written in one go so that a reader never sees half of one for long."""
    data = (json.dumps(obj, default=str) + "\n").encode()
    fd = os.open(path, os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o600)
    try:
        view = memoryview(data)
        while view:
            view = view[os.write(fd, view):]
    finally:
        os.close(fd)


class Tail:
    """Reads the lines another process appends to a file."""

    def __init__(self, path: Path, at_end: bool = False):
        self.path = path
        self.offset = path.stat().st_size if at_end and path.exists() else 0
        self.rest = b""

    def read(self) -> list[dict[str, Any]]:
        try:
            with self.path.open("rb") as f:
                f.seek(self.offset)
                data = f.read()
        except FileNotFoundError:
            return []
        self.offset += len(data)
        *lines, self.rest = (self.rest + data).split(b"\n")
        out = []
        for line in lines:
            try:
                obj = json.loads(line)
            except ValueError:
                continue
            if isinstance(obj, dict):
                out.append(obj)
        return out


def lock(path: Path, shared: bool = False) -> int | None:
    """Takes a lock that goes away with this process, or None when someone else has it."""
    if fcntl is None:
        return None
    fd = os.open(path, os.O_RDWR | os.O_CREAT, 0o600)
    os.set_inheritable(fd, False)
    try:
        fcntl.flock(fd, (fcntl.LOCK_SH if shared else fcntl.LOCK_EX) | fcntl.LOCK_NB)
        return fd
    except OSError:
        os.close(fd)
        return None


def is_held(path: Path) -> bool:
    if not path.exists():
        return False
    fd = lock(path)
    if fd is None:
        return True
    os.close(fd)
    return False


# ---- what the pane shows -----------------------------------------------------------------------


def clean(text: Any) -> str:
    """Text from the agent, a ticket or a command, without anything that could drive the terminal."""
    s = re.sub(r"\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?", "", str(text or ""))
    return "".join(c for c in s.replace("\r\n", "\n") if c in "\n\t" or (ord(c) >= 32 and not 127 <= ord(c) < 160))


def wrap(text: str, width: int) -> str:
    """Breaks long lines between words. Continuations line up under a list item's text."""
    out: list[str] = []
    for line in text.split("\n"):
        if len(line) <= width:
            out.append(line)
            continue
        indent = re.match(r"\s*(?:[-*•]\s+|\d+[.)]\s+)?", line)
        out += textwrap.wrap(line, max(width, 10), subsequent_indent=" " * len(indent.group() if indent else ""),
                             break_long_words=False, break_on_hyphens=False, drop_whitespace=True) or [""]
    return "\n".join(out)


def one_line(text: Any, limit: int = 200) -> str:
    s = " ".join(clean(text).split())
    return s if len(s) <= limit else s[: limit - 1] + "…"


def status_sequence(state: str, message: str = "") -> str:
    """paddock's OSC 7501. Terminals that don't know it ignore it."""
    msg = "".join(f"%{ord(c):02X}" if c in ";%" else c for c in one_line(message, MAX_STATUS))
    return f"\x1b]7501;{state};agent={KIND}" + (f";message={msg}" if msg else "") + "\x07"


VERBS = {"Read": "read", "Write": "write", "Edit": "edit", "MultiEdit": "edit", "NotebookEdit": "edit", "Grep": "search", "Glob": "find"}


def tool_line(d: dict[str, Any]) -> str:
    """One line for a tool call: `$ npm test`, `edit cart.py`."""
    name = str(d.get("name") or "tool")
    if name == "Bash":
        return "$ " + one_line(d.get("command"), 160)
    if name in VERBS:
        return f"{VERBS[name]} {one_line(d.get('pattern') or d.get('path'), 160)}"
    if name == "TodoWrite":
        return "plan"
    return f"{name} {one_line(d.get('description') or d.get('input') or '', 120)}".rstrip()


def render_agent(type_: str, d: dict[str, Any], last_tool: dict[str, str]) -> str:
    """An agent event as text for the pane; "" for the ones nobody needs to see."""
    if type_ == "agent.text":
        return f"\n{clean(d.get('text')).strip()}\n"
    if type_ == "agent.thinking":
        return f"{DIM}  {one_line(d.get('text'), 160)}{RESET}"
    if type_ == "agent.tool":
        last_tool[str(d.get("id"))] = str(d.get("name"))
        if d.get("name") == "TodoWrite":
            marks = {"completed": f"{GREEN}✓{RESET}", "in_progress": f"{YELLOW}●{RESET}"}
            return "\n".join(f"  {marks.get(t.get('status'), '○')} {one_line(t.get('content'), 160)}" for t in d.get("todos") or [])
        verb, _, rest = tool_line(d).partition(" ")
        return f"{CYAN}{verb}{RESET} {rest}"
    if type_ == "agent.tool_result":
        lines = [ln for ln in clean(d.get("output")).split("\n") if ln.strip()]
        if d.get("is_error"):
            if lines and lines[0].startswith("PreToolUse:"):
                return ""  # refused, which `agent.denied` has just said
            return "\n".join(f"{RED}  {ln[:200]}{RESET}" for ln in lines[-6:])
        if last_tool.get(str(d.get("id"))) == "Bash" and lines:
            more = [f"{DIM}  … {len(lines) - 4} more lines{RESET}"] if len(lines) > 5 else []
            return "\n".join(more + [f"{DIM}  {ln[:200]}{RESET}" for ln in (lines[-4:] if more else lines)])
        return ""
    if type_ == "agent.denied":
        return f"{YELLOW}  not allowed: {one_line(d.get('reason'), 240)}{RESET}"
    if type_ == "agent.result":
        cost = f", ${d['cost_usd']:.2f}" if d.get("cost_usd") else ""
        return f"{DIM}  {d.get('turns') or 0} turns{cost}{RESET}"
    return ""


# ---- the process -------------------------------------------------------------------------------


class JobPane:
    def __init__(self, folder: Path):
        self.dir = folder
        self.info: dict[str, Any] = json.loads((folder / "job.json").read_text())
        self.worktree = Path(self.info["worktree"])
        self.inbox = Tail(folder / "in.jsonl")
        self.out_path = folder / "out.jsonl"
        self.status = "running"
        self.current: asyncio.Task[None] | None = None
        self.interrupt: Any = None  # how to stop what is running now
        self.said = ""  # the last thing typed here, so it isn't shown twice
        self.prompted = False
        self.blank = False  # whether the last line shown was empty
        self.closing = asyncio.Event()

    # ---- terminal ----------------------------------------------------------------------
    def show(self, text: str = "") -> None:
        if self.blank:  # one empty line between things is enough
            text = text.lstrip("\n")
            if not text:
                return
        self.blank = text == "" or text.endswith("\n")
        text = text.rstrip("\n") + ("\n\n" if self.blank and text else "\n")
        if self.prompted:
            self.prompted = False
            text = "\r\x1b[K" + text
        self.write(text)

    @staticmethod
    def write(text: str) -> None:
        try:
            sys.stdout.write(text)
            sys.stdout.flush()
        except OSError:  # the pane was closed: the loop is about to end
            pass

    def state(self, state: str, message: str = "") -> None:
        self.write(status_sequence(state, message))

    def prompt(self) -> None:
        self.write(f"{BOLD}{one_line(self.info['label'])} ›{RESET} ")
        self.prompted = True

    def header(self) -> None:
        i = self.info
        self.write("\x1b[H\x1b[2J")  # the command that started this is of no interest
        self.show(f"{BOLD}{one_line(i['ref'])}  {one_line(i['title'])}{RESET}")
        self.show(f"{DIM}{one_line(i['repo'])} · {one_line(i['branch'])}" + (f" · {one_line(i['url'])}" if i.get("url") else "") + RESET)

    # ---- requests ----------------------------------------------------------------------
    def send(self, obj: dict[str, Any]) -> None:
        if self.closing.is_set() and obj.get("type") in ("outcome", "exit"):
            # It ended because its pane was closed, which is not a result.
            obj = {"n": obj["n"], "type": "error", "message": CLOSED}
        append(self.out_path, obj)

    async def run_agent(self, req: dict[str, Any]) -> None:
        from .agent import AgentContext, make_backend
        from .config import AgentConfig

        n, envelope = req["n"], req["envelope"]
        secrets = self._take(req.get("secrets"))
        os.environ.update(secrets)  # Claude's own key; Jira's and GitHub's never come here
        cfg = AgentConfig(**{k: v for k, v in envelope["agent"].items() if k in AgentConfig.__dataclass_fields__})
        ctx = AgentContext(**envelope["ctx"])
        backend = make_backend(cfg, ctx.org)
        tools: dict[str, str] = {}
        self.state("working", "starting" if not envelope.get("resume") else "carrying on")

        async def emit(type_: str, data: dict[str, Any]) -> None:
            self.send({"n": n, "type": "event", "event": type_, "data": data})
            text = render_agent(type_, data, tools)
            if text:
                width = shutil.get_terminal_size().columns
                self.show(wrap(text, width) if type_ == "agent.text" else text)
            if type_ == "agent.tool" and data.get("name") != "TodoWrite":
                self.state("working", tool_line(data))

        self.interrupt = backend.interrupt
        try:
            outcome = await backend.run(envelope["prompt"], self.worktree, ctx, emit, resume=envelope.get("resume"))
        except asyncio.CancelledError:
            self.send({"n": n, "type": "error", "message": "interrupted"})
            raise
        except Exception as e:  # noqa: BLE001 - the server decides what a failed run means
            self.show(f"{RED}{clean(e)[:2000]}{RESET}")
            self.send({"n": n, "type": "error", "message": str(e)[:4000]})
        else:
            self.send({"n": n, "type": "outcome", "data": asdict(outcome)})
        finally:
            for key in secrets:
                os.environ.pop(key, None)

    async def run_command(self, req: dict[str, Any]) -> None:
        n, command = req["n"], req["command"]
        self.show(f"\n{CYAN}${RESET} {BOLD}{one_line(command, 400)}{RESET}")
        self.state("working", command)
        env = {**os.environ, "GIT_TERMINAL_PROMPT": "0", **(req.get("env") or {})}
        proc = await asyncio.create_subprocess_shell(
            command, cwd=self.worktree, env=env, stdin=asyncio.subprocess.DEVNULL,
            stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT, start_new_session=True, limit=1 << 20,
        )

        async def stop() -> None:
            self._signal(proc, signal.SIGTERM)

        self.interrupt = stop

        async def pump() -> None:
            assert proc.stdout
            while True:
                try:
                    raw = await proc.stdout.readline()
                except ValueError:  # one enormous line: skip it rather than stop the command
                    continue
                if not raw:
                    break
                line = raw.decode(errors="replace").rstrip()
                self.send({"n": n, "type": "line", "line": line})
                self.show(clean(line))

        try:
            await asyncio.wait_for(asyncio.gather(pump(), proc.wait()), req.get("timeout"))
        except asyncio.TimeoutError:
            self._signal(proc, signal.SIGKILL)
            self.show(f"{RED}stopped: it took longer than {req.get('timeout'):.0f} seconds{RESET}")
            self.send({"n": n, "type": "timeout"})
            return
        except asyncio.CancelledError:
            self._signal(proc, signal.SIGKILL)
            self.send({"n": n, "type": "error", "message": "interrupted"})
            raise
        code = proc.returncode or 0
        if code:
            self.show(f"{RED}exit {code}{RESET}")
        self.send({"n": n, "type": "exit", "code": code})

    @staticmethod
    def _signal(proc: asyncio.subprocess.Process, sig: int) -> None:
        try:
            os.killpg(proc.pid, sig)  # it leads its own session, so this reaches what it started too
        except (ProcessLookupError, PermissionError):
            pass

    def _take(self, name: str | None) -> dict[str, str]:
        """Values that mustn't stay on disk: read once, then deleted."""
        if not name:
            return {}
        path = self.dir / Path(name).name
        try:
            return json.loads(path.read_text())
        finally:
            path.unlink(missing_ok=True)

    async def _run(self, req: dict[str, Any]) -> None:
        try:
            await (self.run_agent(req) if req["type"] == "agent" else self.run_command(req))
        except asyncio.CancelledError:
            pass
        except Exception as e:  # noqa: BLE001 - never leave the server waiting
            self.show(f"{RED}{clean(e)}{RESET}")
            self.send({"n": req.get("n"), "type": "error", "message": f"{type(e).__name__}: {e}"})
        finally:
            self.interrupt = None
            self.current = None

    async def stop_current(self) -> None:
        task, interrupt = self.current, self.interrupt
        if task is None:
            return
        self.show(f"{YELLOW}stopping…{RESET}")
        if interrupt:
            await interrupt()
        done, _ = await asyncio.wait({task}, timeout=5)
        if not done:
            task.cancel()
            await asyncio.wait({task}, timeout=5)

    # ---- the job's progress ------------------------------------------------------------
    def on_event(self, type_: str, d: dict[str, Any]) -> None:
        if type_ == "status":
            self.on_status(str(d.get("status")), d)
        elif type_ == "log":
            self.show(f"{DIM}{one_line(d.get('line'), 300)}{RESET}")
        elif type_ == "checks":
            self.show(f"{GREEN}checks passed{RESET}" if d.get("passed") else f"{RED}checks failed{RESET}")
        elif type_ == "step" and d.get("status") in ("fail", "warn", "skip"):
            self.show(f"{YELLOW}step {one_line(d.get('name'))}: {d['status']} {one_line(d.get('detail'))}{RESET}")
        elif type_ == "diff" and d.get("stat"):
            self.show(f"\n{BOLD}Changes{RESET}\n{clean(d['stat'])}")
        elif type_ == "pr":
            self.show(f"\n{GREEN}Pull request:{RESET} {one_line(d.get('url'))}")
            self.info["pr"] = one_line(d.get("url"))
        elif type_ == "error":
            self.info["error"] = one_line(d.get("message"), 400)
        elif type_ == "user.message" and one_line(d.get("text"), 4000) != self.said:
            self.show(f"\n{BOLD}› {clean(d.get('text'))}{RESET}")
        self.said = "" if type_ == "user.message" else self.said

    def on_status(self, status: str, d: dict[str, Any]) -> None:
        self.status = status
        if status == "awaiting_approval":
            self.state("blocked", "ready for your review")
            self.show(f"\n{BOLD}Ready for your review.{RESET} /approve pushes it and opens the pull request, /diff shows it.")
            self.show(f"{DIM}Or type what should change. /help lists everything.{RESET}")
        elif status == "done":
            self.state("done", self.info.get("pr") or "finished")
            self.show(f"\n{GREEN}{BOLD}Done.{RESET} {one_line(d.get('note'))}".rstrip())
        elif status == "failed":
            error = self.info.get("error") or "the job failed"
            self.state("blocked", f"failed: {error}")
            self.show(f"\n{RED}{BOLD}Failed:{RESET} {error}\n{DIM}/retry runs it again. A message tells the agent what to do differently.{RESET}")
        elif status == "cancelled":
            self.state("idle", "cancelled")
            self.show(f"\n{YELLOW}Cancelled.{RESET} {DIM}/retry runs it again.{RESET}")
        elif status in ("queued", "running"):
            self.info.pop("error", None)
            self.state("working", str(d.get("note") or ""))
        elif status == "publishing":
            self.state("working", "pushing")
            self.show(f"\n{BOLD}Publishing{RESET}")

    # ---- the person ---------------------------------------------------------------------
    def act(self, action: str, text: str = "") -> None:
        if not is_held(self.dir.parent / "server.lock"):
            self.show(f"{RED}Paddock isn't running, so nothing was sent.{RESET} Start it with `paddock serve`, then try again.")
            return
        self.send({"type": "action", "action": action, "text": text})

    async def on_typed(self, text: str) -> None:
        self.prompted = False
        text = clean(text).strip()
        word = text.split()[0].lower() if text else ""
        if not text:
            pass
        elif word in ("/help", "/?"):
            self.show(HELP)
        elif word == "/diff":
            await asyncio.to_thread(self.diff)
        elif word in ("/approve", "/retry", "/cancel"):
            self.act(word[1:])
        elif word == "/close":
            self.close_workspace()
        elif word.startswith("/"):
            self.show(f"{YELLOW}There's no {word}.{RESET}\n{HELP}")
        else:
            self.said = one_line(text, 4000)
            self.act("message", text)

    def diff(self) -> None:
        git = ["git", "--no-pager", "-C", str(self.worktree)]
        subprocess.run([*git, "add", "-A", "--intent-to-add"], capture_output=True)
        base = f"origin/{self.info['base']}"
        fork = subprocess.run([*git, "merge-base", base, "HEAD"], capture_output=True, text=True).stdout.strip()
        # --no-ext-diff, --no-textconv: a repository can't choose a program to run here
        shown = subprocess.run([*git, "diff", "--color=always", "--no-ext-diff", "--no-textconv", "--stat", "--patch", fork or base],
                               capture_output=True, text=True, errors="replace").stdout
        lines = shown.splitlines()
        self.show("\n".join(re.sub(r"[\x00-\x08\x0b-\x1a\x1c-\x1f]|\x1b(?!\[[0-9;]*[mK])", "", ln) for ln in lines[:2000]) or "No changes.")
        if len(lines) > 2000:
            self.show(f"{DIM}… {len(lines) - 2000} more lines: git diff {fork[:10]}{RESET}")

    def close_workspace(self) -> None:
        ctl, ws = self.info.get("agent_ctl"), self.info.get("workspace_id")
        if self.current:
            self.show(f"{YELLOW}The job is running. /cancel it first.{RESET}")
        elif ctl and ws:
            subprocess.Popen([ctl, "--socket", self.info["socket"], "workspace", "close", ws], stdout=subprocess.DEVNULL,
                             stderr=subprocess.DEVNULL, start_new_session=True)
        else:
            self.closing.set()

    def _stdin(self, loop: asyncio.AbstractEventLoop, typed: asyncio.Queue[str | None]) -> None:
        """A thread: whole lines from the terminal. Lines that arrive together (a paste, or
        `agent-ctl agent prompt` with several lines) are one message."""
        while True:
            try:
                data = os.read(0, 65536)
                while data and select.select([0], [], [], 0.05)[0]:
                    more = os.read(0, 65536)
                    if not more:
                        break
                    data += more
            except InterruptedError:
                continue
            except OSError:
                data = b""
            loop.call_soon_threadsafe(typed.put_nowait, data.decode(errors="replace") if data else None)
            if not data:
                return

    # ---- main loop ------------------------------------------------------------------------
    async def main(self) -> int:
        held = lock(self.dir / "pane.lock")
        if held is None:
            print("This job already has a pane.", file=sys.stderr)
            return 1
        loop = asyncio.get_running_loop()
        typed: asyncio.Queue[str | None] = asyncio.Queue()
        threading.Thread(target=self._stdin, args=(loop, typed), daemon=True).start()
        for sig in (signal.SIGHUP, signal.SIGTERM):
            loop.add_signal_handler(sig, self.closing.set)
        loop.add_signal_handler(signal.SIGINT, lambda: typed.put_nowait("\x03"))
        self.header()
        self.send({"type": "ready", "pid": os.getpid()})
        try:
            while not self.closing.is_set():
                for msg in self.inbox.read():
                    await self.on_message(msg)
                while not typed.empty():
                    text = typed.get_nowait()
                    if text is None:  # the terminal went away
                        self.closing.set()
                        break
                    if text == "\x03":
                        if self.status in IDLE_STATUSES:
                            self.show(f"\n{DIM}/close closes this workspace.{RESET}")
                        else:
                            self.show()
                            self.act("cancel")
                    else:
                        await self.on_typed(text)
                if self.status in IDLE_STATUSES and self.current is None and not self.prompted:
                    self.prompt()
                await asyncio.sleep(POLL)
        finally:
            await self.stop_current()
            self.send({"type": "gone"})
        return 0

    async def on_message(self, msg: dict[str, Any]) -> None:
        kind = msg.get("type")
        if kind in ("agent", "exec"):
            if self.current:  # the server runs one thing at a time; this one lost its reader
                await self.stop_current()
            self.status = "running"
            self.current = asyncio.create_task(self._run(msg))
        elif kind == "stop":
            await self.stop_current()
        elif kind == "event":
            self.on_event(str(msg.get("event")), msg.get("data") or {})
        elif kind == "reply":
            self.show(f"{YELLOW}{one_line(msg.get('text'), 500)}{RESET}")


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 1 or not (Path(args[0]) / "job.json").is_file():
        print("usage: python -P -m alchemica.job_pane <job folder> (Paddock starts this in a paddock pane)", file=sys.stderr)
        return 2
    # The agent must not steer paddock: it could type into other panes, or answer for you.
    for key in [k for k in os.environ if k.startswith("PADDOCK")]:
        del os.environ[key]
    return asyncio.run(JobPane(Path(args[0])).main())


if __name__ == "__main__":
    sys.exit(main())
