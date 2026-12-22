#!/usr/bin/env python3
"""Start the unit of each attempt and each source preparation that the host service accepted.

Preparations follow the same rules with their own start directory
(host/preparations/start), unit (cuenca-preparation@NAME.service) and limit;
their unit runs the fixed capture container of precheck.py.

The host service runs as a systemd unit without privileges. For an attempt it
writes a record and leaves one empty file, named like the attempt, in its
start directory. This program runs on the host, as root, when that directory
is not empty (cuenca-attempts.path). It starts the unit of each attempt,
which runs the attempt's build as a systemd unit with a control group of its
own, and removes the file.

The start directory belongs to the runtime's user. Nothing in it is trusted:
a name must be a valid attempt name, and the only effect of a name is the
start of the attempt's unit. The build then decides whether the attempt
may run (the attempt store of the host service: an attempt runs once, and
not after its time to start).
"""
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import time

# Root runs this program with python3 -I, which does not add its directory to the module path.
sys.path.insert(0, str(Path(__file__).resolve().parent))
from contracts import NAME, max_running_attempts  # noqa: E402
import preparations  # noqa: E402

# The state directory and the path from it to the start directory. The runtime's
# user owns every directory on this path, so each step is opened without
# following a link.
STATE = Path("/var/lib/cuenca")
START = ("host", "attempts", "start")
CONFIG = Path("/etc/cuenca/config.json")


def start_unit(name, unit="cuenca-attempt"):
    subprocess.run(["systemctl", "start", "--no-block", unit + "@" + name + ".service"], check=True)


def live_units(unit="cuenca-attempt"):
    """Count of units of this template that have not ended."""
    listed = subprocess.check_output(["systemctl", "list-units", "--no-legend", "--plain", "--state=activating,active,deactivating", unit + "@*.service"])
    return len(listed.decode().strip().splitlines())


def unit_limit(config=CONFIG):
    """How many attempt units may live at once.

    The host service takes `max_running_attempts` attempts, and the unit of an ended
    attempt can still stop while the next one starts. The limit is for a host
    service that is compromised: it cannot make the host start units
    without bound.
    """
    return 2 * max_running_attempts(json.loads(Path(config).read_text())) + 2


def preparation_limit(config=CONFIG):
    """How many preparation units may live at once, by the same rule; none on a host that prepares no sources."""
    options = preparations.settings(json.loads(Path(config).read_text()))
    return 0 if options is None else 2 * options["max_preparations"] + 2


def open_directory(state, parts):
    """Open state/parts[0]/... and follow no link below `state`. Returns a descriptor, or None when a step is missing."""
    fd = os.open(state, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        for part in parts:
            try:
                below = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=fd)
            except FileNotFoundError:
                os.close(fd)
                return None
            os.close(fd)
            fd = below
        return fd
    except BaseException:
        os.close(fd)
        raise


def dispatch(state=STATE, start=start_unit, pause=time.sleep, live=live_units, limit=unit_limit, directory=START):
    """Start each attempt named in the start directory and remove its file. Returns the names it started.

    The program also removes a file when its name is invalid, when its start
    failed, and when the host runs as many attempt units as it may. The
    directory then empties, and the path unit does not start this program in a
    loop. An attempt that was not started does not run: the host service
    reports it as ended when its time to start has passed. A directory that
    cannot be read or emptied would start this program again at once, so the
    program then waits before it ends.
    """
    try:
        fd = open_directory(state, directory)
    except OSError as exc:
        print("The start directory cannot be opened: %s" % exc, file=sys.stderr)
        pause(5)
        return []
    if fd is None:
        return []
    started, failed, stuck = [], [], []
    try:
        names = sorted(os.listdir(fd))
        room = limit() - live() if names else 0
        for name in names:
            try:
                # A start file is a regular file with the attempt's name. Its content is not read.
                if not NAME.fullmatch(name) or not stat.S_ISREG(os.stat(name, dir_fd=fd, follow_symlinks=False).st_mode):
                    failed.append(repr(name) + ": not a start file")
                elif len(started) >= room:
                    failed.append(name + ": the host runs as many attempts as it may")
                else:
                    start(name)
                    started.append(name)
            except (OSError, subprocess.SubprocessError) as exc:
                failed.append("%s: %s" % (name, exc))
            finally:
                if not remove(name, fd):
                    stuck.append(name)
    except (OSError, ValueError, KeyError, subprocess.SubprocessError) as exc:
        print("The start directory was not handled: %s" % exc, file=sys.stderr)
        stuck.append("*")
    finally:
        os.close(fd)
    if failed:
        print("Attempts not started: " + "; ".join(failed), file=sys.stderr)
    if stuck:
        # The path unit starts this program again at once while the directory
        # holds an entry. Slow that loop down and say what holds it.
        print("Entries that stay in the start directory: " + ", ".join(map(repr, stuck)), file=sys.stderr)
        pause(5)
    return started


def remove(name, fd):
    """Remove one entry of the start directory, whatever it is. Returns whether it is gone."""
    try:
        os.unlink(name, dir_fd=fd)
    except FileNotFoundError:
        pass
    except OSError:
        # Not a regular file, so not a start file.
        shutil.rmtree(name, dir_fd=fd, ignore_errors=True)
    try:
        os.stat(name, dir_fd=fd, follow_symlinks=False)
    except FileNotFoundError:
        return True
    except OSError:
        pass
    return False


def dispatch_preparations(state=STATE, pause=time.sleep):
    """Start each accepted preparation's unit, under the preparation limit."""
    unit = "cuenca-preparation"
    return dispatch(state, lambda name: start_unit(name, unit), pause, lambda: live_units(unit), preparation_limit, preparations.START)


if __name__ == "__main__":
    dispatch()
    dispatch_preparations()
