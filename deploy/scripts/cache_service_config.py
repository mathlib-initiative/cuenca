"""Validate the operator's cache-service.json and derive the hosts' upload policy."""
import ipaddress
import re
from urllib.parse import urlsplit

from contracts import listener_port
from publisher_config import BUCKET, credential_secret, valid_endpoint, validate_host_config
from storage_access import signing_region

PROJECT = re.compile(r'[a-z0-9][a-z0-9-]{0,63}\Z')
SCOPE = re.compile(r'[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*\Z')
REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9][A-Za-z0-9_.-]*\Z')
SERVICE_FIELDS = {'listen', 'allow_cidr', 'stores', 'build_records_store', 'projects'}
PROJECT_FIELDS = {'store', 'scope', 'revision_maps', 'platform_independent'}


def valid_scope(scope):
    return (isinstance(scope, str) and len(scope) <= 200 and bool(SCOPE.fullmatch(scope))
            and not {'.', '..'} & set(scope.split('/')))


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
                or set(store) - {'public', 'region'} != {'endpoint', 'bucket', 'credentials_file'}):
            raise ValueError('a cache store needs endpoint, bucket and credentials_file; public and region are optional')
        if not valid_endpoint(store['endpoint']):
            raise ValueError('the bucket endpoint must be an HTTPS authority without path, query or user')
        if not isinstance(store['bucket'], str) or not BUCKET.fullmatch(store['bucket']):
            raise ValueError('invalid cache bucket')
        if 'region' in store:
            signing_region(store['region'])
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


def check_projects(service, projects):
    """The cache service projects must be exactly the native controller projects."""
    if set(service['projects']) != set(projects):
        raise ValueError('cache service projects differ from the native controller projects: '
                         + ', '.join(sorted(set(service['projects']) ^ set(projects))))


def operator_policy(service):
    """Only the upload destinations cross from the cache service to the workers."""
    destinations = {(store['endpoint'].rstrip('/'), store['bucket']) for store in service['stores'].values()}
    return validate_host_config(dict(version=1, destinations=[
        dict(endpoint=endpoint, bucket=bucket) for endpoint, bucket in sorted(destinations)]))
