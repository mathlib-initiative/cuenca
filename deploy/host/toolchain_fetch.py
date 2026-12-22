"""Validate and unpack the cluster's immutable Lean archives.

The build user unpacks them into the software folder (software.py).
"""
import filecmp
import hashlib
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
import urllib.request
from urllib.parse import urlsplit

from contracts import SOFTWARE, valid_key

ROOT = SOFTWARE / 'toolchains'
SHA = re.compile(r'[a-f0-9]{64}\Z')
PIN = re.compile(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+\Z')
FRONTEND = re.compile(r'[a-z][a-z0-9-]{0,62}')
TOOLS = ('lean', 'lake', 'leanir', 'leantar', 'clang', 'llvm-ar', 'leanc', 'cuenca-build-driver')


def key(pin):
    return pin.replace('/', '--').replace(':', '---')


def validate(value):
    if not isinstance(value, dict) or set(value) != {'version', 'toolchains'} or value['version'] != 1:
        raise ValueError('toolchains.json requires version 1 and toolchains')
    if not isinstance(value['toolchains'], dict) or not value['toolchains']:
        raise ValueError('the cluster needs at least one toolchain')
    keys = set()
    for pin, arches in value['toolchains'].items():
        if not isinstance(pin, str) or not PIN.fullmatch(pin) or not isinstance(arches, dict) or not arches:
            raise ValueError('invalid toolchain pin or architectures')
        for arch, archive in arches.items():
            cache_key = key(pin) + '_' + arch
            if arch not in ('amd64', 'arm64') or not valid_key(cache_key) or cache_key in keys:
                raise ValueError('invalid or duplicate toolchain cache key')
            keys.add(cache_key)
            if not isinstance(archive, dict) or set(archive) != {'url', 'sha256', 'bytes', 'source_commit'}:
                raise ValueError('toolchain archives require url, sha256, bytes and source_commit')
            url = urlsplit(archive['url'])
            if url.scheme != 'https' or not url.hostname or url.username or url.password or url.query or url.fragment:
                raise ValueError('toolchain URL must use HTTPS without credentials, query or fragment')
            if not isinstance(archive['sha256'], str) or not SHA.fullmatch(archive['sha256']):
                raise ValueError('invalid toolchain archive digest')
            if type(archive['bytes']) is not int or not 0 < archive['bytes'] <= 4 * 1024**3:
                raise ValueError('invalid toolchain archive size')
            if not isinstance(archive['source_commit'], str) or not re.fullmatch(r'[a-f0-9]{40}', archive['source_commit']):
                raise ValueError('invalid toolchain source commit')
    return value


def select(value, arch, host=False, root=ROOT):
    validate(value)
    table, archives = {}, {}
    for pin, arches in value['toolchains'].items():
        if arch not in arches:
            raise ValueError('toolchain %s lacks architecture %s' % (pin, arch))
        archive = arches[arch]
        table[pin] = dict(cache_key=key(pin) + '_' + arch, sha256=archive['sha256'])
        if host:
            table[pin]['directory'] = str(root / archive['sha256'])
        archives[pin] = archive
    return table, archives


def capabilities(directory):
    """Check every driver installation before publishing the bundle."""
    roots = sorted(directory.iterdir())
    if directory.is_symlink() or directory / 'default' not in roots:
        raise ValueError('toolchain needs a default driver')
    for root in roots:
        if not FRONTEND.fullmatch(root.name) or root.is_symlink() or not root.is_dir():
            raise ValueError('invalid driver directory')
        marker = root / 'share/cuenca/driver-v1'
        if (any((root / part).is_symlink() for part in ('share', 'share/cuenca', 'bin'))
                or marker.is_symlink() or not marker.is_file() or marker.read_bytes() != b'1\n'):
            raise ValueError('invalid driver-v1 marker')
        required = ['bin/' + name for name in TOOLS]
        if root.name == 'default':
            required.extend('libexec/cuenca-lake/' + name for name in ('lean', 'leanir', 'leantar'))
        for name in required:
            path = root / name
            if (not path.is_file() or not os.access(path, os.X_OK)
                    or not path.resolve().is_relative_to(root.resolve())
                    or (name == 'bin/cuenca-build-driver' and path.is_symlink())):
                raise ValueError('invalid driver tool ' + name)
    # These installations share the native mapping namespace for this pin.
    compiler = directory / 'default/bin/lean'
    for root in roots:
        other = root / 'bin/lean'
        if not compiler.samefile(other) and not filecmp.cmp(compiler, other, shallow=False):
            raise ValueError('different Lean compilers in driver bundle')
    return roots


def install(value, arch, root=ROOT):
    """Publish each verified directory atomically; return the host table of the set."""
    table, archives = select(value, arch, host=True, root=root)
    root.mkdir(parents=True, exist_ok=True)
    if root.is_symlink() or root.resolve() != root.absolute():
        raise ValueError('toolchain directory is redirected')
    for pin, entry in table.items():
        destination = Path(entry['directory'])
        if destination.exists():
            if destination.is_symlink() or not destination.is_dir():
                raise ValueError('installed toolchain directory is redirected or invalid')
            capabilities(destination)
            continue
        with tempfile.TemporaryDirectory(prefix='.fetch-', dir=root) as temp:
            stage = Path(temp)
            archive = stage / 'archive.tar.zst'
            digest = hashlib.sha256()
            total = 0
            with urllib.request.urlopen(urllib.request.Request(archives[pin]['url'], headers={'User-Agent': 'cuenca-toolchain-fetch/1'}), timeout=120) as response, archive.open('xb') as stream:
                while block := response.read(1024 * 1024):
                    total += len(block)
                    if total > archives[pin]['bytes']:
                        raise ValueError('toolchain archive exceeds its pinned size')
                    stream.write(block)
                    digest.update(block)
            if total != archives[pin]['bytes'] or digest.hexdigest() != entry['sha256']:
                raise ValueError('toolchain archive size or digest differs')
            unpacked = stage / 'unpacked'
            unpacked.mkdir()
            # The archive is operator-pinned; the data filter also confines links and paths.
            with tempfile.TemporaryFile(dir=stage) as raw:
                subprocess.run(['zstd', '-d', '-c', str(archive)], stdout=raw, check=True, timeout=300)
                raw.seek(0)
                with tarfile.open(fileobj=raw) as tar:
                    members = tar.getmembers()
                    if any(not parts or parts[0] != 'lean' or '..' in parts or
                           (len(parts) > 1 and not FRONTEND.fullmatch(parts[1]))
                           for parts in (Path(m.name).parts for m in members)):
                        raise ValueError('toolchain archive must have one lean/ root')
                    tar.extractall(unpacked, members=members, filter='data')
            directory = unpacked / 'lean'
            capabilities(directory)
            for base, dirs, files in os.walk(directory):
                for path in [Path(base), *(Path(base) / name for name in files)]:
                    if not path.is_symlink():
                        path.chmod(path.stat().st_mode & ~0o6022)
            directory.chmod(0o755)
            directory.rename(destination)
    return table
