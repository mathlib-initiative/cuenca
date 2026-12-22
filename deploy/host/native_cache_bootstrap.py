#!/usr/bin/env python3
"""Seed an environment's native Lake artifacts from trusted local RH downloads.

This program imports no mappings, sends no network requests and hashes no
artifacts; it checks only the hashes of the pinned metadata. The operator must
explicitly accept that the downloads were verified and that they are compatible
with the runtime. Missing archives remain cache misses. The program needs Linux
reflinks and fails without them; it makes no full copy.
"""
import argparse
from contextlib import contextmanager
import fcntl
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import stat
import tempfile


SHA = re.compile(r'[0-9a-f]{64}\Z')
HASH = re.compile(r'[0-9a-f]{16}\Z')
ARTIFACT = re.compile(r'[0-9a-f]{16}\.ltar\Z')
MODULE = re.compile(r"[\w']+(?:\.[\w']+)*\Z")
METADATA_LIMIT = 128 * 1024**2
FICLONE = 0x40049409


def real_path(value):
    path = Path(value)
    if not path.is_absolute() or str(path) != str(value) or '..' in path.parts:
        raise ValueError('paths must be absolute and normalized')
    for ancestor in (*reversed(path.parents), path):
        if ancestor.is_symlink():
            raise ValueError('path contains a symlink: ' + str(ancestor))
    return path


def regular_fd(path, flags=os.O_RDONLY):
    fd = os.open(path, flags | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_NONBLOCK, 0o600)
    if not stat.S_ISREG(os.fstat(fd).st_mode):
        os.close(fd)
        raise ValueError('not a regular file: ' + str(path))
    return fd


def pinned_bytes(path, expected):
    if not isinstance(expected, str) or not SHA.fullmatch(expected):
        raise ValueError('invalid metadata SHA256')
    with os.fdopen(regular_fd(real_path(path)), 'rb') as stream:
        data = stream.read(METADATA_LIMIT + 1)
    if len(data) > METADATA_LIMIT or hashlib.sha256(data).hexdigest() != expected:
        raise ValueError('metadata digest or size mismatch: ' + str(path))
    return data


def checked_artifacts(map_file, map_sha256, manifest_file, manifest_sha256, toolchain):
    """Check the RH map against its manifest without reading archive bytes."""
    lines = pinned_bytes(map_file, map_sha256).splitlines()
    if not lines or json.loads(lines[0]) != '2026-03-17':
        raise ValueError('unsupported native Lake map')
    mappings = {}
    for line in lines[1:]:
        row = json.loads(line)
        if (not isinstance(row, list) or len(row) != 2
                or not isinstance(row[0], str) or not HASH.fullmatch(row[0])
                or not isinstance(row[1], str) or not ARTIFACT.fullmatch(row[1])
                or row[0] in mappings):
            raise ValueError('invalid or duplicate native map row')
        mappings[row[0]] = row[1]
    compressed = pinned_bytes(manifest_file, manifest_sha256)
    with gzip.GzipFile(fileobj=io.BytesIO(compressed)) as stream:
        plain = stream.read(METADATA_LIMIT + 1)
    if len(plain) > METADATA_LIMIT:
        raise ValueError('manifest exceeds size limit')
    lines = plain.splitlines()
    if not lines:
        raise ValueError('empty manifest')
    header = json.loads(lines[0])
    if (not isinstance(header, dict) or header.get('toolchain') != toolchain
            or header.get('map_sha256') != map_sha256
            or type(header.get('modules')) is not int
            or header['modules'] != len(lines) - 1 or header['modules'] != len(mappings)):
        raise ValueError('manifest does not match map/toolchain')
    modules, inputs, artifacts = set(), set(), {}
    for line in lines[1:]:
        row = json.loads(line)
        if not isinstance(row, list) or len(row) != 4 or not all(isinstance(x, str) for x in row):
            raise ValueError('invalid manifest row')
        module, input_hash, artifact, checksum = row
        if (not MODULE.fullmatch(module) or not HASH.fullmatch(input_hash)
                or not ARTIFACT.fullmatch(artifact) or not SHA.fullmatch(checksum)
                or module in modules or input_hash in inputs
                or mappings.get(input_hash) != artifact
                or artifact in artifacts and artifacts[artifact] != checksum):
            raise ValueError('invalid or inconsistent manifest row')
        modules.add(module)
        inputs.add(input_hash)
        artifacts[artifact] = checksum
    return artifacts


def owned_directory(path, uid, gid):
    # The installer owns parent creation and grants the build user traversal.
    # Do not create root-only intermediate directories or chown arbitrary parents.
    if not path.parent.is_dir():
        raise ValueError('cache parent directory must already exist: ' + str(path.parent))
    path.mkdir(mode=0o700, exist_ok=True)
    real_path(path)
    if not path.is_dir():
        raise ValueError('not a directory: ' + str(path))
    os.chown(path, uid, gid)


@contextmanager
def cache_lock(directory, uid, gid):
    fd = regular_fd(directory / 'cuenca.lock', os.O_RDWR | os.O_CREAT)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        os.fchown(fd, uid, gid)
        yield
    finally:
        os.close(fd)


def sync_directory(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def file_stamp(info):
    return info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns


def clone_archive(source, destination, uid, gid):
    """Publish one complete reflink; never link mutations back to the downloads."""
    try:
        source_fd = regular_fd(source)
    except FileNotFoundError:
        return False
    temporary = None
    try:
        before = os.fstat(source_fd)
        fd, temporary = tempfile.mkstemp(prefix='.bootstrap-', dir=destination.parent)
        with os.fdopen(fd, 'wb') as stream:
            # Fail explicitly on cross-filesystem or unsupported reflinks.
            fcntl.ioctl(stream.fileno(), FICLONE, source_fd)
            if file_stamp(os.fstat(source_fd)) != file_stamp(before):
                raise ValueError('download changed during reflink: ' + str(source))
            if os.fstat(stream.fileno()).st_size != before.st_size:
                raise ValueError('reflink size differs from download')
            os.fchmod(stream.fileno(), 0o444)
            os.fchown(stream.fileno(), uid, gid)
            os.fsync(stream.fileno())
        os.replace(temporary, destination)
        return True
    finally:
        os.close(source_fd)
        if temporary is not None:
            Path(temporary).unlink(missing_ok=True)


def atomic_receipt(path, value, uid, gid):
    fd, temporary = tempfile.mkstemp(prefix='.bootstrap-receipt-', dir=path.parent)
    try:
        with os.fdopen(fd, 'w') as stream:
            json.dump(value, stream, sort_keys=True)
            stream.write('\n')
            stream.flush()
            os.fchown(stream.fileno(), uid, gid)
            os.fsync(stream.fileno())
        os.replace(temporary, path)
        sync_directory(path.parent)
    finally:
        Path(temporary).unlink(missing_ok=True)


def bootstrap(*, artifact_directory, cache_directory, cache_key, map_file,
              map_sha256, manifest_file, manifest_sha256, toolchain,
              trust_verified_downloads=False, uid=10001, gid=10001):
    if not trust_verified_downloads:
        raise ValueError('explicit trust in previously verified downloads is required')
    from contracts import valid_key
    if not valid_key(cache_key):
        raise ValueError('invalid environment ID')
    source, cache = real_path(artifact_directory), real_path(cache_directory)
    if cache.name != cache_key:
        raise ValueError('cache directory must end with its environment ID')
    if not cache.parent.is_dir():
        raise ValueError('cache parent directory must already exist: ' + str(cache.parent))
    if not source.is_dir() or source == cache or source in cache.parents or cache in source.parents:
        raise ValueError('download and destination directories must be separate')
    if not isinstance(toolchain, str) or not toolchain or type(uid) is not int or type(gid) is not int or min(uid, gid) < 0:
        raise ValueError('invalid toolchain or owner')
    artifacts = checked_artifacts(map_file, map_sha256, manifest_file, manifest_sha256, toolchain)
    owned_directory(cache, uid, gid)
    with cache_lock(cache, uid, gid):
        destination = cache / 'artifacts'
        real_path(destination)
        owned_directory(destination, uid, gid)
        counts = {'selected': len(artifacts), 'cloned': 0, 'existing': 0, 'missing': 0}
        for name in artifacts:
            target = destination / name
            try:
                existing = target.lstat()
            except FileNotFoundError:
                existing = None
            if existing is not None:
                if not stat.S_ISREG(existing.st_mode):
                    raise ValueError('existing artifact is not a regular file: ' + name)
                counts['existing'] += 1
            elif clone_archive(source / name, target, uid, gid):
                counts['cloned'] += 1
            else:
                counts['missing'] += 1
        sync_directory(destination)
        receipt = {'version': 1, 'cache_key': cache_key, 'toolchain': toolchain,
                   'map_sha256': map_sha256, 'manifest_sha256': manifest_sha256,
                   'artifact_directory': str(source), 'cache_directory': str(cache),
                   'trust': 'operator-accepted-previously-verified-downloads-and-runtime-compatibility',
                   'artifact_contents_rehashed': False, 'method': 'linux-ficlone', **counts}
        atomic_receipt(cache / ('bootstrap-' + manifest_sha256 + '.json'), receipt, uid, gid)
        return receipt


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('artifact-directory', 'cache-directory', 'cache-key', 'map-file',
                 'map-sha256', 'manifest-file', 'manifest-sha256', 'toolchain'):
        parser.add_argument('--' + name, required=True)
    parser.add_argument('--trust-verified-downloads', action='store_true', required=True,
                        help='accept previous verification and compatibility with this runtime')
    parser.add_argument('--uid', type=int, default=10001)
    parser.add_argument('--gid', type=int, default=10001)
    print(json.dumps(bootstrap(**vars(parser.parse_args())), sort_keys=True))


if __name__ == '__main__':
    main()
