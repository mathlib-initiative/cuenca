"""Call the host service of this machine.

The service owns the machine's workspaces, workers and attempts. The scripts
that use this module ask it through its API and do not read its state directory.
"""
import json
from pathlib import Path
import subprocess

import servicetls

CONFIG = Path("/etc/cuenca/config.json")
# The machine's own identity. The host service gives its certificate the role admin, for a
# caller on the same machine only.
IDENTITY = servicetls.HOST_IDENTITY


def running():
    """Whether the native host service can still own work."""
    result = subprocess.run(['systemctl','is-active','--quiet','cuenca-host.service'],timeout=10)
    if result.returncode not in (0,3,4):raise RuntimeError('cannot determine native host service state')
    return result.returncode == 0


def open_request(config, method, path, data=None, timeout=120):
    """Send one request to the host's own address and return the open response. `data` may be a file
    object, which is sent as a stream. A refusal raises urllib.error.HTTPError with the service's
    explanation."""
    identity = servicetls.identity(IDENTITY)
    return servicetls.open_request("https://" + config["overlay_ipv4"] + ":8090/v1/" + path, method, data,
                                   identity=identity, receiver=identity[1].read_text(), service="host", timeout=timeout)


def call(config, method, path, data=None, timeout=120):
    """Send one request and return the decoded JSON answer, or None for an empty one."""
    with open_request(config, method, path, data, timeout) as response:
        body = response.read()
    return json.loads(body) if body else None


def active_work():
    """The workers, the attempts and the source preparations of this machine's host service that have not ended.

    Without a running host service there are no workers: the service holds each
    worker's lifetime pipe. An attempt runs in a unit of its own, which the
    caller sees by itself. A service that runs and does not answer is not known
    to be idle.
    """
    if not running():
        return [], [], []
    try:
        status = call(json.loads(CONFIG.read_text()), "GET", "status")
        # A host service without attempt or preparation support has no such field and holds none.
        return status["workers"], status.get("attempts", []), status.get("preparations", [])
    except (OSError, ValueError, KeyError) as exc:
        raise RuntimeError("the host service does not report its work; stop cuenca-host.service before maintenance: %s" % exc)


def active_workers():
    """The workers of this machine's host service that have not ended."""
    return active_work()[0]
