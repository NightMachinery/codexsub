"""Which pool accounts are over their usage limit, and until when.

`Pool` asks a `SpentMemory`. Three are provided: in memory (one process), a JSON
file in the store (several processes on one host, the Go twin's format), and
`RedisSpent` (several hosts). An app may pass its own object with the same two
methods.
"""

from datetime import datetime, timedelta, timezone
import logging
from pathlib import Path
import time
from typing import Awaitable, Callable, Dict, Optional, Protocol

from codexsub import store

_log = logging.getLogger(__name__)

#: How long an account counts as spent when the backend named no reset.
DEFAULT_SPENT = timedelta(hours=1)


class SpentMemory(Protocol):
    async def mark(self, account_id: str, until: Optional[datetime]) -> None: ...

    async def until(self, account_id: str) -> Optional[datetime]: ...


def _deadline(until: Optional[datetime], now: float) -> float:
    return until.timestamp() if until is not None else now + DEFAULT_SPENT.total_seconds()


def _as_datetime(value: Optional[float]) -> Optional[datetime]:
    return datetime.fromtimestamp(value, tz=timezone.utc) if value else None


class MemorySpent:
    def __init__(self, *, clock=time.time):
        self._clock = clock
        self._until: Dict[str, float] = {}

    async def mark(self, account_id, until):
        deadline = _deadline(until, self._clock())
        if deadline > self._clock():
            self._until[account_id] = deadline

    async def until(self, account_id):
        value = self._until.get(account_id)
        if value is None or value <= self._clock():
            self._until.pop(account_id, None)
            return None
        return _as_datetime(value)


class FileSpent:
    """`spent.json` in the store: `{"<account id>": <epoch seconds>}`."""

    def __init__(self, path: Path, *, clock=time.time):
        self.path = path
        self._clock = clock

    def _load(self) -> Dict[str, float]:
        data = store.read(self.path) or {}
        return {k: float(v) for k, v in data.items() if isinstance(v, (int, float))}

    async def mark(self, account_id, until):
        now = self._clock()
        deadline = _deadline(until, now)
        if deadline <= now:
            return
        with store.locked(self.path):
            data = {k: v for k, v in self._load().items() if v > now}
            data[account_id] = deadline
            store.write(self.path, data)

    async def until(self, account_id):
        value = self._load().get(account_id)
        return _as_datetime(value) if value and value > self._clock() else None


class RedisSpent:
    """Marks under `<prefix>:<account id>` in Redis, falling back to memory."""

    def __init__(self, get_redis: Callable[[], Awaitable], *, prefix: str, clock=time.time):
        self._get_redis = get_redis
        self._prefix = prefix
        self._memory = MemorySpent(clock=clock)
        self._clock = clock

    async def _redis(self):
        try:
            return await self._get_redis()
        except Exception as exc:
            _log.warning("Spent memory: Redis unavailable: %s", exc)
            return None

    async def mark(self, account_id, until):
        await self._memory.mark(account_id, until)
        deadline = _deadline(until, self._clock())
        redis = await self._redis()
        if redis is None or deadline <= self._clock():
            return
        try:
            await redis.set(f"{self._prefix}:{account_id}", str(deadline),
                            ex=max(1, int(deadline - self._clock())))
        except Exception as exc:
            _log.warning("Spent memory: could not save %s: %s", account_id, exc)

    async def until(self, account_id):
        redis = await self._redis()
        if redis is None:
            return await self._memory.until(account_id)
        try:
            value = await redis.get(f"{self._prefix}:{account_id}")
        except Exception as exc:
            _log.warning("Spent memory: could not read %s: %s", account_id, exc)
            return await self._memory.until(account_id)
        value = float(value) if value is not None else None
        return _as_datetime(value) if value and value > self._clock() else None


def file_spent(root: Path) -> FileSpent:
    return FileSpent(root / "spent.json")


__all__ = ["SpentMemory", "MemorySpent", "FileSpent", "RedisSpent", "file_spent"]
