"""An account's rate-limit meters (`GET /backend-api/wham/usage`).

Shared cases: testdata/usage.json.
"""

from dataclasses import dataclass
from datetime import datetime, timezone
from typing import Optional, Tuple

import httpx

from codexsub.limits import epoch_seconds

USAGE_URL = "https://chatgpt.com/backend-api/wham/usage"
#: Opting in makes the Luna Reserve meter appear in the reply.
RESERVE_HEADER = "x-openai-codex-luna-reserve"
RESERVE_LIMIT_NAME = "gpt-reserve"


@dataclass(frozen=True)
class Meter:
    name: str
    allowed: bool
    used_percent: Optional[float] = None
    resets_at: Optional[datetime] = None
    window_seconds: Optional[int] = None


@dataclass(frozen=True)
class Usage:
    plan_type: Optional[str] = None
    primary: Optional[Meter] = None
    additional: Tuple[Meter, ...] = ()

    def reserve(self) -> Optional[Meter]:
        for meter in self.additional:
            if meter.name.lower() == RESERVE_LIMIT_NAME:
                return meter
        return None


def _datetime(value) -> Optional[datetime]:
    seconds = epoch_seconds(value)
    if seconds is None:
        return None
    try:
        return datetime.fromtimestamp(seconds, tz=timezone.utc)
    except (OverflowError, OSError, ValueError):
        return None


def _meter(name: str, rate_limit) -> Optional[Meter]:
    if not isinstance(rate_limit, dict):
        return None
    window = rate_limit.get("primary_window")
    window = window if isinstance(window, dict) else {}
    used = window.get("used_percent")
    seconds = window.get("limit_window_seconds")
    return Meter(
        name=name,
        allowed=bool(rate_limit.get("allowed")),
        used_percent=float(used) if isinstance(used, (int, float)) and not isinstance(used, bool) else None,
        resets_at=_datetime(window.get("reset_at")),
        window_seconds=seconds if isinstance(seconds, int) and not isinstance(seconds, bool) else None,
    )


def usage_from_payload(payload) -> Optional[Usage]:
    if not isinstance(payload, dict):
        return None
    plan_type = payload.get("plan_type")
    additional = []
    for entry in payload.get("additional_rate_limits") or []:
        if not isinstance(entry, dict):
            continue
        name = entry.get("limit_name")
        meter = _meter(name, entry.get("rate_limit"))
        if isinstance(name, str) and meter is not None:
            additional.append(meter)
    return Usage(
        plan_type=plan_type if isinstance(plan_type, str) else None,
        primary=_meter("primary", payload.get("rate_limit")),
        additional=tuple(additional),
    )


async def fetch_usage(token: str, account_id: str, *, timeout: float = 20.0) -> Optional[Usage]:
    """The meters of one account, or None when the lookup fails. Never raises."""
    try:
        async with httpx.AsyncClient(timeout=timeout) as client:
            response = await client.get(USAGE_URL, headers={
                "Authorization": f"Bearer {token}",
                "ChatGPT-Account-ID": account_id,
                RESERVE_HEADER: "1",
            })
        if response.status_code != 200:
            return None
        return usage_from_payload(response.json())
    except Exception:
        return None
