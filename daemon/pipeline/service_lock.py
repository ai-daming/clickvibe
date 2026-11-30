"""Single-host lock for service recovery and local worker ownership."""
from contextlib import contextmanager
import fcntl
from pathlib import Path


@contextmanager
def service_lock(path):
    path=Path(path)
    path.parent.mkdir(parents=True,exist_ok=True)
    with path.open('a+') as handle:
        try: fcntl.flock(handle.fileno(),fcntl.LOCK_EX|fcntl.LOCK_NB)
        except BlockingIOError as exc: raise RuntimeError('pipeline service is already running') from exc
        try: yield
        finally: fcntl.flock(handle.fileno(),fcntl.LOCK_UN)
