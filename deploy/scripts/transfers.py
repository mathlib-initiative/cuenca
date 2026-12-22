"""Bounded, prefix-verified SSH transfers with persistent partial files."""
from contextlib import contextmanager
import fcntl
import json
from pathlib import Path
import subprocess
import time

import remote_transfer


@contextmanager
def file_lock(path):
    with Path(path).open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        yield


class Transfers:
    def __init__(self, fleet, node, duration=1800):
        self.fleet, self.node = fleet, node
        self.deadline = time.monotonic() + duration

    def remaining(self):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("transfer deadline exceeded; retry retains partial files")
        return remaining

    def remote(self, action, **args):
        io = args.pop("io", {})
        return self.fleet.ssh(self.node, ["python3", "-c", Path(remote_transfer.__file__).read_text(), action, json.dumps(args)],
                              timeout=self.remaining(), **io)

    def query(self, action, **args):
        return json.loads(self.remote(action, **args, io=dict(capture_output=True, text=True)).stdout)

    def retry(self, operation):
        for turn in range(3):
            try:
                return operation()
            except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
                if isinstance(exc, subprocess.CalledProcessError) and exc.returncode != 255:
                    raise
                if turn == 2:
                    raise
                self.remaining()

    def upload(self, source, destination):
        source = Path(source)
        expected = remote_transfer.info(source)
        def once():
            existing = self.query("inspect", path=destination)
            offset = existing["size"] if existing else 0
            if offset > expected["size"] or (existing and existing["sha256"] != remote_transfer.sha(source, offset)):
                raise ValueError("upload partial differs from frozen input; inspect or remove the partial")
            if offset == expected["size"] and existing:
                return expected
            with source.open("rb") as stream:
                stream.seek(offset)
                self.remote("upload", path=destination, offset=offset, **expected,
                            io=dict(stdin=stream, stdout=subprocess.DEVNULL))
            if self.query("inspect", path=destination) != expected:
                raise ValueError("uploaded file verification failed")
            return expected
        return self.retry(once)

    def download(self, source, destination, expected):
        destination = Path(destination)
        def once():
            offset = destination.stat().st_size if destination.exists() else 0
            if offset > expected["size"]:
                raise ValueError("download partial exceeds expected size")
            if offset:
                prefix = self.query("inspect", path=source, length=offset)
                if prefix["size"] != expected["size"] or prefix["sha256"] != remote_transfer.sha(destination):
                    raise ValueError("download partial differs from remote export")
            if offset < expected["size"]:
                with destination.open("ab") as stream:
                    self.remote("download", path=source, offset=offset, io=dict(stdout=stream))
            elif not destination.exists():
                destination.touch(mode=0o600)
            if remote_transfer.info(destination) != expected:
                raise ValueError("download checksum mismatch")
        self.retry(once)
