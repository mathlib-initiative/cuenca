#!/usr/bin/env python3
"""Package deployment files from an exact Cuenca commit, never a working tree."""
import argparse
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]
INCLUDE = ('deploy/host/', 'deploy/scripts/', 'deploy/runtime/',
           'deploy/requirements-', 'bin/', 'python/', 'examples/')
EXCLUDE = ('__pycache__', '.terraform', '.cloudflare', '.local')


def digest(path):
    with Path(path).open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def package(repo, revision, destination):
    if not re.fullmatch(r'[a-f0-9]{40}', revision):
        raise ValueError('revision must be a full commit SHA')
    actual = subprocess.check_output(['git', '-C', str(repo), 'rev-parse', revision+'^{commit}'], text=True).strip()
    if actual != revision:
        raise ValueError('source revision mismatch')
    raw = subprocess.check_output(['git', '-C', str(repo), 'archive', revision])
    destination = Path(destination)
    if os.path.lexists(destination):
        raise FileExistsError('bundle output already exists')
    # A failed run leaves no partial output; only a complete file gets the final name.
    fd, temporary = tempfile.mkstemp(prefix='.'+destination.name+'.', dir=destination.parent)
    try:
        with os.fdopen(fd, 'wb') as out, gzip.GzipFile(fileobj=out, mode='wb', mtime=0, filename='') as gz:
            with tarfile.open(fileobj=gz, mode='w|') as target, tarfile.open(fileobj=io.BytesIO(raw)) as source:
                provenance = json.dumps({'source_revision': revision}, sort_keys=True).encode() + b'\n'
                entry = tarfile.TarInfo('cuenca-source.json')
                entry.size = len(provenance)
                entry.mode = 0o644
                target.addfile(entry, io.BytesIO(provenance))
                for member in source:
                    path = Path(member.name)
                    if not (member.name.startswith(INCLUDE) or member.isdir() and any(prefix.startswith(member.name + "/") for prefix in INCLUDE)) or any(x in path.parts for x in EXCLUDE):
                        continue
                    if not member.isfile() and not member.isdir():
                        raise ValueError('deployment bundle must contain only regular files and directories')
                    member.uid = member.gid = member.mtime = 0
                    member.uname = member.gname = ''
                    # git archive modes depend on the builder's tar.umask setting.
                    member.mode = 0o755 if member.isdir() or member.mode & 0o111 else 0o644
                    target.addfile(member, source.extractfile(member) if member.isfile() else None)
        os.chmod(temporary, 0o644)
        os.link(temporary, destination)
    finally:
        os.unlink(temporary)
    return dict(file=destination.name, sha256=digest(destination), bytes=destination.stat().st_size,
                source_revision=revision)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--source', type=Path, default=ROOT)
    p.add_argument('--revision', required=True)
    p.add_argument('--output', type=Path, required=True)
    args = p.parse_args()
    print(json.dumps(package(args.source, args.revision, args.output), sort_keys=True))


if __name__ == '__main__':
    main()
