#!/usr/bin/env python3
"""Keep this head's replica of the native Lake cache profile catalog current.

The cache service owns the catalog and serves it on its read gateway
(go/internal/cacheservice server.go profileFile). A head keeps a root-owned
replica at /etc/cuenca/native-lake-cache. The installer places the static part
of each project there: the reader configuration, the external maps and an
initial profile.json. At attempt start, sync only the selected project and key.
During installation, ask the gateway for each project's
profile.json, downloads the maps that the replica lacks, and replaces
profile.json. The new profile may change only the private mappings and the
catalog generation; every other field must equal the installed reader policy.

A stale replica is safe: a build with an older profile compiles more and
publishes nothing wrong. So when the gateway is down or answers garbage, the
replica stays, and the exit status is 0 if the replica is valid. The status is
1 when a project has no valid replica.

    python3 -I profile_sync.py --gateway http://ADDR:PORT --catalog /etc/cuenca/native-lake-cache [--timeout SECONDS]
"""
import argparse
import contextlib
import hashlib
import http.client
import json
import os
from pathlib import Path
import sys
import tempfile
import time
import tomllib
import urllib.error
import urllib.request
from urllib.parse import urlsplit

# python3 -I leaves the script's directory off sys.path. The helpers are beside
# this file, in the root-owned deployment directory.
sys.path.insert(0, str(Path(__file__).resolve().parent))
import catalog_maps  # noqa: E402
import native_cache_config  # noqa: E402
from native_cache_config import (INSTALLED_ROOT, MAX_MAP, MAX_PROFILE, SHA, catalog_entries, checked_data,  # noqa: E402
                                 container_directory, installed_config_names, enabled, external_mappings, private_http, profile_directory,
                                 profile_identity, read_regular, sync_directory, validate_payload, validate_profile,
                                 validate_reader_config)

DEFAULT_TIMEOUT = 30
CHUNK = 1024**2


class Unavailable(Exception):
    """The gateway gave no usable answer."""


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def replica(config):
    """True when this machine keeps a replica of the catalog: every build host with a native catalog does."""
    return enabled(config)


def parse_gateway(value):
    """The gateway origin: http, an RFC 1918 IPv4 address and an explicit port, no path."""
    url = urlsplit(value)
    if not private_http(url) or url.path not in ('', '/') or url.query or url.fragment:
        raise ValueError('the gateway must be http://ADDRESS:PORT with a private RFC 1918 address')
    return 'http://' + url.netloc


def installed(directory, project):
    """The installed profile and reader configuration of one project.

    This is the reader policy that a new profile must keep. The maps are not
    checked here.
    """
    raw = read_regular(directory / 'profile.json', MAX_PROFILE)
    profile = json.loads(raw)
    if not isinstance(profile, dict):
        raise ValueError('native cache profile is not an object')
    validate_profile(profile, profile.get('cache_key'), deployed=True)
    container = container_directory(project, profile['cache_key'])
    if profile_directory(profile) != container:
        raise ValueError('native cache profile belongs to another project')
    # A replica that an earlier release installed can still name config.toml.
    if profile['config'] not in [container + '/' + name for name in installed_config_names(profile)]:
        raise ValueError('native cache config path differs')
    config = checked_data(directory / Path(profile['config']).name, profile['config_sha256'], MAX_PROFILE)
    validate_reader_config(config, profile['service'])
    for mapping in external_mappings(profile):
        validate_reader_config(config, mapping.get('service', profile['service']))
    return raw, profile, config


def reader_policy(profile):
    """Every part of a profile except its private mappings and its catalog generation.

    The control node gives a project a new generation when its catalog starts
    over; the replica takes it with the profile."""
    value = profile_identity(profile)
    value.pop('mappings')
    value.pop('catalog_generation', None)
    value['config'] = profile['config']
    value['external'] = external_mappings(profile)
    return value


def gateway_key(catalog):
    """The gateway origin that the installed reader configurations name.

    The private service of each profile reads artifacts through the gateway.
    All projects must name the same one.
    """
    catalog = Path(catalog)
    origins = set()
    for project in catalog_entries(catalog):
        _, profile, config = installed(catalog / project, project)
        services = tomllib.loads(config.decode())['cache']['service']
        entry = next(item for item in services if item['name'] == profile['service'])
        url = urlsplit(entry['artifactEndpoint'])
        if not private_http(url):
            raise ValueError('the private cache service of ' + project + ' is not a private gateway')
        origins.add('http://' + url.netloc)
    if len(origins) != 1:
        raise ValueError('the native cache projects must name exactly one gateway')
    return origins.pop()


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def opener():
    # No proxy and no redirect: the gateway answers itself.
    return urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())


def fetch(open_url, url, limit, deadline, etag=None):
    """GET url. Give the body, or None for 304 Not Modified.

    The body must not exceed `limit`, and its ETag must be its SHA-256.
    """
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise Unavailable('time limit reached')
    request = urllib.request.Request(url, headers={'If-None-Match': '"%s"' % etag} if etag else {})
    try:
        response = open_url.open(request, timeout=remaining)
    except urllib.error.HTTPError as error:
        error.close()
        if error.code == 304 and etag:
            return None
        raise Unavailable('gateway answered %d' % error.code) from None
    except (OSError, http.client.HTTPException) as error:
        raise Unavailable('gateway unreachable: %s' % (getattr(error, 'reason', None) or error)) from None
    try:
        with response:
            if response.status != 200:
                raise Unavailable('gateway answered %d' % response.status)
            length = response.headers.get('Content-Length')
            if length is not None and (not length.isdigit() or int(length) > limit):
                raise Unavailable('gateway answer exceeds its bound')
            chunks, total = [], 0
            while True:
                if time.monotonic() > deadline:
                    raise Unavailable('time limit reached')
                chunk = response.read(min(CHUNK, limit + 1 - total))
                if not chunk:
                    break
                total += len(chunk)
                if total > limit:
                    raise Unavailable('gateway answer exceeds its bound')
                chunks.append(chunk)
            body = b''.join(chunks)
            if response.headers.get('ETag') != '"%s"' % sha256(body):
                raise Unavailable('gateway answer does not match its ETag')
            return body
    except (OSError, http.client.HTTPException) as error:
        raise Unavailable('gateway read failed: %s' % error) from None


def write_temporary(catalog, data):
    """A new 0644 file with `data` in the catalog root, synced. Its dot name hides it from the catalog."""
    fd, name = tempfile.mkstemp(prefix='.profile-sync-', dir=catalog)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(data)
            stream.flush()
            os.fchmod(stream.fileno(), 0o644)
            os.fsync(stream.fileno())
    except BaseException:
        os.unlink(name)
        raise
    return Path(name)


def add_file(catalog, target, data):
    """Create `target`; link() refuses any existing name, a link included."""
    temporary = write_temporary(catalog, data)
    try:
        os.link(temporary, target)
    finally:
        temporary.unlink(missing_ok=True)


def replace_file(catalog, target, data):
    """Replace `target` atomically. It must be a regular file or absent."""
    if Path(target).is_symlink() or (os.path.lexists(target) and not Path(target).is_file()):
        raise ValueError(Path(target).name + ' is not a regular file')
    temporary = write_temporary(catalog, data)
    try:
        os.replace(temporary, target)
    finally:
        temporary.unlink(missing_ok=True)
    sync_directory(Path(target).parent)


@contextlib.contextmanager
def advance_lock(catalog, project):
    """The lock that the cache service and the baseline tool take (native_cache_config.advance_lock)."""
    with native_cache_config.advance_lock(Path(catalog) / project):
        yield


def update(open_url, origin, catalog, project, raw, profile, deadline):
    """Bring one project to the gateway's profile. Give its SHA-256, or None when it is unchanged."""
    directory = catalog / project
    base = origin + '/profiles/' + profile['cache_key'] + '/' + project + '/'
    body = fetch(open_url, base + 'profile.json', MAX_PROFILE, deadline, etag=sha256(raw))
    if body is None or body == raw:
        return None
    try:
        incoming = json.loads(body)
    except (ValueError, RecursionError):
        raise Unavailable('gateway profile is not JSON') from None
    environment = profile['cache_key']
    try:
        validate_profile(incoming, environment, deployed=True)
    except (ValueError, KeyError, TypeError) as error:
        raise ValueError('gateway profile is not valid: %s' % error) from None
    if reader_policy(incoming) != reader_policy(profile):
        raise ValueError('gateway profile changes the installed reader policy')
    container = container_directory(project, profile['cache_key'])
    for mapping in incoming['mappings']:
        if not isinstance(mapping['sha256'], str) or not SHA.fullmatch(mapping['sha256']):
            raise ValueError('gateway profile names a map without a SHA-256')
        name = mapping['sha256'] + '.jsonl'
        if mapping['path'] != container + '/' + name:
            raise ValueError('gateway profile names a map outside its project')
        target = directory / name
        if os.path.lexists(target):
            checked_data(target, mapping['sha256'], MAX_MAP)
            continue
        data = fetch(open_url, base + name, MAX_MAP, deadline)
        if sha256(data) != mapping['sha256']:
            raise Unavailable('gateway map does not match its name')
        add_file(catalog, target, data)
    sync_directory(directory)
    replace_file(catalog, directory / 'profile.json', body)
    return sha256(body)


def sync_project(open_url, origin, catalog, project, deadline, records=catalog_maps.RECORDS, attempt=None):
    """Sync one project. Give (ok, line); ok is False when no valid replica exists.

    Once the replica has the gateway's profile, the private maps that no
    build can read go (catalog_maps). attempt is the attempt whose start runs
    the sync."""
    with advance_lock(catalog, project):
        ok, line, current = sync_locked(open_url, origin, catalog, project, deadline)
        if not current or catalog_maps.running(Path(catalog).name, attempt, records):
            return ok, line
        try:
            _, profile, _ = installed(catalog / project, project)
            removed = catalog_maps.prune(catalog / project, profile)
        except (OSError, ValueError, KeyError, TypeError) as error:
            return ok, '%s; old maps stay: %s' % (line, error)
        if removed:
            line += '; removed %d old maps' % len(removed)
        return ok, line


def sync_locked(open_url, origin, catalog, project, deadline):
    """sync_project under the advance lock. Give (ok, line, current); current is True when the
    replica has the gateway's profile."""
    directory = catalog / project
    try:
        raw, profile, _ = installed(directory, project)
    except (OSError, ValueError, KeyError, TypeError, RecursionError) as error:
        return False, '%s: no valid replica: installed profile: %s' % (project, error), False
    environment = profile['cache_key']
    try:
        changed = update(open_url, origin, catalog, project, raw, profile, deadline)
    except (Unavailable, OSError, ValueError, KeyError, TypeError) as error:
        reason = str(error)
    else:
        if changed is not None:
            return True, '%s: updated to %s' % (project, changed), True
        reason = None
    # The replica stays. It must be complete.
    try:
        validate_payload(directory, environment, allow_retained=True, project=project)
    except (OSError, ValueError, KeyError) as error:
        return False, '%s: no valid replica: %s%s' % (project, error, '; gateway: ' + reason if reason else ''), False
    if reason is None:
        return True, '%s: unchanged %s' % (project, sha256(raw)), True
    return True, '%s: kept old %s: %s' % (project, sha256(raw), reason), False


def sync_key(origin, catalog, timeout=DEFAULT_TIMEOUT, open_url=None, records=catalog_maps.RECORDS, attempt=None):
    """Sync every project of the catalog. Give (ok, lines)."""
    catalog = Path(catalog)
    deadline = time.monotonic() + timeout
    open_url = open_url or opener()
    try:
        projects = catalog_entries(catalog)
    except (OSError, ValueError) as error:
        return False, ['catalog: %s' % error]
    results = [sync_project(open_url, origin, catalog, project, deadline, records, attempt) for project in projects]
    return all(ok for ok, _ in results), [line for _, line in results]


def key_directories(catalog):
    from contracts import valid_key
    for path in sorted(Path(catalog).iterdir()):
        if path.name.startswith('.'):
            continue
        if not valid_key(path.name) or path.is_symlink() or not path.is_dir():
            raise ValueError('invalid toolchain catalog directory')
        yield path


def gateway(catalog=INSTALLED_ROOT):
    origins = {gateway_key(path) for path in key_directories(catalog)}
    if len(origins) != 1:
        raise ValueError('toolchain catalogs must share one gateway')
    return origins.pop()


def attempt_entry(keys, records, attempt):
    """Select only installed entries. Never form root paths from build-user data."""
    if attempt is None or not catalog_maps.NAME.fullmatch(attempt):
        return None
    try:
        raw = read_regular(Path(records) / attempt / 'record.json', catalog_maps.MAX_RECORD)
        spec = json.loads(raw)['spec']
        for path in keys:
            if path.name == spec['cache_key'] and spec['project'] in catalog_entries(path):
                return path, spec['project']
    except (OSError, ValueError, KeyError, TypeError, RecursionError):
        # Preserve full sync for missing or unreadable records.
        pass
    return None


def sync_catalog(origin, catalog=INSTALLED_ROOT, timeout=DEFAULT_TIMEOUT, open_url=None, records=catalog_maps.RECORDS, attempt=None):
    keys = list(key_directories(catalog))
    # A large catalog can exhaust the gateway deadline before this project.
    selected = attempt_entry(keys, records, attempt)
    if selected is not None:
        path, project = selected
        ok, line = sync_project(open_url or opener(), origin, path, project,
                                time.monotonic() + timeout, records, attempt)
        return ok, [line]
    results = [sync_key(origin, path, timeout, open_url, records, attempt) for path in keys]
    return all(ok for ok, _ in results), [line for _, lines in results for line in lines]


def main(argv=None):
    parser = argparse.ArgumentParser(description='Keep the native Lake cache profile replica current.')
    parser.add_argument('--gateway', required=True, help='the cache service read gateway, http://ADDRESS:PORT')
    parser.add_argument('--catalog', required=True, type=Path, help='the replica, for example ' + str(INSTALLED_ROOT))
    parser.add_argument('--timeout', type=float, default=DEFAULT_TIMEOUT, help='time limit of the whole run in seconds')
    parser.add_argument('--attempt', help='the attempt whose start runs the sync; it loads the profile after the sync')
    options = parser.parse_args(argv)
    if options.attempt is not None and not catalog_maps.NAME.fullmatch(options.attempt):
        parser.error('invalid attempt name')
    try:
        origin = parse_gateway(options.gateway)
    except ValueError as error:
        parser.error(str(error))
    if not 0 < options.timeout <= 3600:
        parser.error('the timeout must be between 0 and 3600 seconds')
    if os.geteuid() != 0:
        print('profile sync requires root', file=sys.stderr)
        return 1
    ok, lines = sync_catalog(origin, options.catalog.absolute(), options.timeout, attempt=options.attempt)
    for line in lines:
        print(line, flush=True)
    return 0 if ok else 1


if __name__ == '__main__':
    sys.exit(main())
