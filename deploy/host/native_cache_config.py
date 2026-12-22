"""Stage operator-owned, read-only native Lake cache profiles, one per project.

The installed catalog is /etc/cuenca/native-lake-cache/<project>/ (container path
/config/native-lake-cache/<project>/). Every project shares one content store,
/state/native-lake-cache/<environment>; its warm indices are under
projects/<project>/ there. The project name is the controller project name.
"""
import contextlib
import hashlib
import fcntl
import ipaddress
import json
import os
from pathlib import Path, PurePosixPath
import re
import secrets
import shutil
import stat
import sys
import tempfile
import tomllib
from urllib.parse import urlsplit

from contracts import is_head, valid_key

MAX_PROFILE = 1024**2
MAX_MAP = 128 * 1024**2
SHA = re.compile(r'[a-f0-9]{64}\Z')
# The catalog generation of a project (`catalog_generation`): a random ID that the control
# installer gives a project when it creates the project's catalog directory. A new ID starts the
# project's catalog over: no head uses a workspace template of another generation, and the
# cache service refuses a publication of a build of another generation. Heads never make one.
GENERATION = re.compile(r'[a-f0-9]{32}\Z')
PROJECT = re.compile(r'[a-z0-9][a-z0-9-]{0,63}\Z')
SCOPE = re.compile(r'[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*\Z')
CONTAINER_ROOT = '/config/native-lake-cache'
# The host side of the catalog.
INSTALLED_ROOT = Path('/etc/cuenca/native-lake-cache')
# The catalog of the control node (control_install.CATALOG), which the cache service advances.
CONTROL_CATALOG = Path('/var/lib/cuenca-control/catalog')
# Explicit RFC 1918 ranges. ipaddress.is_private also admits reserved,
# documentation, and link-local ranges, which private endpoints must never use.
RFC1918 = tuple(ipaddress.IPv4Network(n) for n in ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16'))
FIELDS = { 'config', 'config_sha256', 'scope', 'mappings'}
# The private reader service of every profile. Each reader configuration names it.
SERVICE = 'cuenca'


def read_regular(path, limit):
    path = Path(path).absolute()
    if path.resolve() != path:
        raise ValueError('native cache input is redirected')
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, 'rb') as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_size > limit:
            raise ValueError('native cache input is not a bounded regular file')
        data = stream.read(limit + 1)
        if len(data) > limit:
            raise ValueError('native cache input exceeds its bound')
        return data


def relative_file(root, name):
    if not isinstance(name, str):
        raise ValueError('native cache input path must be relative')
    path = PurePosixPath(name)
    if not name or path.is_absolute() or str(path) != name or '..' in path.parts or '\\' in name:
        raise ValueError('native cache input path must be clean and relative')
    return root / name


def is_rfc1918(host):
    """Return True only for a canonical dotted IPv4 address inside RFC 1918."""
    if not isinstance(host, str):
        return False
    try:
        address = ipaddress.IPv4Address(host)
    except ValueError:
        return False
    return str(address) == host and any(address in network for network in RFC1918)


def private_http(url):
    """An operator-selected private gateway: RFC 1918 IPv4 and an explicit nonzero port."""
    try:
        port = url.port
    except ValueError:
        return False
    return (url.scheme == 'http' and is_rfc1918(url.hostname) and bool(port)
            and url.netloc == '%s:%d' % (url.hostname, port))


def checked_data(path, expected, limit):
    if not isinstance(expected, str) or not SHA.fullmatch(expected):
        raise ValueError('native cache input requires a SHA256 pin')
    data = read_regular(path, limit)
    if hashlib.sha256(data).hexdigest() != expected:
        raise ValueError('native cache input digest differs')
    return data


def validate_reader_config(data, service):
    # Keep credentials and unrelated Lake settings out of the build's public
    # configuration. Expand this allowlist only for another read-side feature.
    settings = tomllib.loads(data.decode())
    if set(settings) != {'cache'} or set(settings['cache']) != {'service'}:
        raise ValueError('native cache config accepts only read-side services')
    services = settings['cache']['service']
    if not isinstance(services, list) or not services:
        raise ValueError('native cache config has no services')
    names = set()
    for entry in services:
        allowed = {'name', 'kind', 'artifactEndpoint', 'revisionEndpoint', 'hasPackageScopes'}
        if not isinstance(entry, dict) or set(entry) - allowed:
            raise ValueError('native cache service has unsupported or credential fields')
        if not {'name', 'kind', 'artifactEndpoint', 'revisionEndpoint'} <= set(entry):
            raise ValueError('native cache service requires name, kind, artifactEndpoint, and revisionEndpoint')
        name = entry['name']
        if not isinstance(name, str) or not re.fullmatch(r'[A-Za-z0-9_-]+', name) or name in names:
            raise ValueError('invalid or duplicate native cache service')
        names.add(name)
        if entry['kind'] != 's3' or entry.get('hasPackageScopes', True) is not True:
            raise ValueError('native cache requires a scoped S3 service')
        for field in ('artifactEndpoint', 'revisionEndpoint'):
            if field not in entry:
                continue
            if not isinstance(entry[field], str):
                raise ValueError('invalid native cache read endpoint')
            url = urlsplit(entry[field])
            if ((url.scheme != 'https' and not private_http(url)) or not url.hostname or url.username or url.password or url.query or url.fragment
                    or '..' in url.path.split('/') or any(ord(c) < 33 for c in entry[field])):
                raise ValueError('native cache read endpoints require HTTPS or a private RFC 1918 gateway with an explicit port, without credentials')
    if service not in names:
        raise ValueError('native cache profile service is absent from config')


def validate_profile(profile, environment, deployed=False):
    """An operator profile, or with `deployed` a staged profile with its generated fields."""
    expected = FIELDS | ({'cache_key', 'directory', 'service'} if deployed else set())
    if not isinstance(profile, dict) or set(profile) - {'mathlib_cache_directory', 'catalog_generation'} != expected:
        raise ValueError('native cache profile fields differ')
    if 'catalog_generation' in profile and (not isinstance(profile['catalog_generation'], str)
                                            or not GENERATION.fullmatch(profile['catalog_generation'])):
        raise ValueError('invalid native cache catalog generation')
    if 'mathlib_cache_directory' in profile:
        value = profile['mathlib_cache_directory']
        if (not isinstance(value, str) or not value.startswith('/') or '\\' in value
                or str(PurePosixPath(value)) != value or '..' in PurePosixPath(value).parts):
            raise ValueError('Mathlib cache directory must be absolute and clean')
    if not valid_key(environment) or deployed and profile['cache_key'] != environment:
        raise ValueError('native cache environment differs from release')
    if deployed and profile['service'] != SERVICE:
        raise ValueError('native cache profile service must be ' + SERVICE)
    if (not isinstance(profile['scope'], str) or not SCOPE.fullmatch(profile['scope'])
            or {'.', '..'} & set(profile['scope'].split('/'))):
        raise ValueError('invalid Lake cache scope')
    if not isinstance(profile['mappings'], list) or len(profile['mappings']) > 256:
        raise ValueError('invalid native cache mapping list')
    private_seen = False
    for mapping in profile['mappings']:
        if not isinstance(mapping, dict) or set(mapping) - {'package'} not in ({'path', 'sha256'}, {'path', 'sha256', 'service', 'scope'}):
            raise ValueError('invalid native cache mapping fields')
        if 'package' in mapping and (not isinstance(mapping['package'], str)
                or len(mapping['package']) > 200
                or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_']*(?:\.[A-Za-z_][A-Za-z0-9_']*)*", mapping['package'])):
            raise ValueError('invalid native cache mapping package')
        if 'service' in mapping and (not isinstance(mapping['service'], str)
                or not re.fullmatch(r'[A-Za-z0-9_-]+', mapping['service'])
                or not isinstance(mapping['scope'], str)
                or not re.fullmatch(r'[A-Za-z0-9_-]+(?:/[A-Za-z0-9_.-]+)*', mapping['scope'])
                or any(part in {'.', '..'} for part in mapping['scope'].split('/'))):
            raise ValueError('invalid native cache mapping authority')
        external = bool(mapping.get('package')) or (mapping.get('service', SERVICE), mapping.get('scope', profile['scope'])) != (SERVICE, profile['scope'])
        if external and private_seen:
            raise ValueError('external cache mappings must precede private mappings')
        private_seen = private_seen or not external
    if deployed and profile['directory'] != '/state/native-lake-cache/' + environment:
        raise ValueError('native cache directory differs from environment')


def load_operator_profile(source, environment):
    profile = json.loads(read_regular(Path(source) / 'profile.json', MAX_PROFILE))
    # Only the control node gives a catalog generation.
    if isinstance(profile, dict) and 'catalog_generation' in profile:
        raise ValueError('native cache profile fields differ: an operator profile has no catalog_generation')
    validate_profile(profile, environment)
    toolchain = environment.rsplit('_', 1)[0]
    for mapping in profile['mappings']:
        relative_file(Path(source), mapping['path'])
        if len(PurePosixPath(mapping['path']).parts) < 2:
            raise ValueError('native cache map must be under its toolchain key')
    profile['mappings'] = [m for m in profile['mappings'] if PurePosixPath(m['path']).parts[0] == toolchain]
    if 'mathlib_cache_directory' in profile:
        profile['mathlib_cache_directory'] += '/' + environment
    return dict(profile, service=SERVICE, cache_key=environment)


def container_directory(project, environment):
    """The container directory of one installed profile."""
    if not isinstance(project, str) or not PROJECT.fullmatch(project):
        raise ValueError('invalid native cache project name')
    if not valid_key(environment):
        raise ValueError('invalid cache key')
    return CONTAINER_ROOT + '/' + environment + '/' + project


def config_name(profile):
    """The file name of a profile's reader configuration: its SHA-256. A name that only its content
    gives is the same on the control node and on every head, whatever installs came before."""
    return profile['config_sha256'] + '.toml'


# The name of the reader configuration in a catalog that an earlier release installed. An installed
# profile can still name it; the next install of the node writes the configuration under config_name.
EARLIER_CONFIG = 'config.toml'


def installed_config_names(profile):
    """The names that an installed profile can give its reader configuration."""
    return (config_name(profile), EARLIER_CONFIG)


def profile_directory(profile):
    """The container directory that an installed profile names for its own files."""
    parent = str(PurePosixPath(profile['config']).parent)
    parts = PurePosixPath(parent).relative_to(CONTAINER_ROOT).parts
    if len(parts) != 2 or not valid_key(parts[0]) or not PROJECT.fullmatch(parts[1]) or parts[0] != profile['cache_key']:
        raise ValueError('native cache config path differs')
    return parent


def check_catalog(profiles):
    """Projects share the content store and keep separate Mathlib archives."""
    if not profiles:
        raise ValueError('native cache catalog has no project')
    directories = {profile.get('directory') for profile in profiles.values()}
    environments = {profile['cache_key'] for profile in profiles.values()}
    if len(environments) != 1 or len(directories) != 1:
        raise ValueError('native cache projects must share one environment and content store')
    # Mathlib archives are named by input hash and cannot be verified locally.
    # A shared directory would let one repository poison another's dependencies.
    mathlib = sorted(PurePosixPath(p['mathlib_cache_directory']) for p in profiles.values() if 'mathlib_cache_directory' in p)
    for index, path in enumerate(mathlib):
        for other in mathlib[index + 1:]:
            if path == other or path in other.parents or other in path.parents:
                raise ValueError('native cache projects need separate Mathlib cache directories')
    return profiles


def load_operator_catalog(source, environment, projects=None):
    """Read the operator's profiles by project: {project: (directory, profile)}.

    The catalog is `source/<project>/profile.json`. `projects`, when given,
    must equal the catalog's project set.
    """
    source = Path(source).absolute()
    if source.resolve() != source or not source.is_dir():
        raise ValueError('native cache profile catalog is not a directory')
    found = {}
    for child in sorted(source.iterdir()):
        if child.name.startswith('.'):
            continue
        if not PROJECT.fullmatch(child.name) or child.is_symlink() or not child.is_dir():
            raise ValueError('native cache catalog entry is not a project directory: ' + child.name)
        found[child.name] = child
    if projects is not None and set(found) != set(projects):
        raise ValueError('native cache projects differ from the native controller projects: '
                         + ', '.join(sorted(set(found) ^ set(projects))))
    catalog = {name: (path, load_operator_profile(path, environment)) for name, path in found.items()}
    check_catalog({name: dict(profile, directory='/state/native-lake-cache/' + environment)
                   for name, (_, profile) in catalog.items()})
    return catalog


def external_mappings(profile):
    """Read-only upstream inputs stay separate from the service's published map."""
    return [item for item in profile['mappings'] if item.get('package') or
            (item.get('service', profile['service']), item.get('scope', profile['scope'])) !=
            (profile['service'], profile['scope'])]


def profile_identity(profile):
    """Compare immutable inputs after the runtime copies them to private paths."""
    value = dict(profile)
    value.pop('config', None)
    value.pop('isolate_mappings', None)
    value['mathlib_cache_directory'] = value.get('mathlib_cache_directory', '')
    value['mappings'] = [dict(sha256=m['sha256'], package=m.get('package', ''), service=m.get('service', value['service']),
                              scope=m.get('scope', value['scope'])) for m in value.get('mappings') or []]
    return value


def outbox_arguments(config):
    enabled = config.get('native_cache_outbox', False)
    if type(enabled) is not bool:
        raise ValueError('native_cache_outbox must be a boolean')
    if not enabled:
        return []
    return ['--cache-outbox', '/state/host/cache-outbox']


def stage(source, destination, environment, project):
    """Copy only pinned public inputs; never copy the operator directory wholesale.

    `project` selects the installed container directory /config/native-lake-cache/<project>.
    """
    source, destination = Path(source).absolute(), Path(destination)
    root = container_directory(project, environment)
    profile = load_operator_profile(source, environment)
    config = checked_data(relative_file(source, profile['config']), profile['config_sha256'], MAX_PROFILE)
    validate_reader_config(config, profile['service'])
    for mapping in external_mappings(profile):
        validate_reader_config(config, mapping.get('service', profile['service']))
    if destination.exists():
        raise ValueError('native cache payload already exists')
    destination.mkdir(mode=0o755, parents=True)
    try:
        (destination / config_name(profile)).write_bytes(config)
        mappings = []
        for index, mapping in enumerate(profile['mappings']):
            data = checked_data(relative_file(source, mapping['path']), mapping['sha256'], MAX_MAP)
            name = mapping['sha256'] + '.jsonl'
            (destination / name).write_bytes(data)
            mappings.append(dict(mapping, path=root + '/' + name))
        generated = dict(profile, directory='/state/native-lake-cache/' + environment,
                         config=root + '/' + config_name(profile), mappings=mappings)
        (destination / 'profile.json').write_text(json.dumps(generated, sort_keys=True) + '\n')
        for path in destination.iterdir():
            path.chmod(0o644)
        return generated
    except BaseException:
        shutil.rmtree(destination)
        raise


def validate_payload(root, environment, allow_retained=False, project=None):
    """Validate one installed profile directory.

    The profile names its own container directory /config/native-lake-cache/<p>.
    When `project` is given, p must be that project.
    """
    root = Path(root)
    profile = json.loads(read_regular(root / 'profile.json', MAX_PROFILE))
    return check_payload(root, profile, environment, allow_retained, project)


def check_payload(root, profile, environment, allow_retained=False, project=None):
    """Validate an installed profile and the files that it pins in root."""
    validate_profile(profile, environment, deployed=True)
    container = profile_directory(profile)
    if project is not None and container != container_directory(project, environment):
        raise ValueError('native cache profile belongs to another project')
    names = installed_config_names(profile) if allow_retained else (config_name(profile),)
    if profile['config'] not in [container + '/' + name for name in names]:
        raise ValueError('native cache config path differs')
    config = checked_data(root / Path(profile['config']).name, profile['config_sha256'], MAX_PROFILE)
    validate_reader_config(config, profile['service'])
    for mapping in external_mappings(profile):
        validate_reader_config(config, mapping.get('service', profile['service']))
    expected = {'profile.json', Path(profile['config']).name}
    for index, mapping in enumerate(profile['mappings']):
        name = mapping['sha256'] + '.jsonl'
        if mapping['path'] != container + '/' + name:
            raise ValueError('native cache mapping path differs')
        checked_data(root / name, mapping['sha256'], MAX_MAP)
        expected.add(name)
    extra = {p.name for p in root.iterdir()} - expected
    if extra and (not allow_retained or any(name != EARLIER_CONFIG and not re.fullmatch(r'[a-f0-9]{64}\.(?:jsonl|toml)', name)
                                            for name in extra)):
        raise ValueError('native cache payload contains unreferenced files')
    return profile


def sync_directory(path):
    fd = os.open(path, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def migrated_profile(directory, payload, environment):
    """Validate new readers and baselines, keeping every accepted private map."""
    directory, payload = Path(directory), Path(payload)
    current = validate_payload(directory, environment, allow_retained=True)
    incoming = validate_payload(payload, environment)
    for field in ('cache_key', 'directory', 'service', 'scope'):
        if current.get(field) != incoming.get(field):
            raise ValueError('baseline migration changes native cache ' + field)
    def private_service(root, profile):
        data = checked_data(root / Path(profile['config']).name, profile['config_sha256'], MAX_PROFILE)
        services = tomllib.loads(data.decode())['cache']['service']
        entry = next(item for item in services if item['name'] == profile['service'])
        return dict(entry, hasPackageScopes=entry.get('hasPackageScopes', True))
    if private_service(directory, current) != private_service(payload, incoming):
        raise ValueError('baseline migration changes the private cache service')
    baselines = external_mappings(incoming)
    previous_baselines = external_mappings(current)
    private = [mapping for mapping in current['mappings'] if mapping not in previous_baselines]
    if profile_directory(current) != profile_directory(incoming):
        raise ValueError('baseline migration changes the native cache project')
    updated = dict(current, config=profile_directory(current) + '/' + config_name(incoming),
                   config_sha256=incoming['config_sha256'], mappings=baselines + private)
    # The explicit idle migration also selects standard dependency-cache
    # preparation. Every request freezes this setting with its map inputs.
    updated.pop('mathlib_cache_directory', None)
    if 'mathlib_cache_directory' in incoming:
        updated['mathlib_cache_directory'] = incoming['mathlib_cache_directory']
    validate_profile(updated, environment, deployed=True)
    return updated, current


def advance_baselines(installed_dir, payload_dir, environment, expected_profile_sha256):
    """Replace read-only baselines while preserving the live private accepted maps.

    The caller holds the host command lock and confirms that the head is idle.
    The compare-and-swap and the cache service (go/internal/cacheservice) use
    the same advance lock; the cache service opens it read-only when root
    created it. Immutable configuration and map files preserve every
    previously pinned profile.
    """
    directory = Path(installed_dir).absolute()
    if directory.resolve() != directory:
        raise ValueError('native cache configuration directory is redirected')
    payload = Path(payload_dir)
    with advance_lock(directory):
        checked_data(directory / 'profile.json', expected_profile_sha256, MAX_PROFILE)
        updated, _ = migrated_profile(directory, payload, environment)
        incoming = validate_payload(payload, environment)
        baselines = external_mappings(incoming)
        # validate_payload checked every source pin. Check each again when copied
        # so a changed source cannot publish different bytes under that pin.
        inputs = [(config_name(updated), payload / config_name(incoming),
                   incoming['config_sha256'], MAX_PROFILE)]
        for mapping in baselines:
            name = mapping['sha256'] + '.jsonl'
            inputs.append((name, payload / name, mapping['sha256'], MAX_MAP))
        encoded = (json.dumps(updated, sort_keys=True) + '\n').encode()
        if len(encoded) > MAX_PROFILE:
            raise ValueError('native cache profile exceeds its bound')
        for name, source, digest, limit in inputs:
            data = checked_data(source, digest, limit)
            destination = directory / name
            if destination.exists() or destination.is_symlink():
                checked_data(destination, digest, limit)
                continue
            fd, temporary_name = tempfile.mkstemp(prefix='.native-baseline-', dir=directory.parent)
            temporary = Path(temporary_name)
            try:
                with os.fdopen(fd, 'wb') as stream:
                    stream.write(data); stream.flush(); os.fchmod(stream.fileno(), 0o644); os.fsync(stream.fileno())
                os.link(temporary, destination)
            finally:
                temporary.unlink(missing_ok=True)
        sync_directory(directory)
        replace_profile(directory, encoded)
        return dict(profile_sha256=hashlib.sha256(encoded).hexdigest(), profile=updated)


@contextlib.contextmanager
def advance_lock(directory):
    """The advance lock of the project at directory, which the cache service, the profile sync and
    the baseline tool take."""
    directory = Path(directory)
    fd = os.open(directory.parent / ('.' + directory.name + '-advance.lock'), os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o644)
    with os.fdopen(fd, 'w') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        yield


def replace_profile(directory, encoded):
    """Replace directory/profile.json atomically."""
    fd, temporary_name = tempfile.mkstemp(prefix='.native-profile-', dir=directory.parent)
    temporary = Path(temporary_name)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(encoded); stream.flush(); os.fchmod(stream.fileno(), 0o644); os.fsync(stream.fileno())
        temporary.replace(directory / 'profile.json')
        sync_directory(directory)
    finally:
        temporary.unlink(missing_ok=True)


def stage_catalog_key(source, destination, environment, projects=None):
    """Stage every operator profile under destination/<project>; give {project: profile}."""
    catalog = load_operator_catalog(source, environment, projects)
    destination = Path(destination)
    if destination.exists() or destination.is_symlink():
        raise ValueError('native cache payload already exists')
    destination.mkdir(mode=0o755, parents=True)
    try:
        generated = {name: stage(path, destination / name, environment, name) for name, (path, _) in catalog.items()}
        destination.chmod(0o755)
        return generated
    except BaseException:
        shutil.rmtree(destination)
        raise


def catalog_entries(root):
    """Project directories of an installed catalog; dot names are locks and temporary files."""
    root = Path(root)
    if root.is_symlink() or root.resolve() != root.absolute() or not root.is_dir():
        raise ValueError('native cache catalog is not a directory')
    names = []
    for child in sorted(root.iterdir()):
        if child.name.startswith('.'):
            continue
        if not PROJECT.fullmatch(child.name) or child.is_symlink() or not child.is_dir():
            raise ValueError('native cache catalog has an unexpected entry: ' + child.name)
        names.append(child.name)
    return names


def validate_catalog(root, environment, allow_retained=False):
    """Validate an installed or staged catalog; give {project: profile}."""
    root = Path(root)
    profiles = {name: validate_payload(root / name, environment, allow_retained, project=name)
                for name in catalog_entries(root)}
    return check_catalog(profiles)


def enabled(config):
    value = config.get('native_lake_cache', False)
    if type(value) is not bool:
        raise ValueError('native_lake_cache must be a boolean')
    if value and not is_head(config):
        raise ValueError('native Lake cache is configured only on a build head')
    return value


def arguments(config):
    """Attempt build flags: the head selects <catalog>/<attempt project>/profile.json
    and runs head Lake in the project sandbox of the native executor."""
    if not enabled(config):
        return outbox_arguments(config)
    return ['--lake-cache-profiles', CONTAINER_ROOT] + outbox_arguments(config)


def host_arguments(config):
    """Host service flag: admission refuses an attempt whose project has no installed profile."""
    return ['--lake-cache-profiles', CONTAINER_ROOT] if enabled(config) else []


def new_generation(directory):
    """Give the project at directory a new catalog generation: replace its profile.json atomically."""
    profile = json.loads(read_regular(Path(directory) / 'profile.json', MAX_PROFILE))
    profile['catalog_generation'] = secrets.token_hex(16)
    replace_profile(Path(directory), (json.dumps(profile, sort_keys=True) + '\n').encode())
    return profile['catalog_generation']


def start_over(project, catalog=CONTROL_CATALOG):
    """Give a project of the control node's catalog a new catalog generation in each cache key, and keep
    its accepted maps. Run it on the control node while no publication runs: the cache service is
    stopped. It holds the advance lock of each cache key's project, checks every profile, and only then
    replaces each profile.json. Give {cache key: generation}."""
    if not isinstance(project, str) or not PROJECT.fullmatch(project):
        raise ValueError('invalid native cache project name')
    directories = []
    for key in sorted(Path(catalog).iterdir()):
        directory = key / project
        if key.name.startswith('.') or not valid_key(key.name) or key.is_symlink() or not os.path.lexists(directory):
            continue
        if directory.is_symlink() or not directory.is_dir():
            raise ValueError('native cache configuration directory is redirected')
        directories.append(directory)
    if not directories:
        raise ValueError('the catalog has no project ' + project)
    with contextlib.ExitStack() as locks:
        for directory in directories:
            locks.enter_context(advance_lock(directory))
        for directory in directories:
            validate_payload(directory, directory.parent.name, allow_retained=True, project=project)
        return {directory.parent.name: new_generation(directory) for directory in directories}


def _copy_project(source, destination, mint=False):
    """Add one staged project directory without a partial name ever being visible.

    With `mint` (the control node), the project gets a new catalog generation."""
    temporary = Path(tempfile.mkdtemp(prefix='.native-project-', dir=destination.parent))
    try:
        stage_dir = temporary / 'project'
        shutil.copytree(source, stage_dir)
        if mint:
            new_generation(stage_dir)
        stage_dir.chmod(0o755)
        for path in stage_dir.iterdir():
            path.chmod(0o644)
        os.rename(stage_dir, destination)
        sync_directory(destination.parent)
    finally:
        shutil.rmtree(temporary, ignore_errors=True)


def kept_profile(directory, payload, environment, project):
    """Plan the reader update without changing the installed accepted maps."""
    try:
        return migrated_profile(directory, payload, environment)
    except (OSError, KeyError, TypeError, ValueError) as error:
        raise ValueError('installed native cache profile of %s: %s' % (project, error)) from None


def plan_key(source, environment, enabled, destination):
    """Check an install of the staged catalog; change nothing.

    Give {project: profile} of the installed projects that stay, or None when
    the install replaces the whole catalog. Callers run it before they stop a
    service, so a refusal leaves the node as it was. A project that the staged
    catalog no longer names is retired: install_key removes it. The operator
    removes a project only with a complete installation of idle nodes
    (cluster apply --full), so no build uses its profile.
    """
    source, destination = Path(source), Path(destination)
    if destination.is_symlink():
        raise ValueError('installed native cache configuration is redirected')
    if not enabled:
        if source.exists():
            raise ValueError('disabled native cache has a staged payload')
        return None
    incoming = validate_catalog(source, environment)
    if not destination.exists():
        return None
    names = catalog_entries(destination)
    current_environments = {json.loads(read_regular(destination / name / 'profile.json', MAX_PROFILE)).get('cache_key')
                            for name in names}
    # Another environment has another content store: replace the catalog.
    if not names or current_environments != {environment}:
        return None
    return {name: kept_profile(destination / name, source / name, environment, name)
            for name in names if name in incoming}


def install_key(source, environment, enabled, destination, mint=False):
    """Install the catalog while idle; preserve every live accepted map.

    A same-key upgrade applies the staged readers and external baselines,
    and keeps installed private maps and the catalog generation. Private
    service changes are refused. New projects are added. A project that the
    staged catalog no longer names is retired with its accepted maps. An
    installed entry that is not a project directory (a flat profile.json) is
    refused. With `mint` (the control node), each project that this install
    adds gets a new catalog generation.
    """
    kept = plan_key(source, environment, enabled, destination)
    source, destination = Path(source), Path(destination)
    if kept is not None:
        for name, (profile, current) in sorted(kept.items()):
            if profile != current:
                expected = hashlib.sha256(read_regular(destination / name / 'profile.json', MAX_PROFILE)).hexdigest()
                advance_baselines(destination / name, source / name, environment, expected)
        # The installed publisher advances live maps without laptop state.
        # A later configure must not restore an older operator snapshot.
        for name in sorted(set(catalog_entries(source)) - set(kept)):
            _copy_project(source / name, destination / name, mint)
        for name in sorted(set(catalog_entries(destination)) - set(catalog_entries(source))):
            shutil.rmtree(destination / name)
            print('retired native cache project:', environment, name)
        destination.chmod(0o755)
        return
    if destination.exists():
        shutil.rmtree(destination)
    if enabled:
        destination.mkdir(mode=0o755, parents=True)
        destination.chmod(0o755)
        for name in catalog_entries(source):
            _copy_project(source / name, destination / name, mint)


def stage_catalog(source, destination, table, projects=None):
    return {entry['cache_key']: stage_catalog_key(source, Path(destination) / entry['cache_key'], entry['cache_key'], projects)
            for entry in table.values()}


def plan(payload, table, enabled, destination=INSTALLED_ROOT):
    return {entry['cache_key']: plan_key(Path(payload) / 'native-lake-cache' / entry['cache_key'], entry['cache_key'], enabled,
                                        Path(destination) / entry['cache_key']) for entry in table.values()}


def install(payload, table, enabled, destination=INSTALLED_ROOT, mint=False):
    plan(payload, table, enabled, destination)
    keep = {entry['cache_key'] for entry in table.values()}
    if Path(destination).exists():
        for child in Path(destination).iterdir():
            if child.name not in keep and valid_key(child.name) and child.is_dir() and not child.is_symlink():
                shutil.rmtree(child)
    for entry in table.values():
        key = entry['cache_key']
        install_key(Path(payload) / 'native-lake-cache' / key, key, enabled, Path(destination) / key, mint)


def check_staged(payload):
    """Check a staged installation's catalog against the installed one, as configure.py and
    control_install.py do before they stop a service. `cluster apply` runs it on every machine
    before any machine changes. The payload of the control node has control.json."""
    payload = Path(payload)
    if (payload / 'control.json').is_file():
        if (payload / 'native-lake-cache').is_dir():
            plan(payload, json.loads((payload / 'control.json').read_text())['toolchains'], True, CONTROL_CATALOG)
        return
    config = json.loads((payload / 'config.json').read_text())
    plan(payload, json.loads((payload / 'release.json').read_text())['toolchains'], enabled(config))


def main(argv):
    """`start-over PROJECT`: give the project a new catalog generation on the control node.
    `check-staged PAYLOAD`: check_staged."""
    commands = {'start-over': 'PROJECT', 'check-staged': 'PAYLOAD'}
    if len(argv) != 2 or argv[0] not in commands:
        sys.exit('usage: native_cache_config.py start-over PROJECT | check-staged PAYLOAD')
    try:
        if argv[0] == 'check-staged':
            check_staged(argv[1])
            return
        for key, generation in start_over(argv[1]).items():
            print(key, argv[1], 'catalog generation', generation)
    except (OSError, KeyError, ValueError) as error:
        sys.exit('native_cache_config.py: ' + str(error))


if __name__ == '__main__':
    main(sys.argv[1:])
