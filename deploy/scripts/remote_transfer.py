"""Small SSH-side file operations. This source runs with the host's Python."""
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import sys


def sha(path, length=None):
    digest = hashlib.sha256()
    with Path(path).open("rb") as stream:
        while length is None or length > 0:
            chunk = stream.read(1024 * 1024 if length is None else min(length, 1024 * 1024))
            if not chunk:
                break
            digest.update(chunk)
            if length is not None:
                length -= len(chunk)
    return digest.hexdigest()


def info(path, length=None):
    path = Path(path)
    return dict(size=path.stat().st_size, sha256=sha(path, length))


def main(action, encoded):
    args = json.loads(encoded)
    if action == "inspect":
        path = Path(args["path"])
        result = info(path, args.get("length")) if path.exists() else None
    elif action == "upload":
        path = Path(args["path"])
        path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        with path.with_suffix(path.suffix + ".lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            offset = args["offset"]
            if (path.stat().st_size if path.exists() else 0) != offset:
                raise ValueError("upload offset changed")
            with path.open("ab") as stream:
                remaining = args["size"] - offset
                while remaining:
                    chunk = sys.stdin.buffer.read(min(1024 * 1024, remaining))
                    if not chunk:
                        raise ValueError("interrupted upload; partial bytes retained")
                    stream.write(chunk)
                    remaining -= len(chunk)
                stream.flush()
                os.fsync(stream.fileno())
            if sha(path) != args["sha256"]:
                raise ValueError("upload checksum mismatch")
        result = info(path)
    elif action == "download":
        with Path(args["path"]).open("rb") as stream:
            stream.seek(args["offset"])
            shutil.copyfileobj(stream, sys.stdout.buffer)
        return
    else:
        raise ValueError("unknown transfer action")
    print(json.dumps(result))


if __name__ == "__main__":
    os.umask(0o077)
    main(*sys.argv[1:])
