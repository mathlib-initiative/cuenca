#!/usr/bin/env python3
"""Inspect or release one recorded workspace of the host service during operator recovery."""
import json
import re
import sys
import urllib.error
import hostapi


def main(action, handle):
    if action not in ("inspect", "release") or not re.fullmatch(r"[a-f0-9]{64}", handle):
        raise ValueError("expected inspect|release and a SHA-256 workspace handle")
    config = json.loads(hostapi.CONFIG.read_text())
    if action == "release":
        try:
            status = hostapi.call(config, "GET", "workers/" + handle)
        except urllib.error.HTTPError as exc:
            if exc.code != 404:
                raise
        else:
            if status["state"] in ("starting", "running", "stopping"):
                raise ValueError("finish or stop the owning build before release")
    record = hostapi.call(config, "DELETE" if action == "release" else "GET", "workspaces/" + handle)
    print(json.dumps(record, indent=2))


if __name__ == '__main__':
    main(*sys.argv[1:])
