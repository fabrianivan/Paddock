"""Shared data shapes."""

from __future__ import annotations

import re
from dataclasses import asdict, dataclass, field
from typing import Any, Literal

Source = Literal["jira", "github", "adhoc"]

JIRA_KEY_RE = re.compile(r"\b([A-Z][A-Z0-9_]+-\d+)\b")
GH_ISSUE_RE = re.compile(r"\b([\w.-]+/[\w.-]+)#(\d+)\b")


@dataclass
class Comment:
    author: str
    body: str
    created: str = ""


@dataclass
class WorkItem:
    """A unit of work assigned to you: a Jira ticket, a GitHub issue, or an ad-hoc task."""

    source: Source
    key: str  # "WEB-123", "code-alchemica/api#42", or "task-<id>"
    title: str
    url: str = ""
    status: str = ""
    description: str = ""
    issue_type: str = ""
    priority: str = ""
    project: str = ""
    labels: list[str] = field(default_factory=list)
    components: list[str] = field(default_factory=list)
    comments: list[Comment] = field(default_factory=list)
    repo_hint: str | None = None  # GitHub issues know their repo; Jira may carry a `repo:<name>` label
    updated: str = ""
    workspace: str = ""  # which company (workspace id) this came from

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)


@dataclass
class JobSpec:
    """What the user asked for. Stored with the job so it can be retried."""

    source: Source
    ref: str = ""  # ticket key / issue ref; empty for ad-hoc tasks
    workspace: str | None = None  # company; None = work it out from the ref / repo
    repo: str | None = None  # override the repo mapping ("owner/name", or a name within the workspace's org)
    base_branch: str | None = None
    instructions: str = ""  # extra guidance, or the whole task for ad-hoc jobs
    auto_publish: bool | None = None  # None = use config default

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "JobSpec":
        return cls(**{k: d.get(k) for k in cls.__dataclass_fields__ if k in d})


def slugify(text: str, max_len: int = 40) -> str:
    s = re.sub(r"[^a-zA-Z0-9]+", "-", text).strip("-").lower()
    return s[:max_len].rstrip("-") or "work"
