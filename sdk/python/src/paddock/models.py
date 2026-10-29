from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime
from typing import Any, Literal

Image = Literal["claude", "codex", "opencode", "antigravity"]
InstanceState = Literal["starting", "running", "stopping"]


@dataclass(frozen=True, slots=True)
class Instance:
    name: str
    image: Image
    session_id: str
    cwd: str
    state: InstanceState
    created_at: datetime

    @classmethod
    def from_dict(cls, value: dict[str, Any]) -> Instance:
        return cls(
            name=value["name"],
            image=value["image"],
            session_id=value["sessionId"],
            cwd=value["cwd"],
            state=value["state"],
            created_at=datetime.fromisoformat(value["createdAt"].replace("Z", "+00:00")),
        )


@dataclass(frozen=True, slots=True)
class Event:
    instance: str
    payload: dict[str, Any]

    @classmethod
    def from_dict(cls, value: dict[str, Any]) -> Event:
        return cls(instance=value["instance"], payload=value["payload"])

