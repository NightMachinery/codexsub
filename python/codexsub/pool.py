"""A pool of logged-in ChatGPT accounts, tried in order.

Rotation is sticky: requests use the first account in the order that is not
known to be over its usage limit, so its prompt cache stays warm, and move on
only when the backend says that one is spent (`responses.complete`). Codex as a
whole counts as spent only when every account is.

Each account is a record `<account id>.json` under the pool's root, and
`order.json` lists the ids in the order they are tried (docs/store-format.md).
"""

from dataclasses import dataclass
from datetime import datetime
from pathlib import Path
import re
import time
from typing import Any, Callable, Iterable, List, Optional, Tuple

from codexsub import auth, store
from codexsub.spent import SpentMemory, file_spent
from codexsub.store import AuthError

NO_ACCOUNT = "No ChatGPT account is logged in. Run `codexsub login`."
LAPSED = "The ChatGPT login of {label} has lapsed. Log it in again."
_ACCOUNT_ID = re.compile(r"[a-zA-Z0-9_-]{1,128}")
#: Names of the store's own files, which an account id must not overwrite.
RESERVED = frozenset({"order", "spent", "aliases"})


@dataclass(frozen=True)
class Account:
    """A pool account, without its credentials."""

    account_id: str
    #: Whoever logged it in, as the app records them (BetterBorg: a Telegram id).
    owner_id: Any = None
    email: Optional[str] = None
    plan_type: Optional[str] = None
    added_at: float = 0.0

    @property
    def label(self) -> str:
        name = self.email or f"account {self.account_id[:8]}"
        return f"{name} ({self.plan_type})" if self.plan_type else name


def _account(account_id: str, record: dict) -> Account:
    return Account(
        account_id,
        record.get("owner_id"),
        record.get("email"),
        record.get("plan_type"),
        record.get("added_at", 0.0),
    )


class Pool:
    def __init__(
        self,
        root: Path,
        *,
        spent: Optional[SpentMemory] = None,
        verify: Callable[[dict], auth.AccountClaims] = auth.verified_claims,
        refresh: Optional[Callable[[dict], dict]] = None,
        no_account: str = NO_ACCOUNT,
        lapsed: str = LAPSED,
    ):
        self.root = Path(root).expanduser()
        self.spent = spent if spent is not None else file_spent(self.root)
        self._verify = verify
        #: Renews a record; None means `auth.refresh` with VERIFY.
        self._refresh = refresh
        self.no_account = no_account
        self.lapsed = lapsed

    # --- The records ---

    def account_path(self, account_id: str) -> Path:
        if account_id in RESERVED or not _ACCOUNT_ID.fullmatch(account_id or ""):
            raise ValueError("Not a Codex account id.")
        return self.root / f"{account_id}.json"

    @property
    def order_path(self) -> Path:
        return self.root / "order.json"

    def _order(self) -> List[str]:
        order = store.read(self.order_path) or []
        return [item for item in order if isinstance(item, str)]

    def accounts(self) -> List[Account]:
        """The pool's accounts, in the order they are tried."""
        found = []
        for account_id in self._order():
            try:
                record = store.read(self.account_path(account_id))
            except (ValueError, AuthError):
                continue
            if record:
                found.append(_account(account_id, record))
        return found

    def add(self, payload: dict, *, owner_id: Any = None) -> Account:
        """Adds the account a device login returned, or renews it in place."""
        claims = self._verify(payload)
        path = self.account_path(claims.account_id)
        with store.locked(self.order_path):
            with store.locked(path):
                previous = store.read(path) or {}
                record = auth.token_record(
                    payload,
                    {
                        "mode": "codex-device",
                        "subject": claims.subject,
                        "account_id": claims.account_id,
                        "client_id": auth.CLIENT_ID,
                        "owner_id": owner_id,
                        "email": claims.email,
                        "plan_type": claims.plan_type,
                        "added_at": previous.get("added_at") or time.time(),
                    },
                )
                store.write(path, record)
            order = self._order()
            if claims.account_id not in order:
                store.write(self.order_path, order + [claims.account_id])
        return _account(claims.account_id, record)

    def remove(self, account_id: str) -> bool:
        """Logs ACCOUNT_ID out of the pool; False when it was not in it."""
        path = self.account_path(account_id)
        with store.locked(self.order_path):
            order = self._order()
            present = account_id in order or path.exists()
            store.write(self.order_path, [item for item in order if item != account_id])
            with store.locked(path):
                path.unlink(missing_ok=True)
        return present

    def move_to_top(self, account_id: str) -> None:
        with store.locked(self.order_path):
            order = self._order()
            if account_id not in order:
                raise ValueError("That account is not in the pool.")
            order.remove(account_id)
            store.write(self.order_path, [account_id] + order)

    def credentials(self, account_id: str) -> Tuple[str, str]:
        """ACCOUNT_ID's bearer token and ChatGPT account id, refreshed near expiry.

        Raises `AuthError` when the account is gone or its login has lapsed.
        """
        path = self.account_path(account_id)
        with store.locked(path):
            record = store.read(path)
            if not record:
                raise AuthError(self.no_account)
            if float(record["expires_at"]) <= time.time() + 30:
                try:
                    record = (self._refresh(record) if self._refresh is not None
                              else auth.refresh(record, verify=self._verify))
                except AuthError:
                    raise AuthError(
                        self.lapsed.format(label=_account(account_id, record).label)
                    ) from None
                store.write(path, record)
            return record["access_token"], record["account_id"]

    # --- Usage limits ---

    async def mark_spent(self, account_id: str, until: Optional[datetime]) -> None:
        await self.spent.mark(account_id, until)

    async def spent_until(self, account_id: str) -> Optional[datetime]:
        return await self.spent.until(account_id)

    async def active(self, *, exclude: Iterable[str] = ()) -> Optional[Account]:
        """The account requests use now: the first one not known to be spent."""
        excluded = set(exclude)
        for account in self.accounts():
            if account.account_id in excluded:
                continue
            if await self.spent_until(account.account_id) is None:
                return account
        return None

    async def earliest_reset(self) -> Optional[datetime]:
        """When the first spent account frees up; None when one is free now."""
        resets = []
        for account in self.accounts():
            until = await self.spent_until(account.account_id)
            if until is None:
                return None
            resets.append(until)
        return min(resets, default=None)
