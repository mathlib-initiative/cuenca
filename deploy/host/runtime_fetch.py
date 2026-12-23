#!/usr/bin/env python3
"""Load the pinned runtime image on this host from a public HTTPS release archive.

The operator runs this program over SSH as one self-contained program with a JSON
request on stdin: the release's image ID, architecture, archive URL, SHA-256 and
size. The host downloads the archive itself, so the operator needs no local copy.

- An image that is already loaded with the pinned identity needs no download.
- The URL must be HTTPS without credentials; a redirect or any other status fails.
- The download is bounded by the pinned size and hashed once while it streams.
- Docker loads only a verified archive; the loaded image identity is checked after.
- The verified archive is removed after a successful load. A failed download
  leaves no partial file.
"""
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

MAX_ARCHIVE = 16 * 1024**3
MAX_INPUT = 16384
CHUNK = 1024**2
SHA = re.compile(r'[a-f0-9]{64}\Z')
IMAGE = re.compile(r'sha256:[a-f0-9]{64}\Z')
FIELDS = {'version', 'image', 'architecture', 'url', 'sha256', 'bytes', 'seconds'}


def validate(request):
    if not isinstance(request, dict) or set(request) != FIELDS or request['version'] != 1 or type(request['version']) is not int:
        raise ValueError('invalid runtime fetch request')
    if (not isinstance(request['image'], str) or not IMAGE.fullmatch(request['image'])
            or request['architecture'] not in ('amd64', 'arm64')
            or not isinstance(request['sha256'], str) or not SHA.fullmatch(request['sha256'])
            or type(request['bytes']) is not int or not 0 < request['bytes'] <= MAX_ARCHIVE
            or type(request['seconds']) is not int or not 60 <= request['seconds'] <= 14400):
        raise ValueError('invalid runtime fetch pins')
    return check_url(request['url'])


def check_url(url):
    if not isinstance(url, str) or len(url) > 8192 or any(ord(char) < 33 or ord(char) > 126 for char in url):
        raise ValueError('runtime archive URL must be printable ASCII without spaces')
    parsed = urlsplit(url)
    if (parsed.scheme != 'https' or not parsed.hostname or parsed.username or parsed.password
            or parsed.fragment or not parsed.path.startswith('/')):
        raise ValueError('runtime archive URL must be HTTPS without credentials or fragment')
    parsed.port  # A malformed port raises ValueError here.
    return parsed


def download(request, url, target, remaining, connection=http.client.HTTPSConnection):
    """Stream the archive into `target`, hashing as it arrives; refuse redirects and other sizes."""
    conn = connection(url.hostname, url.port or 443, timeout=min(30, remaining()))
    try:
        # HTTPSConnection verifies the certificate and never follows a redirect or a proxy setting.
        conn.request('GET', url.path + ('?' + url.query if url.query else ''),
                     headers={'Accept-Encoding': 'identity', 'User-Agent': 'cuenca-runtime-fetch/1'})
        response = conn.getresponse()
        if response.status != 200:
            raise ValueError('runtime archive response status %d; redirects are not followed' % response.status)
        if response.getheader('Content-Length') != str(request['bytes']):
            raise ValueError('runtime archive size differs from the release')
        if response.getheader('Content-Encoding') not in (None, 'identity') or response.getheader('Transfer-Encoding') is not None:
            raise ValueError('runtime archive encoding differs')
        total, digest = 0, hashlib.sha256()
        while True:
            left = remaining()
            if conn.sock is not None:
                conn.sock.settimeout(min(30, left))
            data = response.read(min(CHUNK, request['bytes'] + 1 - total))
            if not data:
                break
            total += len(data)
            if total > request['bytes']:
                raise ValueError('runtime archive exceeds the pinned size')
            digest.update(data)
            target.write(data)
        if total != request['bytes'] or digest.hexdigest() != request['sha256']:
            raise ValueError('runtime archive checksum differs from the release')
    finally:
        conn.close()


def loaded(request, runner, remaining):
    result = runner(['docker', 'image', 'inspect', '--format', '{{.Id}} {{.Architecture}}', request['image']],
                    stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=remaining())
    if result.returncode != 0:
        return False
    if result.stdout.decode().strip() != request['image'] + ' ' + request['architecture']:
        raise ValueError('loaded runtime image identity differs')
    return True


def check_store(status):
    if not isinstance(status, list) or any(not isinstance(row, list) or len(row) != 2 for row in status):
        raise ValueError('Docker image store information is invalid')
    if ['driver-type', 'io.containerd.snapshotter.v1'] in status:
        raise ValueError('Cuenca requires the classic Docker image store; the host owner must select '
                         'features.containerd-snapshotter=false and restart Docker before installation')


def fetch(request, directory=Path('/var/tmp'), runner=subprocess.run, connection=http.client.HTTPSConnection):
    url = validate(request)
    actual = {'x86_64': 'amd64', 'aarch64': 'arm64'}.get(platform.machine())
    if platform.system() != 'Linux' or actual != request['architecture']:
        raise ValueError('runtime architecture differs from this host')
    directory = Path(directory)
    if directory.resolve() != directory or not directory.is_dir():
        raise ValueError('runtime directory is redirected')
    deadline = time.monotonic() + request['seconds']

    def remaining():
        left = deadline - time.monotonic()
        if left <= 0:
            raise TimeoutError('runtime fetch deadline exceeded')
        return left

    status = json.loads(runner(['docker', 'info', '--format', '{{json .DriverStatus}}'],
                              check=True, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              timeout=remaining()).stdout)
    check_store(status)

    receipt = dict(version=1, verified=True, image=request['image'], architecture=request['architecture'],
                   sha256=request['sha256'], bytes=request['bytes'])
    lockfd = os.open(directory / ('.cuenca-runtime-' + request['sha256'] + '.lock'),
                     os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
    try:
        fcntl.flock(lockfd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if loaded(request, runner, remaining):
            return dict(receipt, downloaded=False)
        fd, name = tempfile.mkstemp(prefix='.cuenca-runtime-fetch-', dir=directory)
        try:
            with os.fdopen(fd, 'wb') as stream:
                download(request, url, stream, remaining, connection)
                stream.flush()
                os.fsync(stream.fileno())
            runner(['docker', 'load', '-i', name], check=True, stdout=subprocess.DEVNULL,
                   stderr=subprocess.DEVNULL, timeout=remaining())
        finally:
            Path(name).unlink(missing_ok=True)
        if not loaded(request, runner, remaining):
            raise ValueError('the verified runtime archive did not load the pinned image')
        return dict(receipt, downloaded=True)
    finally:
        os.close(lockfd)


def main():
    try:
        if os.geteuid() != 0:
            raise ValueError('runtime fetch requires root')
        data = sys.stdin.buffer.read(MAX_INPUT + 1)
        if len(data) > MAX_INPUT:
            raise ValueError('runtime fetch request exceeds bound')
        print(json.dumps(fetch(json.loads(data)), sort_keys=True))
    except Exception as exc:
        print('runtime fetch failed: ' + str(exc)[:300], file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
