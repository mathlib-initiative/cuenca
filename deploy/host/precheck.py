#!/usr/bin/env python3
"""The root steps of the build units. systemd runs them as root, with python3 -I.

  preflight         the attempt unit's ExecStartPre: the data filesystem and
                    the free-space reserve
  data-check        the host unit's ExecStartPre: only the data filesystem
                    mount, because the host service frees space and must start
                    also below the reserve
  preparation NAME  the preparation unit's ExecStart: the fixed capture
                    container of one source preparation (preparations.py)

This program and its modules are root's files of the deployment. It reads
the root-owned host configuration and release record, and never reads, runs
or removes a file of the software folder that the build user owns.
"""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from contracts import settings  # noqa: E402
import preparations  # noqa: E402

# Bind source of the supervisors' /state (native_executor.unit). The host
# service's workspaces, attempts and caches live here, so one reserve covers them.
STATE_SOURCE = "/var/lib/cuenca"
CONFIG = Path("/etc/cuenca/config.json")
RELEASE = Path("/etc/cuenca/release.json")

# A deleted snapshot gives its space back in the background. More waiting
# deletions than this means the filesystem does not keep up with the builds,
# and its free space is not what it reports. The value is provisional: the
# highest backlog measured in a fleet run was 45.
PENDING_DELETIONS_LIMIT = 1000


def pending_deletions(state=STATE_SOURCE):
    """Count of deleted subvolumes that the data filesystem has not freed yet."""
    listed = subprocess.run(["btrfs", "subvolume", "list", "-d", state], capture_output=True, text=True)
    if listed.returncode != 0:
        sys.exit("Cannot read the deleted subvolumes of the data filesystem")
    return len(listed.stdout.splitlines())


def ensure_data_mount(config, state=STATE_SOURCE, mounts=Path("/proc/self/mounts")):
    """On a host with a data filesystem, exit when it is not mounted at `state`."""
    if not config.get("data_gib"):
        return
    for line in mounts.read_text().splitlines():
        fields = line.split()
        if fields[1] == state and fields[2] == "btrfs" and "user_subvol_rm_allowed" in fields[3].split(","):
            return
    sys.exit("The data filesystem is not mounted at " + state)


def ensure_data_filesystem(config, state=STATE_SOURCE, mounts=Path("/proc/self/mounts")):
    """On a host with a data filesystem, exit when it is not mounted at `state` or has too many deletions to free."""
    if not config.get("data_gib"):
        return
    ensure_data_mount(config, state, mounts)
    if pending_deletions(state) > PENDING_DELETIONS_LIMIT:
        sys.exit("The data filesystem has too many deleted snapshots that it has not freed")


def ensure_free_space(config, state=STATE_SOURCE):
    ensure_data_filesystem(config, state)
    if shutil.disk_usage(state).free < settings(config)["min_free_bytes"]:
        sys.exit("Insufficient reserved free space before launch")


def main(argv):
    if os.geteuid() != 0:
        sys.exit("the build unit checks require root")
    config = json.loads(CONFIG.read_text())
    settings(config)
    if argv == ["preflight"]:
        ensure_free_space(config)
    elif argv == ["data-check"]:
        ensure_data_mount(config)
    elif argv[:1] == ["preparation"] and len(argv) == 2:
        # Root starts the capture container; the build user cannot run Docker.
        ensure_free_space(config)
        command = preparations.launch_command(config, json.loads(RELEASE.read_text())["image"], argv[1])
        os.execvp(command[0], command)
    else:
        sys.exit("usage: precheck.py preflight | data-check | preparation NAME")


if __name__ == "__main__":
    main(sys.argv[1:])
