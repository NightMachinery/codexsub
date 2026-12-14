"""The pool, its store and sticky rotation (ported from BetterBorg's tests)."""

from datetime import datetime, timedelta, timezone
import os
import time

import pytest

from codexsub import auth, responses
from codexsub.limits import UsageLimit, parse_usage_limit
from codexsub.pool import Pool
from codexsub.spent import FileSpent, MemorySpent
from codexsub.store import AuthError


def payload(account_id, *, expires_in=3600):
    return {
        "access_token": f"access-{account_id}",
        "refresh_token": f"refresh-{account_id}",
        "expires_in": expires_in,
        "id_token": account_id,
    }


def claims(data):
    account_id = data["id_token"]
    return auth.AccountClaims(f"sub-{account_id}", account_id, f"{account_id}@example.com", "plus")


@pytest.fixture
def pool(tmp_path):
    return Pool(tmp_path / "pool", spent=MemorySpent(), verify=claims)


def add(pool, *ids, **kwargs):
    for account_id in ids:
        pool.add(payload(account_id, **kwargs), owner_id=1)


def ids(pool):
    return [a.account_id for a in pool.accounts()]


def test_accounts_keep_their_order(pool):
    add(pool, "aaa", "bbb", "ccc")
    assert ids(pool) == ["aaa", "bbb", "ccc"]
    assert pool.accounts()[0].label == "aaa@example.com (plus)"


def test_logging_in_again_renews_in_place(pool):
    add(pool, "aaa", "bbb")
    pool.add({**payload("aaa"), "access_token": "new"}, owner_id=2)
    assert ids(pool) == ["aaa", "bbb"]
    assert pool.credentials("aaa") == ("new", "aaa")


def test_records_are_private(pool):
    add(pool, "aaa")
    path = pool.account_path("aaa")
    assert os.stat(path).st_mode & 0o077 == 0
    assert os.stat(path.parent).st_mode & 0o077 == 0


def test_a_readable_record_is_refused(pool):
    add(pool, "aaa")
    os.chmod(pool.account_path("aaa"), 0o644)
    with pytest.raises(AuthError, match="0600"):
        pool.credentials("aaa")


def test_move_and_remove(pool):
    add(pool, "aaa", "bbb", "ccc")
    pool.move_to_top("ccc")
    assert pool.remove("aaa")
    assert not pool.remove("aaa")
    assert ids(pool) == ["ccc", "bbb"]
    with pytest.raises(ValueError):
        pool.move_to_top("aaa")


def test_an_expiring_token_is_refreshed_and_saved(pool, monkeypatch):
    add(pool, "aaa", expires_in=10)
    monkeypatch.setattr(auth, "refresh", lambda record, **kw: {
        **record, "access_token": "fresh", "expires_at": time.time() + 3600})
    assert pool.credentials("aaa") == ("fresh", "aaa")
    monkeypatch.undo()
    assert pool.credentials("aaa") == ("fresh", "aaa")


def test_a_lapsed_login_names_the_account(pool, monkeypatch):
    add(pool, "aaa", expires_in=10)

    def refresh(record, **kw):
        raise AuthError(auth.CONNECT_NEEDED)

    monkeypatch.setattr(auth, "refresh", refresh)
    with pytest.raises(AuthError, match="aaa@example.com"):
        pool.credentials("aaa")


async def test_active_sticks_to_the_first_account_not_spent(pool):
    add(pool, "aaa", "bbb")
    assert (await pool.active()).account_id == "aaa"
    soon = datetime.now(timezone.utc) + timedelta(hours=1)
    await pool.mark_spent("aaa", soon)
    assert (await pool.active()).account_id == "bbb"
    assert await pool.earliest_reset() is None
    await pool.mark_spent("bbb", soon + timedelta(hours=1))
    assert await pool.active() is None
    assert abs((await pool.earliest_reset()).timestamp() - soon.timestamp()) < 1


async def test_file_spent_is_shared_between_pools(tmp_path):
    first = Pool(tmp_path / "pool", verify=claims)
    add(first, "aaa")
    await first.mark_spent("aaa", None)
    second = Pool(tmp_path / "pool", verify=claims)
    assert isinstance(second.spent, FileSpent)
    assert await second.spent_until("aaa") is not None


# --- Rotation ---


def limit(hours):
    return UsageLimit(resets_at=datetime.now(timezone.utc) + timedelta(hours=hours))


@pytest.fixture
def requests(monkeypatch):
    calls = []
    outcomes = {}

    async def once(token, account_id, body, **kwargs):
        calls.append(account_id)
        outcome = outcomes[account_id]
        if isinstance(outcome, BaseException):
            raise outcome
        return responses.Result(text=outcome, status="completed", account_id=account_id)

    monkeypatch.setattr(responses, "stream_once", once)
    return calls, outcomes


async def run(pool, model="gpt-6.1-sol"):
    return await responses.complete(pool, model=model, instructions="", input="hi")


def usage_error(hours, text=""):
    return responses.CodexError("usage limit", result=responses.Result(text=text),
                                usage_limit=limit(hours))


async def test_a_spent_account_hands_the_request_to_the_next(pool, requests):
    calls, outcomes = requests
    add(pool, "aaa", "bbb")
    outcomes.update(aaa=usage_error(2), bbb="hi")
    assert (await run(pool)).text == "hi"
    assert calls == ["aaa", "bbb"]
    assert await pool.spent_until("aaa") is not None
    calls.clear()
    await run(pool)
    assert calls == ["bbb"]


async def test_all_spent_raises_with_the_earliest_reset(pool, requests):
    _, outcomes = requests
    add(pool, "aaa", "bbb")
    outcomes.update(aaa=usage_error(3), bbb=usage_error(1))
    with pytest.raises(responses.CodexError) as caught:
        await run(pool)
    expected = datetime.now(timezone.utc) + timedelta(hours=1)
    assert abs(caught.value.usage_limit.resets_at.timestamp() - expected.timestamp()) < 5


async def test_a_lapsed_login_is_skipped_without_being_marked_spent(pool, requests):
    _, outcomes = requests
    add(pool, "aaa", "bbb")
    outcomes.update(aaa=responses.CodexError("401", lapsed=True), bbb="hi")
    assert (await run(pool)).text == "hi"
    assert await pool.spent_until("aaa") is None


async def test_partial_output_is_not_retried(pool, requests):
    calls, outcomes = requests
    add(pool, "aaa", "bbb")
    outcomes.update(aaa=usage_error(1, text="half"))
    with pytest.raises(responses.CodexError):
        await run(pool)
    assert calls == ["aaa"]


async def test_the_reserve_meter_does_not_rotate(pool, requests):
    calls, outcomes = requests
    add(pool, "aaa", "bbb")
    outcomes.update(aaa=usage_error(1))
    with pytest.raises(responses.CodexError):
        await run(pool, model="gpt-reserve")
    assert calls == ["aaa"]
    assert await pool.spent_until("aaa") is None


async def test_an_empty_pool_says_how_to_add_an_account(pool, requests):
    with pytest.raises(responses.CodexError, match="codexsub login"):
        await run(pool)


async def test_other_errors_are_raised_at_once(pool, requests):
    calls, outcomes = requests
    add(pool, "aaa", "bbb")
    outcomes.update(aaa=responses.CodexError("boom"))
    with pytest.raises(responses.CodexError, match="boom"):
        await run(pool)
    assert calls == ["aaa"]


async def test_aliases_resolve_before_sending(pool, monkeypatch):
    from codexsub.catalog import Aliases

    add(pool, "aaa")
    bodies = []

    async def once(token, account_id, body, **kwargs):
        bodies.append(body)
        return responses.Result(text="ok", status="completed")

    monkeypatch.setattr(responses, "stream_once", once)
    await responses.complete(pool, model="gpt-sol-latest", aliases=Aliases(), instructions="x",
                             input="hi", effort="high", tools=[{"type": "web_search"}],
                             text_format=responses.json_schema_format("t", {"type": "object"}))
    (body,) = bodies
    assert body["model"] == "gpt-6.1-sol"
    assert body["reasoning"] == {"effort": "high"}
    assert body["tools"] == [{"type": "web_search"}]
    assert body["text"]["format"]["type"] == "json_schema"
    assert body["input"] == [{"role": "user", "content": "hi"}]
    assert body["store"] is False and body["stream"] is True


# --- Shapes only the openai Python SDK produces ---


def test_sdk_error_objects_are_read():
    from types import SimpleNamespace

    body = {"type": "usage_limit_reached", "resets_in_seconds": 600}
    assert parse_usage_limit(SimpleNamespace(body=body, status_code=429)) is not None
    assert parse_usage_limit(SimpleNamespace(type="error", code="usage_limit_reached")) is not None
    message = "Error code: 429 - {'error': {'type': 'usage_limit_reached'}}"
    assert parse_usage_limit(RuntimeError(message)) is not None


def test_store_file_names_are_not_account_ids(tmp_path):
    pool = Pool(tmp_path / "pool")
    for name in ("order", "spent", "aliases", "", "a/b"):
        with pytest.raises(ValueError):
            pool.account_path(name)
