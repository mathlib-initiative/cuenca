"""Validate and install the fixed upload destinations and identity of each build host."""
import json
import os
from pathlib import Path
import re
import stat
import tempfile
import time
import urllib.error
from urllib.parse import urlsplit

from host_identity import instance_id, is_instance_id
import servicetls

BUCKET = re.compile(r'[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]\Z')
# A lowercase DNS name; the owner fixes the exact authority of the bucket provider.
HOSTNAME = re.compile(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+\Z')
HOST_POLICY_BYTES = 1 << 20  # go/internal/cacheoutbox.configLimit
CREDENTIAL_FILE = re.compile(r'/config/([A-Za-z0-9][A-Za-z0-9._-]{0,127})\Z')
# The names in the cache service's configuration directory that a credential file never takes: the
# files and mount points of the installation, and the token files of earlier releases
# (controller-token, export-token, hosts), which can still exist on a control node.
RESERVED_CONFIG_NAMES = frozenset({'cache.json', 'cache.next.json', 'export-trust.json', 'identity', 'native-lake-cache',
                                   'controller-token', 'export-token', 'hosts'})

# The cache service's own user and configuration on the control node, and the
# path of the profile catalog in its mount namespace (go/internal/cacheservice Config).
CACHE_USER = 10003
CACHE_CONFIG = Path('/etc/cuenca-cache')
CONTAINER_CATALOG = '/config/native-lake-cache'
# The installed profile catalog of a build host.
CATALOG = Path('/etc/cuenca/native-lake-cache')


def enabled(config):
    value = config.get('native_cache_publisher', False)
    if type(value) is not bool:
        raise ValueError('native_cache_publisher must be a boolean')
    return value


def arguments(config):
    """The host service performs outbox and store operations itself (go/internal/cacheoutbox)."""
    if not enabled(config):
        return []
    return ['--publisher-config', '/config/cache-publisher.json']


def valid_endpoint(raw):
    """An HTTPS authority without user, path, query or fragment."""
    if not isinstance(raw, str):
        return False
    url = urlsplit(raw)
    try:
        port = url.port
    except ValueError:
        return False
    return (url.scheme == 'https' and bool(url.hostname) and not url.username and not url.password
            and not url.query and not url.fragment and url.path in ('', '/')
            and bool(HOSTNAME.fullmatch(url.hostname)) and len(url.hostname) <= 253
            and (port is None or 1 <= port <= 65535))


def credential_secret(path):
    """The secret name for a credential file in the cache service's configuration."""
    match = CREDENTIAL_FILE.fullmatch(path) if isinstance(path, str) else None
    if match is None or match[1] in RESERVED_CONFIG_NAMES:
        raise ValueError('store credentials_file must name a credential under /config')
    return 'bucket-credentials.json' if match[1] == 'credentials.json' else match[1]


def credential_files(service):
    return {entry['credentials_file']: credential_secret(entry['credentials_file'])
            for entry in service['stores'].values()}


def validate_host_config(cfg):
    """Check the fixed destinations and optional identity of a host upload policy."""
    if (not isinstance(cfg, dict)
            or set(cfg) - {'instance_id'} != {'version', 'destinations'}
            or type(cfg['version']) is not int or cfg['version'] != 1):
        raise ValueError('invalid host publisher configuration')
    if 'instance_id' in cfg and not is_instance_id(cfg['instance_id']):
        raise ValueError('invalid fixed host instance identity')
    destinations = cfg['destinations']
    if not isinstance(destinations, list) or not destinations:
        raise ValueError('host publisher needs at least one destination')
    previous = None
    locations = set()
    for entry in destinations:
        if not isinstance(entry, dict) or set(entry) != {'endpoint', 'bucket'}:
            raise ValueError('invalid fixed upload destination')
        if not valid_endpoint(entry['endpoint']):
            raise ValueError('invalid fixed upload authority')
        if not isinstance(entry['bucket'], str) or not BUCKET.fullmatch(entry['bucket']):
            raise ValueError('invalid fixed upload bucket')
        destination = (entry['endpoint'].rstrip('/'), entry['bucket'])
        if previous is not None and previous >= destination:
            raise ValueError('upload destinations must be sorted and distinct')
        endpoint = urlsplit(entry['endpoint'])
        location = (endpoint.hostname.lower(), endpoint.port or 443, entry['bucket'])
        if location in locations:
            raise ValueError('upload destinations must be distinct')
        locations.add(location)
        previous = destination
    # cluster_install.save writes indented JSON followed by a newline.
    # Include the fixed-size installation ID even during operator preflight.
    rendered = dict(cfg, instance_id=cfg.get('instance_id', '0' * 36))
    if len(json.dumps(rendered, indent=2)) + 1 > HOST_POLICY_BYTES:
        raise ValueError('host publisher configuration is too large')
    return cfg


def atomic(path, data, mode=0o600):
    path = Path(path)
    fd, temporary = tempfile.mkstemp(prefix='.' + path.name + '-', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(data)
            os.fchmod(stream.fileno(), mode)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        Path(temporary).unlink(missing_ok=True)


def host_policy(policy, node):
    return validate_host_config(dict(policy, instance_id=instance_id(node)))


def check_payload(payload, config):
    if not enabled(config):
        return
    payload = Path(payload)
    policy = validate_host_config(json.loads((payload/'cache-publisher.json').read_bytes()))
    if policy.get('instance_id') != instance_id(config):
        raise ValueError('publisher policy differs from host instance')
    if not config.get('native_cache_outbox', False):
        raise ValueError('publisher requires the matching native outbox')


def check_growth(payload, installed, config):
    """Peer growth keeps the policy. The outbox code is part of the runtime
    image, which growth already requires to be unchanged."""
    if not enabled(config):
        return
    payload, installed = Path(payload), Path(installed)
    if (installed/'cache-publisher.json').read_bytes() != (payload/'cache-publisher.json').read_bytes():
        raise ValueError('publisher policy changes require a drained full configure')


def locate_probe(url, environment, timeout, identity, receiver):
    """An empty locate: the host API answers {} when its cache outbox works.

    The caller is root on the same machine with the machine's own identity (role admin).
    """
    return servicetls.call(url.rstrip('/') + '/v1/cache-outbox/locate', 'POST',
                           dict(operation='locate', cache_key=environment, items={}),
                           identity=identity, receiver=receiver, service='host', timeout=timeout)


def wait_publisher(url, cache_keys, seconds, identity, receiver):
    """Wait until the host API at url answers an empty locate for each cache key.

    The host runs one publisher operation at a time and answers 503 to another, and a restarted
    host answers late, so a connection error or a 503 is tried again until the deadline. Another
    answer fails at once.
    """
    deadline = time.monotonic() + seconds
    for key in cache_keys:
        while True:
            try:
                answer = locate_probe(url, key, max(.1, min(3, deadline - time.monotonic())), identity, receiver)
                break
            except OSError as error:
                if isinstance(error, urllib.error.HTTPError) and error.code != 503:
                    raise ValueError('the publisher of %s answered: %s' % (url, error)) from None
                if time.monotonic() >= deadline:
                    raise ValueError('the publisher of %s did not answer in %d seconds: %s' % (url, seconds, error)) from None
                time.sleep(.5)
        if answer != {}:
            raise ValueError('the publisher of %s answered an empty locate with other than {}' % url)


def wait_ready(config, table, directory='/etc/cuenca'):
    """Wait until the host API of a publishing host answers a locate for each toolchain of the table.

    The call goes to the host's own address with the machine's identity, as the host service
    gives the role admin only to a caller on the same machine.
    """
    if enabled(config):
        identity = servicetls.identity(Path(directory) / 'identity')
        wait_publisher('https://' + config['overlay_ipv4'] + ':8090', [entry['cache_key'] for entry in table.values()], 30,
                       identity, identity[1].read_text())


def own_catalog(catalog=CATALOG, user=CACHE_USER):
    """Give the installed profile catalog to the cache service, which advances
    its accepted maps. Files stay world-readable for the head's builds.

    The service already owns an earlier catalog and can change it during this
    call, which runs as root. So each file and directory is opened without
    following a link, checked, and changed through its descriptor.
    """
    catalog = Path(catalog)
    if not catalog.is_dir() or catalog.is_symlink():
        return
    for root, directories, files, directory in os.fwalk(catalog, follow_symlinks=False):
        for name in directories:
            if stat.S_ISLNK(os.stat(name, dir_fd=directory, follow_symlinks=False).st_mode):
                raise ValueError('native cache catalog holds a link')
        for name in files:
            try:
                descriptor = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK | os.O_CLOEXEC, dir_fd=directory)
            except OSError as error:
                raise ValueError('native cache catalog holds a file that cannot be opened: %s: %s'
                                 % (Path(root) / name, error.strerror)) from None
            try:
                if not stat.S_ISREG(os.fstat(descriptor).st_mode):
                    raise ValueError('native cache catalog holds a non-regular file: ' + str(Path(root) / name))
                os.fchown(descriptor, user, user)
                os.fchmod(descriptor, 0o644)
            finally:
                os.close(descriptor)
        os.fchown(directory, user, user)
        os.fchmod(directory, 0o755)
