"""The backend's model catalog and the `gpt-<family>-latest` aliases.

The catalog (`GET <backend>/models`) has no "latest" pointer: every entry is a
pinned slug such as `gpt-6.1-sol`. So each family gets a stable alias that
`Aliases.refresh` points at the highest version of that family the catalog
lists (`visibility: list`) as served by the API (`supported_in_api`). Versions
compare as numbers, so 6.10 is above 6.9. Shared cases: testdata/aliases.json.
"""

import asyncio
from dataclasses import dataclass
import json
import logging
from pathlib import Path
import re
from typing import Any, Awaitable, Callable, Dict, List, Optional, Tuple

import httpx

from codexsub import auth, store

_log = logging.getLogger(__name__)

#: Levels the Responses API takes, in order. `ultra`, which the Codex CLI
#: lists, is an app mode the API rejects; `minimal` is not offered.
REASONING_LEVELS = ("none", "low", "medium", "high", "xhigh", "max")
NO_NONE_LEVELS = REASONING_LEVELS[1:]
#: The catalog's models can depend on the client version sent.
CLIENT_VERSION = "1.0.0"
REFRESH_SECONDS = 3600

_SLUG_RE = re.compile(r"^gpt-(?P<version>\d+(?:\.\d+)*)-(?P<name>[a-z]+)$")


@dataclass(frozen=True)
class Family:
    name: str
    #: The slug used until the catalog has been read.
    pinned_slug: str
    #: The pinned slug's levels. The catalog never lists `none`, so a family
    #: offers it only when it is here (probed live).
    pinned_levels: Tuple[str, ...]

    @property
    def alias(self) -> str:
        return f"gpt-{self.name}-latest"


#: As of 2026-10-01 (probed: Sol and Astra reject `none`, Luna takes it).
FAMILIES = (
    Family("sol", "gpt-6.1-sol", NO_NONE_LEVELS),
    Family("astra", "gpt-6-astra", NO_NONE_LEVELS),
    Family("luna", "gpt-6-luna", REASONING_LEVELS),
)


@dataclass(frozen=True)
class Resolution:
    """The model an alias points at."""

    slug: str
    reasoning_levels: Tuple[str, ...]
    #: The catalog's `input_modalities`; empty when unknown.
    input_modalities: Tuple[str, ...] = ()

    @property
    def display_name(self) -> str:
        """`GPT-6.1 Sol` for `gpt-6.1-sol`."""
        match = _SLUG_RE.match(self.slug)
        if match is None:
            return self.slug
        return f"GPT-{match['version']} {match['name'].title()}"


@dataclass(frozen=True)
class AliasChange:
    alias_id: str
    old: Resolution
    #: None when the catalog no longer offers any model of the family.
    new: Optional[Resolution]

    def message(self) -> str:
        if self.new is None:
            return (
                f"Codex alias `{self.alias_id}`: the catalog no longer offers any "
                f"model of its family, so it stays on `{self.old.slug}`."
            )
        text = f"Codex alias `{self.alias_id}`"
        if self.new.slug != self.old.slug:
            text += (
                f" now points at `{self.new.slug}` ({self.new.display_name}), "
                f"was `{self.old.slug}`."
            )
        else:
            text += f" still points at `{self.new.slug}`."
        if self.new.reasoning_levels != self.old.reasoning_levels:
            text += (
                f" Reasoning levels: {', '.join(self.new.reasoning_levels)}"
                f" (were {', '.join(self.old.reasoning_levels)})."
            )
        if self.new.input_modalities != self.old.input_modalities:
            text += f" Input: {', '.join(self.new.input_modalities) or 'unknown'}"
            if self.old.input_modalities:
                text += f" (was {', '.join(self.old.input_modalities)})"
            text += "."
        return text


def version(slug: str) -> Tuple[int, ...]:
    return tuple(int(part) for part in _SLUG_RE.match(slug)["version"].split("."))


def slug_family(slug: Optional[str]) -> Optional[str]:
    match = _SLUG_RE.match(slug or "")
    return match["name"] if match else None


def latest_entry(models: List[dict], family: Family) -> Optional[dict]:
    """The listed, API-served catalog entry of FAMILY with the highest version."""
    candidates = []
    for entry in models:
        match = _SLUG_RE.match(entry.get("slug") or "")
        if match is None or match["name"] != family.name:
            continue
        if not entry.get("supported_in_api") or entry.get("visibility") != "list":
            continue
        candidates.append(entry)
    return max(
        candidates,
        key=lambda entry: (version(entry["slug"]), -(entry.get("priority") or 0)),
        default=None,
    )


def _entry_levels(entry: dict, family: Family) -> Tuple[str, ...]:
    listed = set()
    for level in entry.get("supported_reasoning_levels") or ():
        listed.add(level.get("effort") if isinstance(level, dict) else level)
    levels = tuple(level for level in REASONING_LEVELS if level in listed)
    if not levels:
        return family.pinned_levels
    if "none" in family.pinned_levels and "none" not in levels:
        levels = ("none",) + levels
    return levels


def _entry_modalities(entry: dict) -> Tuple[str, ...]:
    modalities = entry.get("input_modalities")
    if not isinstance(modalities, list):
        return ()
    return tuple(item for item in modalities if isinstance(item, str))


def resolve_entry(entry: dict, family: Family) -> Resolution:
    return Resolution(entry["slug"], _entry_levels(entry, family), _entry_modalities(entry))


def pinned(family: Family) -> Resolution:
    return Resolution(family.pinned_slug, family.pinned_levels)


class FileState:
    """Alias state in a store file (default `<pool root>/aliases.json`)."""

    def __init__(self, path: Path):
        self.path = path

    async def load(self) -> Optional[str]:
        data = store.read(self.path)
        return json.dumps(data) if data is not None else None

    async def save(self, raw: str) -> None:
        with store.locked(self.path):
            store.write(self.path, json.loads(raw))


class Aliases:
    """Where each family's alias points, kept in STATE across restarts.

    STATE has `async load() -> Optional[str]` and `async save(str)`; the text is
    the JSON of docs/store-format.md. PREFIX is prepended to alias ids, so an
    app can name them `openai-codex/gpt-sol-latest`.
    """

    def __init__(self, state=None, *, prefix: str = "", families=FAMILIES):
        self.state = state
        self.prefix = prefix
        self.families = tuple(families)
        self._by_id = {prefix + f.alias: f for f in self.families}
        self._resolved: Dict[str, Resolution] = {}
        self._missing: set = set()

    def ids(self) -> List[str]:
        return list(self._by_id)

    def family_for(self, model: Optional[str]) -> Optional[Family]:
        return self._by_id.get(model)

    def resolution_for(self, model: Optional[str]) -> Optional[Resolution]:
        """What alias MODEL points at now; None when MODEL is not an alias."""
        family = self.family_for(model)
        if family is None:
            return None
        return self._resolved.get(model) or pinned(family)

    def slug_for(self, model: str) -> str:
        """The slug to send for MODEL: an alias's target, else MODEL itself."""
        resolution = self.resolution_for(model)
        return resolution.slug if resolution else model

    def resolved_items(self):
        return list(self._resolved.items())

    def forget(self) -> None:
        """What a freshly started process knows."""
        self._resolved.clear()
        self._missing.clear()

    async def load(self) -> None:
        if self.state is None:
            return
        raw = await self.state.load()
        if not raw:
            return
        try:
            state = json.loads(raw)
            resolved = {
                alias_id: Resolution(
                    item["slug"], tuple(item["levels"]), tuple(item.get("modalities") or ())
                )
                for alias_id, item in state.get("aliases", {}).items()
                if alias_id in self._by_id
            }
            missing = set(state.get("missing", ()))
        except (ValueError, KeyError, TypeError, AttributeError):
            _log.warning("Ignoring unreadable Codex alias state", exc_info=True)
            return
        self._resolved = resolved
        self._missing = missing & set(self._by_id)

    async def _save(self) -> None:
        if self.state is None:
            return
        await self.state.save(json.dumps({
            "aliases": {
                alias_id: {
                    "slug": res.slug,
                    "levels": list(res.reasoning_levels),
                    "modalities": list(res.input_modalities),
                }
                for alias_id, res in sorted(self._resolved.items())
            },
            "missing": sorted(self._missing),
        }))

    async def apply(self, models: List[dict]) -> List[AliasChange]:
        """Points each alias at its family's newest model in MODELS."""
        await self.load()
        missing_before = set(self._missing)
        changes = []
        for family in self.families:
            alias_id = self.prefix + family.alias
            old = self.resolution_for(alias_id)
            entry = latest_entry(models, family)
            if entry is None:
                if alias_id not in self._missing:
                    self._missing.add(alias_id)
                    changes.append(AliasChange(alias_id, old=old, new=None))
                continue
            self._missing.discard(alias_id)
            new = resolve_entry(entry, family)
            if new != old:
                self._resolved[alias_id] = new
                changes.append(AliasChange(alias_id, old=old, new=new))
        if changes or self._missing != missing_before:
            await self._save()
        return changes

    async def refresh(
        self,
        fetch_catalog: Callable[[], Awaitable[List[dict]]],
        *,
        notify: Optional[Callable[[str], Awaitable[Any]]] = None,
    ) -> List[AliasChange]:
        """Reads the catalog and applies it; NOTIFY gets one message per change.

        Starts from the saved state, so a change another process already
        announced is not announced again.
        """
        changes = await self.apply(await fetch_catalog())
        for change in changes:
            _log.warning(change.message())
            if notify is None:
                continue
            try:
                await notify(change.message())
            except Exception:
                _log.warning("Could not announce a Codex alias change", exc_info=True)
        return changes

    async def refresh_forever(
        self,
        fetch_catalog: Callable[[], Awaitable[List[dict]]],
        *,
        interval_seconds: float = REFRESH_SECONDS,
        notify: Optional[Callable[[str], Awaitable[Any]]] = None,
        on_change: Optional[Callable[[], Any]] = None,
    ) -> None:
        while True:
            try:
                if await self.refresh(fetch_catalog, notify=notify) and on_change is not None:
                    on_change()
            except asyncio.CancelledError:
                raise
            except Exception:
                _log.warning("Could not refresh the Codex aliases", exc_info=True)
            await asyncio.sleep(interval_seconds)


async def fetch_catalog(token: str, account_id: str, *, timeout: float = 30.0,
                        base_url: str = auth.BACKEND_URL) -> List[dict]:
    """The backend's catalog: a list of model entries."""
    async with httpx.AsyncClient(timeout=timeout) as client:
        response = await client.get(
            f"{base_url}/models",
            params={"client_version": CLIENT_VERSION},
            headers={"Authorization": f"Bearer {token}", "ChatGPT-Account-ID": account_id},
        )
        response.raise_for_status()
    return response.json().get("models") or []
