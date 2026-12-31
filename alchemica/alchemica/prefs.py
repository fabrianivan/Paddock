"""What each person chooses: which events they hear about in Slack, and whether alchemica may
start jobs for them automatically when a ticket matches their company's rule.

Stored on the user row (`users.preferences`). Unknown keys are dropped and missing ones take the
defaults below, so older rows keep working as options are added.
"""

from __future__ import annotations

from typing import Any

# event -> what the person sees in Settings
NOTIFY_EVENTS: dict[str, str] = {
    "awaiting_approval": "A job of yours is ready for your review",
    "done": "A job of yours finished (pull request opened or updated)",
    "failed": "A job of yours failed or was stopped",
    "auto_started": "alchemica started a job for you automatically",
    "budget": "Your work was refused because a monthly budget is used up",
}

DEFAULTS: dict[str, Any] = {
    "notify": {event: True for event in NOTIFY_EVENTS},
    "auto_start": False,  # opt in: automatic jobs spend money in your name
}


def effective(stored: dict[str, Any] | None) -> dict[str, Any]:
    """The stored choices on top of the defaults."""
    stored = stored or {}
    notify = dict(DEFAULTS["notify"])
    for event, on in (stored.get("notify") or {}).items():
        if event in NOTIFY_EVENTS and isinstance(on, bool):
            notify[event] = on
    auto = stored.get("auto_start")
    return {"notify": notify, "auto_start": auto if isinstance(auto, bool) else DEFAULTS["auto_start"]}


def merge(stored: dict[str, Any] | None, update: dict[str, Any]) -> dict[str, Any]:
    """Apply a change from the Settings page. Raises ValueError for anything unknown."""
    result = effective(stored)
    for key, value in update.items():
        if key == "auto_start":
            if not isinstance(value, bool):
                raise ValueError("auto_start must be true or false")
            result["auto_start"] = value
        elif key == "notify":
            if not isinstance(value, dict):
                raise ValueError("notify must be an object")
            for event, on in value.items():
                if event not in NOTIFY_EVENTS or not isinstance(on, bool):
                    raise ValueError(f"Unknown notification setting {event!r}")
                result["notify"][event] = on
        else:
            raise ValueError(f"Unknown preference {key!r}")
    return result
