"""The shared fixtures in ../../testdata; the Go tests read the same files."""

import asyncio
import copy
from datetime import datetime, timezone
import json
from pathlib import Path

import pytest

from codexsub import catalog, limits, responses, usage

TESTDATA = Path(__file__).resolve().parents[2] / "testdata"


def load(name):
    return json.loads((TESTDATA / name).read_text())


def epoch(value):
    return value.timestamp() if value is not None else None


# --- Aliases ---

ALIAS_CASES = load("aliases.json")["cases"]


@pytest.mark.parametrize("case", ALIAS_CASES, ids=[c["name"] for c in ALIAS_CASES])
def test_alias_resolution(case):
    models = copy.deepcopy(load("catalog-2026-10-01.json")["models"])
    models = [m for m in models if m["slug"] not in case["remove"]] + case["add"]
    aliases = catalog.Aliases()
    changes = asyncio.run(aliases.apply(models))
    if "changes" in case:
        #: From a fresh state with no saved resolution, the pinned slugs equal
        #: today's catalog, so only modalities or levels could differ.
        assert len(changes) <= case["changes"]
    for alias_id, want in case["expect"].items():
        got = aliases.resolution_for(alias_id)
        assert got.slug == want["slug"]
        assert list(got.reasoning_levels) == want["levels"]
        if "modalities" in want:
            assert list(got.input_modalities) == want["modalities"]
        if want.get("missing"):
            assert any(c.alias_id == alias_id and c.new is None for c in changes)


def test_a_change_is_announced_once_across_processes(tmp_path):
    models = load("catalog-2026-10-01.json")["models"] + [
        {"slug": "gpt-6.2-sol", "priority": 1, "visibility": "list",
         "supported_in_api": True, "supported_reasoning_levels": [{"effort": "high"}]}
    ]
    state = catalog.FileState(tmp_path / "aliases.json")
    notices = []

    async def fetch():
        return copy.deepcopy(models)

    async def notify(text):
        notices.append(text)

    first = catalog.Aliases(state)
    asyncio.run(first.refresh(fetch, notify=notify))
    second = catalog.Aliases(state)  # another process, same store
    asyncio.run(second.refresh(fetch, notify=notify))
    assert len(notices) == 1
    assert "`gpt-6.2-sol` (GPT-6.2 Sol), was `gpt-6.1-sol`" in notices[0]
    assert second.slug_for("gpt-sol-latest") == "gpt-6.2-sol"
    assert second.slug_for("gpt-reserve") == "gpt-reserve"


def test_prefixed_alias_ids():
    aliases = catalog.Aliases(prefix="openai-codex/")
    assert aliases.slug_for("openai-codex/gpt-luna-latest") == "gpt-6-luna"
    assert aliases.resolution_for("gpt-luna-latest") is None


# --- Usage limits ---

LIMITS = load("usage_limit.json")
NOW = datetime.fromtimestamp(LIMITS["now"], tz=timezone.utc)


@pytest.mark.parametrize("case", LIMITS["cases"], ids=[c["name"] for c in LIMITS["cases"]])
def test_usage_limit(case):
    got = limits.parse_usage_limit(case["payload"], now=NOW)
    want = case["expect"]
    if want is None:
        assert got is None
        return
    assert got is not None
    assert got.message == want["message"]
    assert got.plan_type == want["plan_type"]
    assert epoch(got.resets_at) == want["resets_at"]


# --- Usage meters ---


def test_usage_meters():
    data = load("usage.json")
    got = usage.usage_from_payload(data["payload"])
    want = data["expect"]
    assert got.plan_type == want["plan_type"]

    def check(meter, expected):
        assert meter.name == expected["name"]
        assert meter.allowed == expected["allowed"]
        assert meter.used_percent == expected["used_percent"]
        assert epoch(meter.resets_at) == expected["resets_at"]
        assert meter.window_seconds == expected["window_seconds"]

    check(got.primary, want["primary"])
    assert len(got.additional) == len(want["additional"])
    for meter, expected in zip(got.additional, want["additional"]):
        check(meter, expected)
    assert got.reserve().name == "gpt-reserve"


# --- Streams ---

SSE = load("sse/cases.json")["cases"]


@pytest.mark.parametrize("case", SSE, ids=[c["file"] for c in SSE])
def test_stream(case):
    accumulator = responses.Accumulator()
    with (TESTDATA / "sse" / case["file"]).open() as stream:
        for event in responses.parse_sse(stream):
            accumulator.feed(event)
    if "expect" in case:
        result = accumulator.finish()
        want = case["expect"]
        assert result.text == want["text"]
        assert result.status == want["status"]
        assert result.model == want["model"]
        assert result.web_searches == want["web_searches"]
        assert vars(result.usage) == want["usage"]
        return
    want = case["error"]
    with pytest.raises(responses.CodexError) as caught:
        accumulator.finish()
    assert (caught.value.usage_limit is not None) == want["usage_limit"]
    assert want["contains"] in str(caught.value)
    assert caught.value.result.text == want["partial_text"]
