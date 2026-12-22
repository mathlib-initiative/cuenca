#!/usr/bin/env python3
"""Refuse maintenance while an attempt or a worker of the host service is active."""
from contextlib import contextmanager
import fcntl
import os
from pathlib import Path
import stat
import subprocess
import hostapi

def attempt_units(unit='cuenca-attempt'):
    """The live units of the attempts (or another unit template) that the host service accepted."""
    units = subprocess.check_output(['systemctl', 'list-units', '--no-legend', '--plain', '--state=activating,active,deactivating',
                                     unit + '@*.service'])
    if isinstance(units, bytes):
        units = units.decode()
    return units.strip()


def pending_starts(directory=Path('/var/lib/cuenca/host/attempts/start')):
    """Start requests that the host has not handled. They count even when the host service is down."""
    try:
        return sorted(os.listdir(directory))
    except FileNotFoundError:
        return []


class Busy(RuntimeError):
    """The host has active or pending build work. Other failures of the check are plain errors."""


def ensure_idle(work=hostapi.active_work):
    if attempt_units():
        raise Busy('an attempt unit is active; wait for its end or cancel its request before maintenance')
    # The caller holds the maintenance lock, so the host service starts no worker
    # and takes no attempt from here on. An attempt that it has accepted, and
    # whose unit has not started yet, is in its answer.
    if pending_starts():
        raise Busy('an attempt waits for its start; wait for it or cancel its request before maintenance')
    # Source preparations write the capture mirrors and publish source objects.
    # Their units, containers and start files are seen here; the host service
    # reports the rest through its status, so no preparation record is read.
    if attempt_units('cuenca-preparation'):
        raise Busy('a source preparation unit is active; wait for its end or cancel its request before maintenance')
    if subprocess.check_output(['docker', 'ps', '-q', '--filter', 'name=cuenca-preparation-']).strip():
        raise Busy('a source preparation container is active; wait for its end or cancel its request before maintenance')
    if pending_starts(Path('/var/lib/cuenca/host/preparations/start')):
        raise Busy('a source preparation waits for its start; wait for it or cancel its request before maintenance')
    workers, attempts, *rest = work()
    if workers:
        raise Busy('a worker is active; finish or stop its build before maintenance')
    if attempts:
        raise Busy('an attempt is accepted or runs; wait for its end or cancel its request before maintenance')
    if rest and rest[0]:
        raise Busy('a source preparation is accepted or runs; wait for its end or cancel its request before maintenance')


# The build user owns the state directory and can put a link in the place of any name there.
# The tools that run as root open such a name without following a link, and act on the
# descriptor.
DIRECTORY = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC


def own_directory(path):
    """Give a state directory to the build user with mode 0700. Refuses a link in its place."""
    try:
        fd = os.open(path, DIRECTORY)
    except OSError as exc:
        raise RuntimeError(f'{path} is not a directory of its own: {exc.strerror}') from None
    try:
        if os.geteuid() == 0:
            os.fchown(fd, 10001, 10001)
        os.fchmod(fd, 0o700)
    finally:
        os.close(fd)


def open_lock(state=Path('/var/lib/cuenca')):
    """Open the maintenance lock of the machine. Refuses a link, a file with a second name and anything that is no file."""
    fd = os.open(state / 'maintenance.lock', os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC, 0o600)
    try:
        status = os.fstat(fd)
        if not stat.S_ISREG(status.st_mode) or status.st_nlink != 1:
            raise RuntimeError('the maintenance lock is not a file of its own')
        if os.geteuid() == 0:
            os.fchown(fd, 10001, 10001)
        os.fchmod(fd, 0o600)
        return os.fdopen(fd, 'a')
    except BaseException:
        os.close(fd)
        raise


@contextmanager
def maintenance_mode(state=Path('/var/lib/cuenca')):
    state.mkdir(parents=True, exist_ok=True)
    with open_lock(state) as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        ensure_idle()
        yield


if __name__ == '__main__':
    ensure_idle()
