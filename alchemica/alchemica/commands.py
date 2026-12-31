"""The command language shared by the dashboard's command bar and `alchemica do "..."`.

Refs can be prefixed with a workspace (company) id: `acme:WEB-12`, `acme:api#42`, `task acme:api: …`.
Without a prefix, alchemica works out the company (Jira project keys, GitHub org, repo rules).
"""

from __future__ import annotations

import re
from dataclasses import dataclass

from .config import Settings
from .models import JobSpec

HELP = """\
build WEB-123                      build a Jira ticket (company + repo are worked out for you)
build acme:WEB-123                 …from a specific company's Jira
build WEB-123 in web-app           …in a specific repo
build WEB-123 on develop           …from a different base branch
build WEB-123: use the new API     …with extra instructions for the agent
build api#42 · build acme/api#42   build a GitHub issue
task api: add a /health endpoint   ad-hoc task in a repo (task acme:api: … for another company)
approve 3f2a                       push and open the PR for a job waiting on you
msg 3f2a also add a unit test      send the agent a follow-up in that job
run e2e on 3f2a                    run one of your custom steps in that job
cancel 3f2a  ·  retry 3f2a         stop or retry a job
jobs · steps · companies           list jobs, custom steps, companies
add --publish to skip the approval step, or --review to force it"""

JOB_ID = r"[0-9a-f]{3,8}"
REPO = r"[\w.-]+(?:/[\w.-]+)?"
WS = r"[a-zA-Z][\w-]*"


class CommandError(ValueError):
    pass


@dataclass
class Command:
    action: str  # build | cancel | approve | retry | message | step | jobs | steps | companies | help
    spec: JobSpec | None = None
    job: str | None = None
    text: str = ""


def _workspace(prefix: str | None, s: Settings) -> str | None:
    if not prefix:
        return None
    ws = s.find_workspace(prefix)
    if not ws:
        raise CommandError(f"Unknown company {prefix!r}. Known: {', '.join(w.id for w in s.workspaces)}")
    return ws.id


def parse(text: str, s: Settings) -> Command:
    t = " ".join(text.strip().split()) if "\n" not in text else text.strip()
    if not t:
        raise CommandError(HELP)

    auto: bool | None = None
    if re.search(r"(^|\s)--publish\b", t):
        auto, t = True, re.sub(r"(^|\s)--publish\b", " ", t).strip()
    if re.search(r"(^|\s)--review\b", t):
        auto, t = False, re.sub(r"(^|\s)--review\b", " ", t).strip()

    low = t.lower()
    if low in ("help", "?", "h"):
        return Command("help", text=HELP)
    if low in ("jobs", "ls", "list", "status"):
        return Command("jobs")
    if low in ("steps", "tasks"):
        return Command("steps")
    if low in ("companies", "workspaces", "sites"):
        return Command("companies")

    m = re.fullmatch(rf"(cancel|stop|approve|ship|publish|retry|rerun)\s+({JOB_ID})", t, re.I)
    if m:
        verb = m.group(1).lower()
        action = {"stop": "cancel", "ship": "approve", "publish": "approve", "rerun": "retry"}.get(verb, verb)
        return Command(action, job=m.group(2))

    m = re.fullmatch(rf"(?:msg|message|tell|say|reply)\s+({JOB_ID})\s*:?\s+(.+)", t, re.I | re.S)
    if m:
        return Command("message", job=m.group(1), text=m.group(2).strip())

    m = re.fullmatch(rf"(?:run|step)\s+([\w.-]+)\s+(?:on|in|for)\s+({JOB_ID})", t, re.I)
    if m:
        return Command("step", job=m.group(2), text=m.group(1))
    m = re.fullmatch(rf"step\s+({JOB_ID})\s+([\w.-]+)", t, re.I)
    if m:
        return Command("step", job=m.group(1), text=m.group(2))

    m = re.fullmatch(rf"task\s+(?:in\s+)?(?:(?P<ws>{WS}):)?(?P<repo>{REPO})\s*:\s*(?P<instr>.+)", t, re.I | re.S)
    if m:
        spec = JobSpec(source="adhoc", workspace=_workspace(m.group("ws"), s), repo=m.group("repo"),
                       instructions=m.group("instr").strip(), auto_publish=auto)
        return Command("build", spec=spec)

    m = re.fullmatch(
        rf"(?:(?:build|work\s+on|implement|do|fix|kerjain)\s+)?(?:(?P<ws>{WS}):)?(?P<ref>[\w./-]+#\d+|[A-Za-z][A-Za-z0-9_]+-\d+)"
        rf"(?:\s+in\s+(?P<repo>{REPO}))?(?:\s+(?:on|from)\s+(?P<base>[\w./-]+))?(?:\s*(?:--|:)\s*(?P<instr>.+))?",
        t,
        re.I | re.S,
    )
    if m:
        ref = m.group("ref")
        source = "github" if "#" in ref else "jira"
        if source == "jira":
            ref = ref.upper()
        spec = JobSpec(
            source=source,  # type: ignore[arg-type]
            ref=ref,
            workspace=_workspace(m.group("ws"), s),
            repo=m.group("repo"),
            base_branch=m.group("base"),
            instructions=(m.group("instr") or "").strip(),
            auto_publish=auto,
        )
        return Command("build", spec=spec)

    raise CommandError(f"Didn't understand {text.strip()!r}.\n\n{HELP}")
