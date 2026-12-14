"""A locked, atomic store of small private JSON files.

Each record is one file of mode 0600 in a directory of mode 0700. Writers take
an exclusive `flock` on a sibling `.lock` file, so several processes can share a
store. The format is specified in docs/store-format.md; the Go module reads and
writes the same files.
"""

from contextlib import contextmanager
import fcntl
import json
import os
from pathlib import Path
import tempfile


class AuthError(Exception):
    """A login, refresh or credential problem, with a message fit to show.

    Messages never name files, so an app may show them to its users.
    """


@contextmanager
def locked(path: Path):
    """Holds the exclusive lock of the record at PATH."""
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    if path.parent.stat().st_mode & 0o077:
        raise AuthError("The credential directory must have mode 0700.")
    fd = os.open(path.with_suffix(".lock"), os.O_CREAT | os.O_RDWR, 0o600)
    with os.fdopen(fd, "r+") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        yield


def read(path: Path):
    """The record at PATH, or None when there is none."""
    try:
        with path.open() as stream:
            if os.fstat(stream.fileno()).st_mode & 0o077:
                raise AuthError("The credential file must have mode 0600.")
            return json.load(stream)
    except FileNotFoundError:
        return None
    except (OSError, ValueError):
        raise AuthError("The credential record could not be read.") from None


def write(path: Path, record) -> None:
    """Replaces the record at PATH atomically. Hold `locked(path)` around it."""
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as stream:
        temporary = Path(stream.name)
        try:
            json.dump(record, stream)
            stream.flush()
            os.fsync(stream.fileno())
            temporary.replace(path)
        finally:
            temporary.unlink(missing_ok=True)
