#!/usr/bin/env python3
"""A stand-in for an agent CLI, used by the test suite and for trying paddock out.

It behaves like the real ones from the terminal's point of view: it shows a
prompt, "thinks" with a status line, sometimes stops to ask for permission,
and returns to its prompt. Nothing here calls a model.

Commands typed at its prompt:
  work <seconds> [text]   think for that long, then print "Result: <text>"
  ask [text]              ask for permission, wait for 1/y or 2/n, then finish
  long <n>                print n numbered lines (to test scrollback and wrapping)
  quit                    leave
Anything else is treated as `work 1 <the text>`.

Modes:
  --report none   say nothing about state; paddock has to read the screen (default)
  --report osc    report state with the OSC 7501 escape sequence, and keep the
                  screen free of the phrases the screen rules look for
  --report hook   report state by running `agent-ctl status set ...`
"""
import argparse
import subprocess
import sys
import time


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--report", choices=["none", "osc", "hook"], default="none")
    parser.add_argument("--agent-ctl", default="agent-ctl")
    args = parser.parse_args()
    quiet = args.report != "none"

    def report(state: str, message: str = "") -> None:
        if args.report == "osc":
            fields = f"\033]7501;{state};agent=fake"
            if message:
                fields += ";message=" + message.replace(";", "%3B")
            sys.stdout.write(fields + "\007")
            sys.stdout.flush()
        elif args.report == "hook":
            cmd = [args.agent_ctl, "status", "set", state, "--agent", "fake"]
            if message:
                cmd += ["--message", message]
            subprocess.run(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)

    def say(text: str = "") -> None:
        sys.stdout.write(text + "\n")
        sys.stdout.flush()

    def think(seconds: float) -> None:
        report("working")
        end = time.time() + seconds
        tick = 0
        while time.time() < end:
            tick += 1
            status = f"* Working {tick}" if quiet else f"* Thinking... ({tick}s, esc to interrupt)"
            sys.stdout.write("\r\033[K" + status)
            sys.stdout.flush()
            time.sleep(0.2)
        sys.stdout.write("\r\033[K")
        sys.stdout.flush()

    say("fake agent ready")
    report("idle")
    while True:
        sys.stdout.write("fake> ")
        sys.stdout.flush()
        line = sys.stdin.readline()
        if not line:
            break
        line = line.strip()
        if not line:
            continue
        word, _, rest = line.partition(" ")
        if word == "quit":
            break
        if word == "ask":
            think(0.6)
            what = rest or "run the tests"
            if quiet:
                say(f"Permission needed: {what}")
            else:
                say(f"Do you want to proceed? ({what})")
                say("❯ 1. Yes")
                say("  2. No")
            report("blocked", what)
            answer = sys.stdin.readline().strip().lower()
            if answer in ("1", "y", "yes"):
                think(0.6)
                say(f"Result: approved, did {what}")
            else:
                say("Result: declined")
            report("done")
            continue
        if word == "long":
            count = int(rest or "50")
            report("working")
            for i in range(1, count + 1):
                say(f"line {i} " + "x" * 30)
            report("done")
            continue
        seconds = 1.0
        text = line
        if word == "work":
            first, _, tail = rest.partition(" ")
            try:
                seconds = float(first)
                text = tail or "task"
            except ValueError:
                text = rest
        think(seconds)
        say(f"Result: {text}")
        report("done")


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        pass
