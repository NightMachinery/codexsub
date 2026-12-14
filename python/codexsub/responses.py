"""One Responses API request on the Codex backend, over plain HTTP and SSE.

`complete` runs a request on the pool: on the account `Pool.active` picks, and
on the next one when the backend says that one is over its usage limit before
any output (that account is remembered as spent until its reset), or when its
login has lapsed. The backend only streams, so every request does.

`Accumulator` turns the event stream into a `Result`; it is pure, and the
shared fixtures in testdata/sse/ pin its behaviour for both languages.
"""

from dataclasses import dataclass, replace
import json
import logging
from typing import Any, Dict, Iterable, Iterator, List, Optional, Union

import httpx

from codexsub import auth
from codexsub.catalog import Aliases
from codexsub.limits import UsageLimit, parse_usage_limit, stream_error_message
from codexsub.pool import Pool
from codexsub.store import AuthError

_log = logging.getLogger(__name__)

#: The Luna Reserve routing slug. It bills to a meter of its own, so a usage
#: limit there says nothing about the account's regular allowance.
RESERVE_SLUG = "gpt-reserve"


@dataclass
class Usage:
    input_tokens: int = 0
    cached_tokens: int = 0
    output_tokens: int = 0
    reasoning_tokens: int = 0


@dataclass
class Result:
    text: str = ""
    #: `completed`, `failed`, `incomplete`, or "" when the stream never said.
    status: str = ""
    #: The slug the backend reports having run.
    model: str = ""
    usage: Optional[Usage] = None
    #: How many hosted web searches the model ran.
    web_searches: int = 0
    #: The pool account that answered.
    account_id: str = ""


class CodexError(RuntimeError):
    def __init__(self, message: str, *, result: Optional[Result] = None,
                 usage_limit: Optional[UsageLimit] = None, status_code: Optional[int] = None,
                 lapsed: bool = False):
        super().__init__(message)
        self.result = result or Result()
        self.usage_limit = usage_limit
        self.status_code = status_code
        #: The account's login no longer works (HTTP 401, or a failed refresh).
        self.lapsed = lapsed


def json_schema_format(name: str, schema: dict, *, strict: bool = True) -> dict:
    """The `text.format` asking for output that matches SCHEMA."""
    return {"type": "json_schema", "name": name, "schema": schema, "strict": strict}


def request_body(
    *,
    model: str,
    instructions: str,
    input: Union[str, List[dict]],
    effort: Optional[str] = None,
    tools: Optional[List[dict]] = None,
    text_format: Optional[dict] = None,
    prompt_cache_key: Optional[str] = None,
) -> dict:
    """The JSON body of a request. MODEL is a slug (resolve aliases first)."""
    if isinstance(input, str):
        input = [{"role": "user", "content": input}]
    body: Dict[str, Any] = {
        "model": model,
        "instructions": instructions,
        "input": input,
        "store": False,
        "stream": True,
    }
    if effort:
        body["reasoning"] = {"effort": effort}
    if tools:
        body["tools"] = tools
    if text_format:
        body["text"] = {"format": text_format}
    if prompt_cache_key:
        body["prompt_cache_key"] = prompt_cache_key
    return body


def parse_sse(lines: Iterable[str]) -> Iterator[dict]:
    """The JSON events of a server-sent event stream, given its lines."""
    data: List[str] = []
    for line in lines:
        line = line.rstrip("\r\n")
        if not line:
            if data:
                payload = "\n".join(data)
                data = []
                if payload != "[DONE]":
                    yield json.loads(payload)
            continue
        if line.startswith("data:"):
            data.append(line[5:].lstrip(" ") if line[5:6] == " " else line[5:])
    if data:
        payload = "\n".join(data)
        if payload != "[DONE]":
            yield json.loads(payload)


def _usage(response: dict) -> Optional[Usage]:
    usage = response.get("usage")
    if not isinstance(usage, dict):
        return None

    def number(value):
        return value if isinstance(value, int) and not isinstance(value, bool) else 0

    return Usage(
        input_tokens=number(usage.get("input_tokens")),
        cached_tokens=number((usage.get("input_tokens_details") or {}).get("cached_tokens")),
        output_tokens=number(usage.get("output_tokens")),
        reasoning_tokens=number((usage.get("output_tokens_details") or {}).get("reasoning_tokens")),
    )


class Accumulator:
    """Folds stream events into a `Result`; `finish` raises on a bad ending."""

    def __init__(self):
        self.result = Result()
        self._parts: Dict[tuple, str] = {}
        self._searches: set = set()
        self.completed = False
        self.error: Optional[CodexError] = None

    def _key(self, item_id, output_index, content_index):
        return (item_id if item_id is not None else output_index, content_index or 0)

    def _add(self, key, text, *, delta=False):
        if not isinstance(text, str) or not text:
            return
        if delta:
            self._parts[key] = self._parts.get(key, "") + text
        elif key not in self._parts:
            self._parts[key] = text
        self.result.text = "".join(self._parts.values())

    def _item(self, item, output_index):
        if not isinstance(item, dict):
            return
        kind = item.get("type")
        if kind == "web_search_call":
            self._searches.add(item.get("id") or f"#{output_index}")
            self.result.web_searches = len(self._searches)
        elif kind == "message":
            for index, part in enumerate(item.get("content") or []):
                if isinstance(part, dict) and part.get("type") in ("output_text", "refusal"):
                    self._add(self._key(item.get("id"), output_index, index),
                              part.get("text") or part.get("refusal"))

    def feed(self, event: dict) -> None:
        kind = event.get("type")
        if kind in ("response.output_text.delta", "response.refusal.delta"):
            self._add(self._key(event.get("item_id"), event.get("output_index"),
                                event.get("content_index")), event.get("delta"), delta=True)
        elif kind in ("response.output_text.done", "response.refusal.done"):
            self._add(self._key(event.get("item_id"), event.get("output_index"),
                                event.get("content_index")),
                      event.get("text") or event.get("refusal"))
        elif kind == "response.output_item.done":
            self._item(event.get("item"), event.get("output_index"))
        elif kind in ("response.completed", "response.failed", "response.incomplete"):
            response = event.get("response") or {}
            self.result.status = response.get("status") or kind.split(".", 1)[1]
            self.result.model = response.get("model") or self.result.model
            self.result.usage = _usage(response)
            for index, item in enumerate(response.get("output") or []):
                if isinstance(item, dict) and item.get("status") in (None, "completed"):
                    self._item(item, index)
            if kind == "response.completed" and self.result.status == "completed":
                self.completed = True
            else:
                error = response.get("error") or {}
                detail = (response.get("incomplete_details") or {}).get("reason")
                self.error = CodexError(
                    f"Codex response ended with {self.result.status}"
                    + (f": {error.get('message') or error.get('code')}" if error else "")
                    + (f" ({detail})" if detail else "") + ".",
                    result=self.result,
                    usage_limit=parse_usage_limit(error) if error else None,
                )
        elif kind == "error":
            self.error = CodexError(stream_error_message(event), result=self.result,
                                    usage_limit=parse_usage_limit(event))

    def finish(self) -> Result:
        if self.error is not None:
            raise self.error
        if not self.completed:
            raise CodexError("Codex stream ended before the response completed.", result=self.result)
        if not self.result.text.strip():
            raise CodexError("Codex returned an empty result.", result=self.result)
        return self.result


async def stream_once(token: str, account_id: str, body: dict, *,
                      timeout: float = 600.0, base_url: str = auth.BACKEND_URL) -> Result:
    """One request with one account's credentials."""
    accumulator = Accumulator()
    headers = {
        "Authorization": f"Bearer {token}",
        "ChatGPT-Account-ID": account_id,
        "Accept": "text/event-stream",
    }
    try:
        async with httpx.AsyncClient(timeout=httpx.Timeout(timeout, connect=20.0)) as client:
            async with client.stream("POST", f"{base_url}/responses", json=body,
                                     headers=headers) as response:
                if response.status_code != 200:
                    raw = (await response.aread()).decode("utf-8", "replace")[:8192]
                    raise CodexError(
                        f"Codex backend answered HTTP {response.status_code}: {raw[:300]}",
                        status_code=response.status_code,
                        usage_limit=parse_usage_limit(raw),
                        lapsed=response.status_code == 401,
                    )
                lines = []
                async for line in response.aiter_lines():
                    lines.append(line)
                    if not line:
                        for event in parse_sse(lines):
                            accumulator.feed(event)
                        lines = []
                for event in parse_sse(lines):
                    accumulator.feed(event)
    except httpx.HTTPError as exc:
        raise CodexError(f"Could not reach the Codex backend ({type(exc).__name__}).",
                         result=accumulator.result) from exc
    result = accumulator.finish()
    result.account_id = account_id
    return result


async def complete(
    pool: Pool,
    *,
    model: str,
    instructions: str,
    input: Union[str, List[dict]],
    aliases: Optional[Aliases] = None,
    effort: Optional[str] = None,
    tools: Optional[List[dict]] = None,
    text_format: Optional[dict] = None,
    prompt_cache_key: Optional[str] = None,
    timeout: float = 600.0,
) -> Result:
    """One request on the pool, rotating past spent or lapsed accounts.

    MODEL may be an alias of ALIASES or a slug. Raises `CodexError`; when every
    account is spent, its `usage_limit.resets_at` is the earliest reset.
    """
    slug = aliases.slug_for(model) if aliases is not None else model
    body = request_body(model=slug, instructions=instructions, input=input, effort=effort,
                        tools=tools, text_format=text_format, prompt_cache_key=prompt_cache_key)
    rotate = slug != RESERVE_SLUG
    tried: List[str] = []
    last: Optional[CodexError] = None
    while True:
        account = await pool.active(exclude=tried)
        if account is None:
            break
        try:
            token, chatgpt_account = pool.credentials(account.account_id)
            return await stream_once(token, chatgpt_account, body, timeout=timeout)
        except AuthError as exc:
            _log.warning("%s; trying the next account.", exc)
            last = CodexError(str(exc), lapsed=True)
        except CodexError as exc:
            if exc.result.text:
                raise
            if exc.lapsed:
                _log.warning("The login of %s has lapsed; trying the next account.", account.label)
            elif rotate and exc.usage_limit is not None:
                await pool.mark_spent(account.account_id, exc.usage_limit.resets_at)
                _log.warning("%s is over its usage limit; trying the next account.", account.label)
            else:
                raise
            last = exc
        tried.append(account.account_id)
    if last is None:
        if not pool.accounts():
            raise CodexError(pool.no_account)
        last = CodexError("Every Codex account is over its usage limit.", usage_limit=UsageLimit())
    reset = await pool.earliest_reset()
    if reset is not None and last.usage_limit is not None:
        last.usage_limit = replace(last.usage_limit, resets_at=reset)
    raise last


__all__ = ["Accumulator", "CodexError", "Result", "Usage", "complete", "json_schema_format",
           "parse_sse", "request_body", "stream_once"]
