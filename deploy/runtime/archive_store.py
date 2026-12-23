#!/usr/bin/env python3
"""Keep a verified runtime archive in a private S3-compatible bucket for a fresh deployment.

Run it with the pinned storage SDK on an operator host. It does not load Docker
images, install services or change the native cache.
"""
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT/'host'))
from storage_access import load_config, sdk_client

MAX_ARCHIVE = 4 * 1024**3
CHUNK = 1024**2


def descriptor(release):
    digest, size = release.get('archive_sha256'), release.get('archive_bytes')
    if (not isinstance(digest, str) or not re.fullmatch('[a-f0-9]{64}', digest)
            or type(size) is not int or not 0 < size <= MAX_ARCHIVE):
        raise ValueError('release must pin a runtime archive of at most 4 GiB')
    filename = release.get('archive_file', 'runtime.tar.gz')
    if filename not in ('runtime.tar.gz', 'runtime.tar'):
        raise ValueError('release archive filename is unsupported')
    return digest, size, 'releases/runtime/'+digest+'/'+filename


def check_stream(stream, digest, size, target=None, content_md5=False):
    sha = hashlib.sha256(); md5 = hashlib.md5() if content_md5 else None; total = 0
    while chunk := stream.read(min(CHUNK, size+1-total)):
        total += len(chunk)
        if total > size: raise ValueError('runtime archive exceeds its pinned size')
        sha.update(chunk)
        if md5 is not None: md5.update(chunk)
        if target is not None: target.write(chunk)
    if total != size or sha.hexdigest() != digest:
        raise ValueError('runtime archive differs from the pinned release')
    return md5.digest() if md5 is not None else None


def fetch(s3, bucket, key, digest, size, target=None):
    response = s3.get_object(Bucket=bucket, Key=key)
    stream = response['Body']
    try:
        if response.get('ContentLength') != size:
            raise ValueError('stored runtime archive size differs')
        check_stream(stream, digest, size, target)
    finally:
        stream.close()


def publish(s3, bucket, release, archive):
    digest, size, key = descriptor(release)
    fd = os.open(archive, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, 'rb') as stream:
        before = os.fstat(stream.fileno())
        if not stat.S_ISREG(before.st_mode) or before.st_size != size:
            raise ValueError('runtime archive is not a pinned regular file')
        md5 = check_stream(stream, digest, size, content_md5=True)
        stream.seek(0)
        try:
            # Conditional creation also makes an interrupted upload safe to retry.
            s3.put_object(Bucket=bucket, Key=key, Body=stream, ContentLength=size,
                          ContentMD5=base64.b64encode(md5).decode(), IfNoneMatch='*',
                          ContentType='application/gzip' if key.endswith('.gz') else 'application/x-tar',
                          Metadata={'sha256':digest})
        except Exception as error:
            if getattr(error, 'response', {}).get('ResponseMetadata', {}).get('HTTPStatusCode') != 412:
                raise
        after = os.fstat(stream.fileno())
        if (after.st_size, after.st_mtime_ns) != (before.st_size, before.st_mtime_ns):
            raise ValueError('runtime archive changed during upload')
    # Metadata and ETags are not a substitute for a complete SHA-256 readback.
    fetch(s3, bucket, key, digest, size)
    return dict(version=1, bucket=bucket, key=key, sha256=digest, bytes=size, verified=True)


def restore(s3, bucket, release, destination):
    digest, size, key = descriptor(release)
    destination = Path(destination)
    if destination.exists() or destination.is_symlink():
        raise FileExistsError('restore needs a new archive path')
    fd, name = tempfile.mkstemp(prefix='.runtime-', dir=destination.parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            fetch(s3, bucket, key, digest, size, stream)
            stream.flush(); os.fsync(stream.fileno())
        # Atomic no-clobber publication, including a concurrent restoration.
        os.link(name, destination)
        parent = os.open(destination.parent, os.O_RDONLY)
        try: os.fsync(parent)
        finally: os.close(parent)
    finally:
        Path(name).unlink(missing_ok=True)
    return dict(version=1, bucket=bucket, key=key, sha256=digest, bytes=size, verified=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--config', required=True, type=Path)
    parser.add_argument('--release', required=True, type=Path)
    parser.add_argument('operation', choices=('publish','restore'))
    parser.add_argument('archive', type=Path)
    args = parser.parse_args()
    config = load_config(args.config)
    release = json.loads(args.release.read_bytes())
    operation = publish if args.operation == 'publish' else restore
    receipt = operation(sdk_client(config), config['bucket'], release, args.archive)
    print(json.dumps(receipt, sort_keys=True))


if __name__ == '__main__':
    try: main()
    except Exception:
        # SDK exceptions may contain signed URLs or credential-bearing headers.
        print('runtime archive operation failed; no verified receipt was produced', file=sys.stderr)
        sys.exit(1)
