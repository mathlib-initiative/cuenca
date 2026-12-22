"""Deployment policy of the cache service and the hosts' upload capabilities.

The operator's cache service configuration (cache-service.json of the cluster
directory) names the read gateway listener, named object stores and one object scope per
native project. It holds no secret. Each host receives only its upload policy
(cache-publisher.json): the destinations and its own
installation identity. The Go cache service (go/cmd/cuenca-cache) holds the
bucket credential. A host holds no credential of the cache: the cache service
calls its cache outbox routes with its own certificate (role cache).
"""
import ipaddress
import json
import os
from pathlib import Path
import re
import stat
import tempfile
import time
import urllib.error
from urllib.parse import urlsplit

from contracts import listener_port
from host_identity import instance_id, is_instance_id
import servicetls

SHA = re.compile(r'[a-f0-9]{64}\Z')
PROJECT = re.compile(r'[a-z0-9][a-z0-9-]{0,63}\Z')
SCOPE = re.compile(r'[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*\Z')
REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9][A-Za-z0-9_.-]*\Z')
BUCKET = re.compile(r'[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]\Z')
# A lowercase DNS name; the owner fixes the exact authority of the bucket provider.
HOSTNAME = re.compile(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+\Z')
HOST_POLICY_BYTES = 1 << 20  # go/internal/cacheoutbox.configLimit
SERVICE_FIELDS = {'listen', 'allow_cidr', 'stores', 'build_records_store', 'projects'}
PROJECT_FIELDS = {'store', 'scope', 'revision_maps', 'platform_independent'}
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


def valid_scope(scope):
    return (isinstance(scope, str) and len(scope) <= 200 and bool(SCOPE.fullmatch(scope))
            and not {'.', '..'} & set(scope.split('/')))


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


def validate_service(value):
    """The operator's cache service configuration; it holds no secret."""
    if not isinstance(value, dict) or set(value) != SERVICE_FIELDS:
        raise ValueError('cache service configuration fields: listen, allow_cidr, stores, build_records_store, projects')
    try:
        address, _, port = value['listen'].rpartition(':')
        listen = ipaddress.IPv4Address(address)
        network = ipaddress.IPv4Network(value['allow_cidr'])
    except (AttributeError, ValueError):
        raise ValueError('the read gateway listens on a private IPv4 address and port inside allow_cidr') from None
    if (not listen.is_private or listen not in network or not listener_port(port, "read gateway")
            or not any(network.subnet_of(ipaddress.IPv4Network(n)) for n in ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16'))):
        raise ValueError('the read gateway listens on a private IPv4 address and port inside allow_cidr')
    stores = value['stores']
    if not isinstance(stores, dict) or not stores:
        raise ValueError('cache stores must name at least one destination')
    destinations = set()
    for name, store in stores.items():
        if (not isinstance(name, str) or not PROJECT.fullmatch(name) or not isinstance(store, dict)
                or set(store) - {'public'} != {'endpoint', 'bucket', 'credentials_file'}):
            raise ValueError('a cache store needs endpoint, bucket and credentials_file; public is optional')
        if not valid_endpoint(store['endpoint']):
            raise ValueError('the bucket endpoint must be an HTTPS authority without path, query or user')
        if not isinstance(store['bucket'], str) or not BUCKET.fullmatch(store['bucket']):
            raise ValueError('invalid cache bucket')
        credential_secret(store['credentials_file'])
        if type(store.get('public', False)) is not bool:
            raise ValueError('store public must be a boolean')
        endpoint = urlsplit(store['endpoint'])
        location = (endpoint.hostname.lower(), endpoint.port or 443, store['bucket'])
        if location in destinations:
            raise ValueError('cache store destinations must be distinct')
        destinations.add(location)
    records = value['build_records_store']
    if not isinstance(records, str) or records not in stores or stores[records].get('public', False):
        raise ValueError('build_records_store must name a private cache store')
    projects = value['projects']
    if not isinstance(projects, dict) or not projects:
        raise ValueError('cache projects must name at least one controller project')
    scopes = {}
    for name, entry in projects.items():
        if (not isinstance(name, str) or not PROJECT.fullmatch(name) or not isinstance(entry, dict)
                or set(entry) != PROJECT_FIELDS):
            raise ValueError('a cache project has exactly store, scope, revision_maps and platform_independent')
        if not isinstance(entry['store'], str) or entry['store'] not in stores:
            raise ValueError('cache project store must name a configured store')
        if stores[entry['store']].get('public', False) and entry['revision_maps'] is not True:
            raise ValueError('a public cache store requires revision_maps')
        if not valid_scope(entry['scope']):
            raise ValueError('invalid cache project scope')
        if scopes.setdefault(entry['scope'].lower(), entry) != entry:
            raise ValueError('projects sharing a repository need identical scope, store and revision settings')
        revision = entry['revision_maps']
        if type(revision) is not bool or type(entry['platform_independent']) is not bool:
            raise ValueError('revision_maps and platform_independent are booleans')
        if revision and not REPOSITORY.fullmatch(entry['scope']):
            raise ValueError('revision maps need the OWNER/REPO scope')
        if entry['platform_independent'] and not revision:
            raise ValueError('platform_independent applies only to revision maps')
    return value


def credential_secret(path):
    """The secret name for a credential file in the cache service's configuration."""
    match = CREDENTIAL_FILE.fullmatch(path) if isinstance(path, str) else None
    if match is None or match[1] in RESERVED_CONFIG_NAMES:
        raise ValueError('store credentials_file must name a credential under /config')
    return 'bucket-credentials.json' if match[1] == 'credentials.json' else match[1]


def credential_files(service):
    return {entry['credentials_file']: credential_secret(entry['credentials_file'])
            for entry in service['stores'].values()}


def host_fields(service):
    """The configured upload destinations shared by every host."""
    destinations = {(store['endpoint'].rstrip('/'), store['bucket']) for store in service['stores'].values()}
    return dict(destinations=[dict(endpoint=endpoint, bucket=bucket) for endpoint, bucket in sorted(destinations)])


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


def operator_policy(service):
    """The host upload policy of the operator's validated cache service configuration."""
    return validate_host_config(dict(host_fields(service), version=1))


def check_projects(service, projects):
    """The cache service projects must be exactly the native controller projects."""
    if set(service['projects']) != set(projects):
        raise ValueError('cache service projects differ from the native controller projects: '
                         + ', '.join(sorted(set(service['projects']) ^ set(projects))))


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
