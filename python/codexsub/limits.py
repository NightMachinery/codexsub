"""Reading the Codex backend's "usage limit reached" rejections.

A spent plan answers with `usage_limit_reached`: as `error.type` in an HTTP
error body, or as `code` in a streamed `error` event. It may carry `resets_at`
(epoch seconds, sometimes milliseconds) and `resets_in_seconds`. An ordinary
rate limit is not a usage limit. Shared cases: testdata/usage_limit.json.
"""

import ast
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
import json
import re
from typing import Optional

USAGE_LIMIT_TYPE = "usage_limit_reached"
#: No plan window runs longer; a later deadline is nonsense and discarded.
MAX_WINDOW_SECONDS = 45 * 24 * 3600
#: Bounds how much of an exception string is handed to `ast.literal_eval`.
ERROR_STRING_MAX_CHARS = 8192
_ERROR_STRING_RE = re.compile(r"^Error code: \d+ - ")
_FIELDS = ("type", "code", "message", "plan_type", "resets_at", "resets_in_seconds")


@dataclass(frozen=True)
class UsageLimit:
    message: Optional[str] = None
    plan_type: Optional[str] = None
    #: Timezone-aware UTC; None when the payload carried no usable deadline.
    resets_at: Optional[datetime] = None


def _field(value, name, default=None):
    return value.get(name, default) if isinstance(value, dict) else getattr(value, name, default)


def positive_number(value) -> Optional[float]:
    """A finite, strictly positive number, rejecting `bool` and non-numerics."""
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return None
    number = float(value)
    if number != number or number in (float("inf"), float("-inf")) or number <= 0:
        return None
    return number


def epoch_seconds(value) -> Optional[float]:
    seconds = positive_number(value)
    if seconds is None:
        return None
    #: Some backends report milliseconds; no second-scale timestamp reaches 1e11.
    return seconds / 1000 if seconds > 1e11 else seconds


def _plausible(value: datetime, now: datetime) -> bool:
    return now < value <= now + timedelta(seconds=MAX_WINDOW_SECONDS)


def _deadline(fields: dict, now: datetime) -> Optional[datetime]:
    """`resets_at` wins over `resets_in_seconds`; each is range-checked alone."""
    absolute = epoch_seconds(fields.get("resets_at"))
    if absolute is not None:
        try:
            candidate = datetime.fromtimestamp(absolute, tz=timezone.utc)
        except (OverflowError, OSError, ValueError):
            candidate = None
        if candidate is not None and _plausible(candidate, now):
            return candidate
    relative = positive_number(fields.get("resets_in_seconds"))
    if relative is not None:
        try:
            candidate = now + timedelta(seconds=relative)
        except OverflowError:
            return None
        if _plausible(candidate, now):
            return candidate
    return None


def _literal_body(text: str) -> Optional[dict]:
    """The mapping inside the openai SDK's `Error code: N - {...}` message.

    The SDK interpolates the decoded body with `repr`, so it is a Python literal
    (`'` quotes, `None`), not JSON. A plain JSON body parses the same way.
    """
    if len(text) > ERROR_STRING_MAX_CHARS:
        return None
    stripped = _ERROR_STRING_RE.sub("", text.strip(), count=1)
    try:
        value = json.loads(stripped)
    except (ValueError, RecursionError):
        try:
            value = ast.literal_eval(stripped)
        except (ValueError, SyntaxError, TypeError, MemoryError, RecursionError):
            return None
    return value if isinstance(value, dict) else None


def _mapping(payload) -> Optional[dict]:
    body = getattr(payload, "body", None)
    if body is None:
        if isinstance(payload, (dict, str)):
            body = payload
        elif isinstance(payload, BaseException):
            body = str(payload)
        else:
            body = {name: _field(payload, name) for name in _FIELDS
                    if _field(payload, name) is not None}
    if isinstance(body, str):
        body = _literal_body(body)
    if not isinstance(body, dict):
        return None
    #: An SDK `.body` arrives unwrapped; raw bodies wrap it in `error` or `detail`.
    for key in ("error", "detail"):
        nested = body.get(key)
        if isinstance(nested, dict):
            return nested
    return body


def parse_usage_limit(payload, *, now: Optional[datetime] = None) -> Optional[UsageLimit]:
    """The usage limit PAYLOAD reports, or None. Never raises.

    PAYLOAD may be a mapping (an error body or stream event), a string (a raw
    body, or the openai SDK's `Error code: 429 - {...}` message), an exception,
    or an object with a decoded `.body` or with the fields as attributes.
    """
    try:
        fields = _mapping(payload)
    except Exception:
        return None
    if not isinstance(fields, dict):
        return None
    if USAGE_LIMIT_TYPE not in (fields.get("type"), fields.get("code")):
        return None
    now = now or datetime.now(timezone.utc)
    message = fields.get("message")
    plan_type = fields.get("plan_type")
    return UsageLimit(
        message=message if isinstance(message, str) else None,
        plan_type=plan_type if isinstance(plan_type, str) else None,
        resets_at=_deadline(fields, now),
    )


def stream_error_message(event) -> str:
    """A streamed `error` event as text, keeping the backend's code and message."""
    detail = " ".join(str(part) for part in (_field(event, "code"), _field(event, "message")) if part)
    base = "Codex backend reported a streaming error."
    return f"{base} {detail}" if detail else base
