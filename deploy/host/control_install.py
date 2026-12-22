#!/usr/bin/env python3
"""Install the request controller and the cache service on the control node.

The control node runs both programs as systemd services from the control
release artifact. It runs no host service, no Docker and no runtime image. The
operator copies a payload directory to the node and runs, as root:

    python3 PAYLOAD/host/control_install.py PAYLOAD

The payload directory holds:

  control.json           {"version": 1, "instance_id": UUID, "artifact_sha256": HEX}
  cuenca-control.tar.gz  the control release artifact
  controller/            controller.json, policy.json, trust.json and credentials/
  wireguard.conf         the WireGuard configuration of the node, with @PRIVATE_KEY@
  firewall.nft           the nftables ruleset of the node
  host/                  this program, the modules that it imports, and the units

The installer's inspection (cluster_install.control_identities) makes the
identities of the controller, the cache service and the observer on the state
volume (IDENTITY). This program refuses a node without them.

The program checks everything before it stops a service, also that the
controller's reserve_bytes is below the free-space target of the state volume.
It then installs the release, the users, the directories, the configuration of
the controller, the network and the units, starts the services and checks them.
When the services are ready, it removes the release directories other than
the installed release; a rollback installs the earlier release again. It copies
host/ to /opt/cuenca-control/deployment/host, which the operator's programs on
the node use (publisher_fleet.CONTROL_DEPLOYMENT). It prints a receipt without
secrets. The cache service starts only when its configuration
exists: `services cache` writes /etc/cuenca-cache.

The program refuses a machine with a host service installation
(/etc/cuenca/config.json): a control node runs no build.
"""
import grp
import hashlib
import http.client
import json
import os
from pathlib import Path
import pwd
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import uuid

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import configure  # noqa: E402
import contracts  # noqa: E402
import native_cache_config  # noqa: E402
import publisher_config  # noqa: E402
import servicetls  # noqa: E402

MIB = 1024**2
ARTIFACT = 'cuenca-control.tar.gz'
MAX_ARTIFACT_BYTES = 512 * MIB
# The exact members of the artifact and their size bounds. Only the directory
# `bin` (and the archive root) may appear as well.
MEMBERS = {'cuenca-source.json': 64 * 1024, 'bin/cuenca-controller': 256 * MIB, 'bin/cuenca-cache': 256 * MIB}
EXECUTABLES = ('bin/cuenca-controller', 'bin/cuenca-cache')

CONTROL = Path('/opt/cuenca-control')
RELEASES = CONTROL / 'releases'
CURRENT = CONTROL / 'current'
# The state volume (docs/operators/operations.md, "Control node").
STATE = Path('/var/lib/cuenca-control')
CONTROLLER_STATE = STATE / 'controller'
CACHE_STATE = STATE / 'cache'
CATALOG = STATE / 'catalog'
WIREGUARD = STATE / 'wireguard'
WIREGUARD_KEY = WIREGUARD / 'cuenca.key'
# The operator creates this file on a node that keeps its state on the root disk
# on purpose (a test node). Without it, STATE must be a mount point.
STATE_ON_ROOT_DISK = Path('/etc/cuenca-control/state-on-root-disk')
CONTROLLER_CONFIG = Path('/etc/cuenca-controller')
CACHE_CONFIG = publisher_config.CACHE_CONFIG
RECEIPT = Path('/etc/cuenca-control/install.json')
HOST_CONFIG = Path('/etc/cuenca/config.json')
FIREWALL = Path('/etc/cuenca/firewall.nft')
SYSTEMD = Path('/etc/systemd/system')

CONTROLLER_USER = 10002
CACHE_USER = publisher_config.CACHE_USER
ACCOUNTS = {'cuenca-controller': CONTROLLER_USER, 'cuenca-cache': CACHE_USER}
CONTROLLER_UNIT = 'cuenca-controller.service'
CACHE_UNIT = 'cuenca-cache.service'
NETWORK_UNITS = ('cuenca-firewall.service', 'wg-quick@cuenca.service')
# The controller's private API (unit: --listen) and the cache service's export API (cache.json
# export_listen, and the controller's cache_service URL). Both listen on loopback with mutual TLS.
PRIVATE_URL = 'https://127.0.0.1:8095'
EXPORT_LISTEN = f'127.0.0.1:{contracts.EXPORT_PORT}'
# The identity of each control service (servicetls.identity) on the state volume: IDENTITY/<service>.
# Root owns each directory and file. The group of a key is the user of its service, which reads it.
# The observer runs as a dynamic user and gets its key through systemd (LoadCredential), so only
# root reads its key. The unit of a service mounts its directory at /config/identity.
IDENTITY = STATE / 'identity'
IDENTITIES = {'controller': (CONTROLLER_USER, 0o640), 'cache': (CACHE_USER, 0o640), 'observer': (0, 0o600)}

# The directories of the control node: path, owner, group, mode. /config and
# /state are the empty mount points of the units' bind paths, and
# CACHE_CONFIG/native-lake-cache and CACHE_CONFIG/identity are the mount points
# of the catalog and the identity inside the read-only configuration of the
# cache service.
DIRECTORIES = (
    (STATE, 0, 0, 0o755),
    (IDENTITY, 0, 0, 0o755),
    (CONTROLLER_STATE, CONTROLLER_USER, CONTROLLER_USER, 0o700),
    (CACHE_STATE, CACHE_USER, CACHE_USER, 0o700),
    (CATALOG, CACHE_USER, CACHE_USER, 0o755),
    (WIREGUARD, 0, 0, 0o700),
    (CACHE_CONFIG, 0, 0, 0o755),
    (CACHE_CONFIG / 'native-lake-cache', 0, 0, 0o755),
    (CACHE_CONFIG / 'identity', 0, 0, 0o755),
    (RECEIPT.parent, 0, 0, 0o700),
    (Path('/config'), 0, 0, 0o755),
    (Path('/state'), 0, 0, 0o755),
)


def at(root, path):
    """`path` under the installation root (/ on a node, a temporary root in tests)."""
    return Path(root) / Path(path).relative_to('/')


def directory(path, uid, gid, mode):
    """Create or keep a directory without a link in its place; set its owner and mode."""
    path.mkdir(parents=True, exist_ok=True)
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode):
        raise ValueError('not a directory: ' + str(path))
    os.chown(path, uid, gid, follow_symlinks=False)
    os.chmod(path, mode)


def write(path, data, mode):
    """Replace a file atomically; the new file belongs to root."""
    path = Path(path)
    if path.is_symlink():
        raise ValueError('installation path is a link: ' + str(path))
    fd, temporary = tempfile.mkstemp(prefix='.' + path.name + '-', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(data)
            os.fchmod(stream.fileno(), mode)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
    finally:
        Path(temporary).unlink(missing_ok=True)


def refuse_host_installation(root):
    path = at(root, HOST_CONFIG)
    if not os.path.lexists(path):
        return
    raise ValueError('this machine has a host service installation (' + str(HOST_CONFIG) + '); '
                     'a control node runs no host service')


def stage_controller(source, target):
    """Copy the request controller's configuration, trust file and tokens to `target` for the controller's user alone.

    The files of a payload keep the owner that the operator's archive names,
    so their modes say nothing here. The copies belong to root and the
    controller's group. The trust file is checked and written as a new file
    and a rename (servicetls.write_trust). The empty directory `identity` is
    the mount point of the controller's identity.
    """
    source, target = Path(source), Path(target)
    for directory in (target, target / "credentials", target / "identity"):
        directory.mkdir(parents=True, exist_ok=True)
        os.chown(directory, 0, CONTROLLER_USER)
        os.chmod(directory, 0o750)
    trust = target / "trust.json"
    servicetls.write_trust(trust, json.loads((source / "trust.json").read_bytes()))
    for path in [source / "controller.json", source / "policy.json", *sorted((source / "credentials").iterdir())]:
        shutil.copyfile(path, target / path.relative_to(source))
    for path in [target / "controller.json", target / "policy.json", trust, *sorted((target / "credentials").iterdir())]:
        os.chown(path, 0, CONTROLLER_USER)
        path.chmod(0o640)


def identities(root):
    """Check the identity of each control service (IDENTITIES) and set its owners and modes.

    The installer's inspection makes them. A missing or redirected file is refused.
    """
    for service, (group, mode) in sorted(IDENTITIES.items()):
        base = at(root, IDENTITY / service)
        for path in (base, base / servicetls.KEY_FILE, base / servicetls.CERTIFICATE_FILE):
            if not os.path.lexists(path) or path.is_symlink() or path.is_dir() != (path == base):
                raise ValueError('the control node has no identity of the %s in %s; run apply --full' % (service, IDENTITY / service))
        for path, path_mode in ((base, 0o750), (base / servicetls.KEY_FILE, mode), (base / servicetls.CERTIFICATE_FILE, 0o644)):
            os.chown(path, 0, group, follow_symlinks=False)
            os.chmod(path, path_mode)


def install_controller(payload, config, state):
    """Install the request controller's configuration and tokens, and create its store.

    Only the controller's user reads them. Without a controller configuration
    in the payload, nothing is installed and the store stays as it is.
    """
    source, config, state = Path(payload) / "controller", Path(config), Path(state)
    if config.exists():
        shutil.rmtree(config)
    if not (source / "controller.json").exists():
        return False
    stage_controller(source, config)
    state.mkdir(parents=True, exist_ok=True)
    os.chown(state, CONTROLLER_USER, CONTROLLER_USER)
    os.chmod(state, 0o700)
    return True


def read_control(payload, root):
    try:
        value = json.loads((payload / 'control.json').read_bytes())
    except (OSError, ValueError):
        raise ValueError('the payload has no readable control.json') from None
    # toolchains names the release's build environment; it comes with a staged profile catalog.
    if (not isinstance(value, dict) or set(value) - {'toolchains'} != {'version', 'instance_id', 'artifact_sha256'}
            or value['version'] != 1):
        raise ValueError('control.json: version 1 with instance_id, artifact_sha256 and an optional toolchains')
    if 'toolchains' in value and (not isinstance(value['toolchains'], dict) or not value['toolchains']):
        raise ValueError('control.json: toolchains must be a nonempty table')
    try:
        if str(uuid.UUID(value['instance_id'])) != value['instance_id']:
            raise ValueError
    except (TypeError, ValueError, AttributeError):
        raise ValueError('control.json: instance_id must be a UUID') from None
    if not isinstance(value['artifact_sha256'], str) or not re.fullmatch(r'[a-f0-9]{64}', value['artifact_sha256']):
        raise ValueError('control.json: artifact_sha256 must be 64 lowercase hexadecimal digits')
    receipt = at(root, RECEIPT)
    if receipt.exists():
        if json.loads(receipt.read_bytes()).get('instance_id') != value['instance_id']:
            raise ValueError('this machine holds another control installation; remove it or correct the inventory')
    return value


def member_name(entry):
    name = entry.name
    while name.startswith('./'):
        name = name[2:]
    return name.rstrip('/')


def read_artifact(path, expected):
    """Check the artifact's digest and members; give {member: content}.

    The digest and the members come from one open file, so the checked bytes
    are the extracted bytes. Only the three members of the release are
    accepted: no link, no device, no other path.
    """
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    with os.fdopen(fd, 'rb') as stream:
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= MAX_ARTIFACT_BYTES:
            raise ValueError('the control artifact is not a bounded regular file')
        if hashlib.file_digest(stream, 'sha256').hexdigest() != expected:
            raise ValueError('control artifact digest mismatch')
        stream.seek(0)
        files = {}
        try:
            with tarfile.open(fileobj=stream, mode='r|gz') as archive:
                for entry in archive:
                    name = member_name(entry)
                    if entry.isdir() and name in ('', '.', 'bin'):
                        continue
                    if not entry.isreg() or name not in MEMBERS or name in files or entry.size > MEMBERS[name]:
                        raise ValueError('the control artifact has an unexpected member: ' + entry.name[:200])
                    files[name] = archive.extractfile(entry).read()
        except (tarfile.TarError, EOFError, OSError):
            raise ValueError('the control artifact is not a readable gzip tar') from None
    if set(files) != set(MEMBERS):
        raise ValueError('the control artifact lacks ' + ', '.join(sorted(set(MEMBERS) - set(files))))
    try:
        source = json.loads(files['cuenca-source.json'])
    except ValueError:
        source = None
    if not isinstance(source, dict):
        raise ValueError('the control artifact has no valid cuenca-source.json')
    return files, source


def release_modes(files):
    return {name: 0o755 if name in EXECUTABLES else 0o644 for name in files}


def same_release(base, files):
    """The installed release directory holds exactly these files with their modes, owned by this user."""
    modes = release_modes(files)
    expected = {'cuenca-source.json': 'file', 'bin': 'dir'}
    for directory_path, names in ((base, expected), (base / 'bin', {name[4:]: 'file' for name in EXECUTABLES})):
        info = directory_path.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o755:
            return False
        if set(os.listdir(directory_path)) != set(names):
            return False
    for name, content in files.items():
        info = (base / name).lstat()
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != modes[name]
                or (base / name).read_bytes() != content):
            return False
    return True


def install_release(files, digest, root):
    """Write the release once to RELEASES/<sha256>; an existing release must be identical."""
    for path in (CONTROL, RELEASES):
        directory(at(root, path), 0, 0, 0o755)
    releases = at(root, RELEASES)
    base = releases / digest
    if os.path.lexists(base):
        if base.is_symlink() or not same_release(base, files):
            raise ValueError('immutable control release differs: ' + digest)
        return base
    stage = Path(tempfile.mkdtemp(prefix='.release-', dir=releases))
    try:
        (stage / 'bin').mkdir(mode=0o755)
        for name, mode in release_modes(files).items():
            with open(stage / name, 'xb') as stream:
                stream.write(files[name])
                os.fchmod(stream.fileno(), mode)
                stream.flush()
                os.fsync(stream.fileno())
        (stage / 'bin').chmod(0o755)
        stage.chmod(0o755)
        os.rename(stage, base)
    finally:
        shutil.rmtree(stage, ignore_errors=True)
    return base


def check_reserve(payload, root):
    """The controller refuses new requests below reserve_bytes, and removes runtime logs below the free-space
    target of the state volume (contracts.free_space_target); the reserve must be below the target."""
    reserve = json.loads((payload / 'controller' / 'controller.json').read_bytes()).get('reserve_bytes')
    volume = os.statvfs(at(root, STATE))
    target = contracts.free_space_target(volume.f_blocks * volume.f_frsize)
    if type(reserve) is not int or not 0 < reserve < target:
        raise ValueError('controller.json: reserve_bytes (%s) must be below the free-space target of %s (%d: 60 GiB, '
                         'at most a quarter of the volume)' % (reserve, STATE, target))


def prune_releases(root, keep):
    """Remove every entry of RELEASES but the release keep. A rollback installs the earlier release again."""
    for entry in at(root, RELEASES).iterdir():
        if entry.name == keep:
            continue
        if entry.is_dir() and not entry.is_symlink():
            shutil.rmtree(entry)
        else:
            entry.unlink()


def point_current(root, digest):
    """Point CURRENT at the release with one rename."""
    current = at(root, CURRENT)
    if os.path.lexists(current) and not current.is_symlink():
        raise ValueError(str(CURRENT) + ' is not a link')
    temporary = current.with_name('.current-' + uuid.uuid4().hex)
    os.symlink(Path('releases') / digest, temporary)
    try:
        os.replace(temporary, current)
    finally:
        if os.path.lexists(temporary):
            temporary.unlink()


def ensure_account(name, uid, runner):
    """Create the locked system user and group `name` with the fixed ID; never repurpose another account."""
    def lookup(function, value):
        try:
            return function(value)
        except KeyError:
            return None
    group, group_of_id = lookup(grp.getgrnam, name), lookup(grp.getgrgid, uid)
    user, user_of_id = lookup(pwd.getpwnam, name), lookup(pwd.getpwuid, uid)
    if ((group is not None and group.gr_gid != uid) or (group_of_id is not None and group_of_id.gr_name != name)
            or (user is not None and user.pw_uid != uid) or (user_of_id is not None and user_of_id.pw_name != name)):
        raise ValueError('the ID %d or the name %s belongs to another account' % (uid, name))
    if user is not None and (user.pw_gid != uid or user.pw_shell != '/usr/sbin/nologin'):
        raise ValueError('the account %s has an unexpected group or shell' % name)
    if group is not None and set(group.gr_mem) - {name}:
        raise ValueError('the group %s has other members' % name)
    if group is None:
        runner(['groupadd', '--system', '--gid', str(uid), name], check=True, capture_output=True, timeout=15)
    if user is None:
        runner(['useradd', '--system', '--uid', str(uid), '--gid', str(uid), '--no-create-home', '--home-dir', '/nonexistent',
                '--shell', '/usr/sbin/nologin', '--password', '*', name], check=True, capture_output=True, timeout=15)


def sandboxed(runner, uid, binds, argv):
    """Run `argv` once as `uid`, with read-only binds, no network and no capabilities.

    unshare and setpriv come with util-linux; unlike `systemd-run --wait` they
    need no D-Bus. The bind targets must exist (DIRECTORIES).
    """
    mounts = ''.join('mount --bind -o ro "$%d" "$%d" && ' % (2 * i + 1, 2 * i + 2) for i in range(len(binds)))
    script = (mounts + 'shift %d && exec setpriv --reuid=%d --regid=%d --clear-groups --no-new-privs '
              '--inh-caps=-all --bounding-set=-all -- "$@"' % (2 * len(binds), uid, uid))
    return runner(['unshare', '--mount', '--net', '--propagation', 'private', '--', 'sh', '-c', script, 'sh',
                   *(str(path) for bind in binds for path in bind), *argv],
                  stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=120)


def check_controller(payload, base, root, runner):
    """Let the new controller read the payload's configuration, its identity, its trust file and its token files,
    as the service will."""
    stage = Path(tempfile.mkdtemp(prefix='cuenca-controller-check.', dir=at(root, '/var/tmp')))
    try:
        stage_controller(payload / 'controller', stage)
        checked = sandboxed(runner, CONTROLLER_USER, [(stage, '/config'), (IDENTITY / 'controller', '/config/identity')],
                            [str(base / 'bin/cuenca-controller'), '--config', '/config/controller.json', '--check'])
    finally:
        shutil.rmtree(stage, ignore_errors=True)
    text = (checked.stderr or checked.stdout or '').strip()
    if checked.returncode == 1 and text.startswith('cuenca-controller:'):
        raise ValueError("the request controller's configuration is not valid: " + text[-500:])
    if checked.returncode != 0:
        raise ValueError("the request controller's configuration could not be checked (%d)" % checked.returncode)


CACHE_PENDING = 'pending export address update'


def check_cache(base, root, runner):
    """Return True, False for no configuration, CACHE_PENDING, or a refusal message."""
    if not at(root, CACHE_CONFIG / 'cache.json').is_file():
        return False
    # The mount point of the identity. A configuration of an earlier release has none.
    directory(at(root, CACHE_CONFIG / 'identity'), 0, 0, 0o755)
    checked = sandboxed(runner, CACHE_USER, [(CACHE_CONFIG, '/config'), (IDENTITY / 'cache', '/config/identity')],
                        [str(base / 'bin/cuenca-cache'), 'check', '--config', '/config/cache.json'])
    # Certificate warnings can precede the final diagnostic.
    lines = (checked.stderr or checked.stdout or '').strip().splitlines()
    last = lines[-1] if lines else ''
    if checked.returncode == 3 and last.startswith('cuenca-cache:'):
        return CACHE_PENDING
    if checked.returncode == 1 and last.startswith('cuenca-cache:'):
        # The cache service names credential files, never their content.
        return last[-500:]
    if checked.returncode != 0:
        raise ValueError('the cache service configuration could not be checked (%d): %s' % (checked.returncode, last[-300:]))
    return True


def private_key(root):
    """Keep the node's WireGuard key on the state volume and link it from /etc/wireguard; give the key.

    A replaced VM with the old volume keeps its key, so no peer changes. The
    first installation moves the key that the operator's key step made.
    """
    etc = at(root, '/etc/wireguard/cuenca.key')
    kept = at(root, WIREGUARD_KEY)
    current = None
    if etc.is_symlink():
        if os.readlink(etc) != str(WIREGUARD_KEY):
            raise ValueError('/etc/wireguard/cuenca.key links to another file')
    elif etc.exists():
        if not etc.is_file():
            raise ValueError('/etc/wireguard/cuenca.key is not a file')
        current = etc.read_text().strip()
    if os.path.lexists(kept):
        info = kept.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid():
            raise ValueError('the WireGuard key on the state volume is not a regular file of root')
        key = kept.read_text().strip()
        if current is not None and current != key:
            raise ValueError('/etc/wireguard/cuenca.key differs from the key on the state volume; keep the volume key')
    elif current is not None:
        key = current
        write(kept, (key + '\n').encode(), 0o600)
    else:
        raise ValueError('the control node has no WireGuard key')
    if not re.fullmatch(r'[A-Za-z0-9+/]{43}=', key):
        raise ValueError('invalid WireGuard key')
    os.chmod(kept, 0o600)
    if not etc.is_symlink():
        etc.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        temporary = etc.with_name('.cuenca.key-' + uuid.uuid4().hex)
        os.symlink(WIREGUARD_KEY, temporary)
        os.replace(temporary, etc)
    return key


def admin_status():
    """Call GET /v1/status of the controller's private API with the controller's own identity (role admin)."""
    identity = servicetls.identity(IDENTITY / 'controller')
    return servicetls.call(PRIVATE_URL + '/v1/status', identity=identity, receiver=identity[1].read_text(),
                           service='controller', timeout=5)


def wait_ready(runner, cache, status=admin_status, timeout=60):
    """The controller's private API answers the controller's own identity; the cache service runs."""
    deadline = time.monotonic() + timeout
    while True:
        active = runner(['systemctl', 'is-active', '--quiet', CONTROLLER_UNIT], capture_output=True, timeout=10).returncode == 0
        try:
            if active and isinstance(status(), dict):
                break
        except (OSError, ValueError, http.client.HTTPException):
            pass
        if time.monotonic() >= deadline:
            raise RuntimeError('the request controller did not become ready')
        time.sleep(0.5)
    if cache and runner(['systemctl', 'is-active', '--quiet', CACHE_UNIT], capture_output=True, timeout=10).returncode != 0:
        raise RuntimeError('the cache service is not active')


def require_root():
    if os.geteuid() != 0:
        raise ValueError('control installation requires root')


def install(payload, root=Path('/'), runner=subprocess.run, ready=wait_ready):
    require_root()
    payload, root = Path(payload), Path(root)
    # Checks: nothing on the machine changes until all of them pass.
    refuse_host_installation(root)
    if not os.path.ismount(at(root, STATE)) and not at(root, STATE_ON_ROOT_DISK).exists():
        raise ValueError('%s is not a mount point; mount the state volume there (docs/operators/operations.md, "Control node")' % STATE)
    control = read_control(payload, root)
    if not (payload / 'controller' / 'controller.json').is_file():
        raise ValueError('the payload has no controller configuration')
    wireguard = (payload / 'wireguard.conf').read_text()
    if wireguard.count('@PRIVATE_KEY@') != 1:
        raise ValueError('wireguard.conf needs one @PRIVATE_KEY@ placeholder')
    runner(['nft', '-c', '-f', str(payload / 'firewall.nft')], check=True, capture_output=True, timeout=30)
    files, source = read_artifact(payload / ARTIFACT, control['artifact_sha256'])
    catalog = (payload / 'native-lake-cache').is_dir()
    if catalog and 'toolchains' not in control:
        raise ValueError('a staged profile catalog needs the toolchains in control.json')
    for name, uid in ACCOUNTS.items():
        ensure_account(name, uid, runner)
    # A new release directory, an empty mount point and the key's place on the
    # volume change no running service.
    base = install_release(files, control['artifact_sha256'], root)
    directory(at(root, '/config'), 0, 0, 0o755)
    directory(at(root, WIREGUARD), 0, 0, 0o700)
    key = private_key(root)
    directory(at(root, IDENTITY), 0, 0, 0o755)
    identities(root)
    check_reserve(payload, root)
    check_controller(payload, base, root, runner)
    cache = check_cache(base, root, runner)
    if catalog:
        native_cache_config.plan(payload, control['toolchains'], True, destination=at(root, CATALOG))

    for unit in (CONTROLLER_UNIT, CACHE_UNIT):
        runner(['systemctl', 'stop', unit], capture_output=True, timeout=60)
    for path, uid, gid, mode in DIRECTORIES:
        directory(at(root, path), uid, gid, mode)
    # The operator's programs on the node import these modules (publisher_fleet.CONTROL_DEPLOYMENT).
    if HERE != at(root, CONTROL / 'deployment/host').resolve():
        configure.install_host_files(HERE, at(root, CONTROL))
    if catalog:
        # The operator's static catalog; a same-environment reinstall keeps every accepted map.
        native_cache_config.install(payload, control['toolchains'], True, destination=at(root, CATALOG), mint=True)
    # The cache service advances the accepted maps of the catalog.
    publisher_config.own_catalog(at(root, CATALOG))
    install_controller(payload, at(root, CONTROLLER_CONFIG), at(root, CONTROLLER_STATE))
    directory(at(root, FIREWALL.parent), 0, 0, 0o755)
    write(at(root, FIREWALL), (payload / 'firewall.nft').read_bytes(), 0o600)
    write(at(root, '/etc/wireguard/cuenca.conf'), wireguard.replace('@PRIVATE_KEY@', key).encode(), 0o600)
    units = {name: (HERE / 'systemd/control' / name).read_bytes() for name in (CONTROLLER_UNIT, CACHE_UNIT)}
    units['cuenca-firewall.service'] = (HERE / 'systemd/cuenca-firewall.service').read_bytes()
    for name, content in units.items():
        write(at(root, SYSTEMD / name), content, 0o644)
    point_current(root, control['artifact_sha256'])
    receipt = dict(version=1, instance_id=control['instance_id'], release=control['artifact_sha256'], source=source,
                   units={name: hashlib.sha256(content).hexdigest() for name, content in sorted(units.items())})
    write(at(root, RECEIPT), (json.dumps(receipt, sort_keys=True) + '\n').encode(), 0o600)

    runner(['systemctl', 'daemon-reload'], check=True, capture_output=True, timeout=30)
    runner(['systemctl', 'enable', *NETWORK_UNITS], check=True, capture_output=True, timeout=30)
    # The distribution's nftables unit flushes the ruleset when it stops; the Cuenca unit replaces it.
    runner(['systemctl', 'disable', '--now', 'nftables.service'], check=True, capture_output=True, timeout=30)
    runner(['systemctl', 'restart', *NETWORK_UNITS], check=True, capture_output=True, timeout=60)
    runner(['systemctl', 'enable', CONTROLLER_UNIT], check=True, capture_output=True, timeout=30)
    runner(['systemctl', 'restart', CONTROLLER_UNIT], check=True, capture_output=True, timeout=60)
    if cache is True:
        runner(['systemctl', 'enable', CACHE_UNIT], check=True, capture_output=True, timeout=30)
        runner(['systemctl', 'restart', CACHE_UNIT], check=True, capture_output=True, timeout=60)
    elif isinstance(cache, str):
        runner(['systemctl', 'disable', CACHE_UNIT], check=True, capture_output=True, timeout=30)
    ready(runner, cache is True)
    prune_releases(root, control['artifact_sha256'])
    result = dict(receipt, controller='ready', cache='active' if cache is True else 'not configured')
    if cache == CACHE_PENDING:
        result.update(cache=CACHE_PENDING)
    elif isinstance(cache, str):
        result.update(cache='configuration refused; run services cache', cache_message=cache)
    return result


def main(argv):
    if len(argv) != 1:
        sys.exit('usage: control_install.py PAYLOAD')
    os.umask(0o077)
    try:
        result = install(argv[0])
    except subprocess.CalledProcessError as error:
        # Command output can hold configuration details; name only the command.
        sys.exit('control installation failed: %s exited with %d' % (error.cmd[0], error.returncode))
    except (ValueError, RuntimeError, OSError) as error:
        sys.exit('control installation failed: %s' % error)
    print(json.dumps(result, sort_keys=True))


if __name__ == '__main__':
    main(sys.argv[1:])
