"""Install and reconcile the cache service (go/cmd/cuenca-cache) on the control node.

The operator's cache service configuration (cache-service.json of the cluster
directory), the current service view and the recorded certificates
(cluster_install.CERTIFICATES) give the service's configuration: every head and
worker host API with its certificate and installation identity, and the
controller. The cache service calls them with its own identity (role cache on a
host, the cache publisher on the controller). Only deployment uses SSH; the
service reaches hosts through their host APIs. The caller holds the operator
command lock. The bucket credential travels on SSH stdin only.
"""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys

NAME = re.compile(r'[a-z0-9][a-z0-9-]{0,63}\Z')
# Paths of the cache service inside its mount namespace (host/systemd/control/cuenca-cache.service).
CONTAINER_CONFIG = '/config'
# The trust file of the export API in the configuration directory: the controller has the role controller.
EXPORT_TRUST = 'export-trust.json'
# The longest wait for one host's publisher answer at an installation.
PROBE_SECONDS = 60
# A Lake platform per release architecture; it names platform-dependent revision maps.
PLATFORMS = {'amd64': 'x86_64-unknown-linux-gnu', 'arm64': 'aarch64-unknown-linux-gnu'}
# The explicit installation (services cache) initializes the service with the
# bucket credential from the secrets directory. `cache.json` appears on the
# control node only after one such installation succeeded; until then an
# ordinary apply leaves the service pending.
INITIALIZE = 'cuenca cluster --secrets DIR services cache'


def inventory_config(service, nodes, control_name, release, certificates):
    """The cache service configuration (cache.json, version 2) for the current membership.

    The cache service runs on the control node `control_name`, beside the
    controller, whose private API listens on loopback. Every build head
    (contracts.is_head) may publish; every build machine is a host. The
    certificates are the recorded ones (cluster_install.CERTIFICATES). The
    service's identity is mounted at /config/identity (cuenca-cache.service).
    """
    from cluster_install import certificate
    from contracts import is_head
    from control_install import EXPORT_LISTEN, PRIVATE_URL
    from host_identity import instance_id
    import servicetls

    if nodes[control_name]['role'] != 'control':
        raise ValueError('the cache service runs on the control node')
    platform = PLATFORMS.get(release.get('architecture', 'amd64'))
    if platform is None:
        raise ValueError('no Lake platform for the release architecture')
    for name, node in nodes.items():
        if node['role'] == 'worker' and not NAME.fullmatch(name):
            raise ValueError('invalid host name ' + name)
    hosts = {name: dict(url='https://' + node['overlay_ipv4'] + ':8090', certificate=certificate(certificates, name, 'host'),
                        instance_id=instance_id(node))
             for name, node in sorted(nodes.items()) if node['role'] == 'worker'}
    identity = CONTAINER_CONFIG + '/identity/'
    config = dict(version=2, listen=service['listen'], allow_cidr=service['allow_cidr'],
                  stores=service['stores'], build_records_store=service['build_records_store'], state='/state',
                  profiles=CONTAINER_CONFIG + '/native-lake-cache',
                  identity=dict(key=identity + servicetls.KEY_FILE, certificate=identity + servicetls.CERTIFICATE_FILE),
                  export_listen=EXPORT_LISTEN, export_trust=CONTAINER_CONFIG + '/' + EXPORT_TRUST,
                  controller=dict(url=PRIVATE_URL, certificate=certificate(certificates, control_name, 'controller')),
                  hosts=hosts, projects=service['projects'])
    config.update(toolchains=release['toolchains'], platform=platform,
                  heads=sorted(name for name, node in nodes.items() if is_head(node)))
    return config


def export_trust(certificates, control_name):
    """The trust file of the export API: the controller of the control node has the role controller."""
    from cluster_install import certificate
    return [dict(name=control_name + '/controller', role='controller', certificate=certificate(certificates, control_name, 'controller'))]


def probe_names(workers, installed, nodes, unavailable=()):
    """Probe reachable managed hosts and every new or changed member."""
    from owner_workers import owner_managed
    return sorted(name for name, entry in workers.items()
                  if installed.get(name) != entry or (name not in unavailable and not owner_managed(nodes[name])))


def store_credentials(fleet):
    """The store credentials of cache-service.json from the operator's secrets, by installed path.

    None when no source has a store secret: the control node then keeps its installed credentials.
    """
    import publisher_config
    files = publisher_config.credential_files(fleet.cache_service())
    if not any(fleet.secrets.has(secret) for secret in files.values()):
        return None
    return {installed: fleet.secrets.read(secret, 16384) for installed, secret in files.items()}


def reconcile_configured(fleet, require=False, nodes=None, unavailable=(), credentials=None, release=None):
    """Install or reconcile the cache service with the current membership.

    `nodes` is an explicit membership, for example the prospective service view of
    an owner-managed activation; by default the service view of the inventory.
    `unavailable` only exempts unchanged members from the readiness probe.
    `credentials` sends bucket credentials (store_credentials); without them the control node
    keeps its installed credentials, and a first installation fails.

    `release` is the release that an apply installs. The control node has no
    runtime of its own and takes it; without it, the deployed release
    (deployed.json), which an apply updates only after this step.

    Only `require` (the explicit `services cache`) initializes a control node
    without an installed cache service. Otherwise such a node gives
    `configured: False, pending: ...` and nothing changes on it; an installed
    service is reconciled, and its failures are errors.
    """
    from cluster_install import deployed_release, load_certificates
    import publisher_config
    from owner_workers import service_inventory
    service = fleet.cache_service()
    nodes = service_inventory(fleet) if nodes is None else nodes
    controls = [name for name, node in nodes.items() if node['role'] == 'control']
    if len(controls) != 1:
        raise ValueError('the cache service requires exactly one control node')
    control_name = controls[0]
    code = Path(__file__).read_text()

    def call(operation, request):
        response = fleet.ssh(nodes[control_name], ['python3', '-c', code, '--remote', operation],
                             input=json.dumps(request).encode(), capture_output=True, timeout=1800)
        return json.loads(response.stdout)
    found = call('inspect', {})
    if found['config'] is None and not require:
        print('The cache service is not initialized; run `' + INITIALIZE + '` once.', flush=True)
        return dict(configured=False, node=control_name, pending=INITIALIZE)
    if found['config'] is None and credentials is None:
        names = sorted(set(publisher_config.credential_files(service).values()))
        raise ValueError('the first installation of the cache service needs the secret ' + ', '.join(names)
                         + ': give --secrets DIR, set CUENCA_SECRETS or set its CUENCA_SECRET_ variable')
    if release is None:
        # The control node has no runtime: the release that apply deployed to the build machines.
        release = deployed_release(fleet.state)
        if release is None:
            raise ValueError('no deployed release; run apply first')
    certificates = load_certificates(fleet.state)
    cfg = inventory_config(service, nodes, control_name, release, certificates)
    request = dict(config=cfg, trust=export_trust(certificates, control_name),
                   probe=probe_names(cfg['hosts'], (found['config'] or {}).get('hosts') or {}, nodes, unavailable))
    if credentials is not None:
        if set(credentials) != set(publisher_config.credential_files(service)):
            raise ValueError('store credential paths differ from the service')
        request['credentials'] = {name: json.loads(value) for name, value in sorted(credentials.items())}
    receipt = call('install', request)
    return dict(configured=True, node=control_name, enrolled=sorted(cfg['hosts']), control=receipt)


def enroll(fleet, names, credentials=None):
    """Check that `names` are distinct workers, then reconcile the cache service with every configured worker."""
    nodes = fleet.inventory()
    if len(set(names)) != len(names) or any(name not in nodes or nodes[name]['role'] != 'worker' for name in names):
        raise ValueError('selected node is not a distinct worker')
    return reconcile_configured(fleet, require=True, credentials=credentials)


# Control node side: runs as root through `python3 -c` with the request on
# stdin. It uses the installed deployment code of the current release.

# The control node (host/control_install.py) keeps its deployment code and programs here and has no host configuration.
CONTROL_DEPLOYMENT = Path('/opt/cuenca-control/deployment/host')
CONTROL_CURRENT = Path('/opt/cuenca-control/current')


def control_run(uid, read_only, writable, argv, timeout):
    """Run a control program once as `uid` in a private mount namespace without network, as control_install does."""
    binds = [(source, target, '-o ro ') for source, target in read_only] + [(source, target, '') for source, target in writable]
    script = ''.join('mount --bind %s"$%d" "$%d" && ' % (option, 2 * i + 1, 2 * i + 2) for i, (_, _, option) in enumerate(binds))
    script += ('shift %d && exec setpriv --reuid=%d --regid=%d --clear-groups --no-new-privs --inh-caps=-all '
               '--bounding-set=-all -- "$@"' % (2 * len(binds), uid, uid))
    return subprocess.run(['unshare', '--mount', '--net', '--propagation', 'private', '--', 'sh', '-c', script, 'sh',
                           *(str(path) for source, target, _ in binds for path in (source, target)), *argv],
                          stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=timeout)


def trusted(path, directory=False):
    path = Path(path)
    if not path.is_absolute() or path.resolve() != path or path.stat().st_uid != 0 or path.stat().st_mode & 0o022:
        raise ValueError('untrusted deployment path: ' + str(path))
    if not (path.is_dir() if directory else path.is_file()):
        raise ValueError('invalid deployment path type: ' + str(path))
    return path


def remote(operation, request):
    if os.geteuid() != 0:
        raise ValueError('cache service deployment requires root')
    if not CONTROL_CURRENT.is_symlink() or Path('/etc/cuenca/config.json').exists():
        raise ValueError('the cache service runs on the control node; this machine is not one')
    sys.path.insert(0, str(trusted(CONTROL_DEPLOYMENT, True)))
    import publisher_config as policy
    import control_install
    config_root = policy.CACHE_CONFIG
    state, catalog = control_install.CACHE_STATE, control_install.CATALOG
    if operation == 'inspect':
        path = config_root / 'cache.json'
        return dict(config=json.loads(path.read_bytes()) if path.is_file() else None)
    if operation != 'install':
        raise ValueError('unknown cache service deployment operation')
    cfg = request['config']
    controller_file = control_install.CONTROLLER_CONFIG / 'controller.json'
    controller = json.loads(controller_file.read_bytes()) if controller_file.is_file() else {}
    if controller.get('cache_service', {}).get('url') != 'https://' + cfg['export_listen']:
        raise ValueError('the controller uses another cache export address; run apply --full first')
    release = dict(image='control:' + os.readlink(CONTROL_CURRENT).rsplit('/', 1)[-1])
    uid = policy.CACHE_USER

    def put(path, data, mode):
        policy.atomic(path, data, mode)
        os.chown(path, uid, uid)
    config_root.mkdir(mode=0o755, exist_ok=True)
    os.chown(config_root, 0, 0)
    os.chmod(config_root, 0o755)
    expected_credentials = policy.credential_files(cfg)
    supplied = request.get('credentials')
    if supplied is not None and (not isinstance(supplied, dict) or set(supplied) != set(expected_credentials)):
        raise ValueError('store credentials differ from the service')
    credentials = {}
    for name in expected_credentials:
        if supplied is None:
            existing = config_root / Path(name).name
            if not existing.is_file() or existing.is_symlink():
                raise ValueError('the cache service needs the bucket credential: run services cache with its secret')
            value = json.loads(existing.read_bytes())
        else:
            value = supplied[name]
        if (not isinstance(value, dict) or set(value) != {'access_key', 'secret_key'}
                or any(not isinstance(v, str) or not v or ':' in v or any(ord(c) < 33 or ord(c) > 126 for c in v)
                       for v in value.values())):
            raise ValueError('invalid bucket credential')
        credentials[name] = value
    # The mount points of the profile catalog and the identity inside the read-only configuration.
    (config_root / 'native-lake-cache').mkdir(mode=0o755, exist_ok=True)
    (config_root / 'identity').mkdir(mode=0o755, exist_ok=True)
    for name, value in credentials.items():
        put(config_root / Path(name).name, json.dumps(value).encode(), 0o600)
    # The running service reads the trust file again for each new connection; the file is replaced in one rename.
    policy.servicetls.write_trust(config_root / EXPORT_TRUST, request['trust'])
    # The new configuration stays staged until its check succeeds.
    staged = config_root / 'cache.next.json'
    put(staged, (json.dumps(cfg, indent=2, sort_keys=True) + '\n').encode(), 0o644)
    state.mkdir(mode=0o700, exist_ok=True)
    os.chown(state, uid, uid)
    policy.own_catalog(catalog)
    # Every new or changed host must answer the cache service's identity (role cache). The running controller and
    # cache service still call the hosts, so a probe can meet another publisher operation.
    identity = control_install.IDENTITY / 'cache'
    for name in sorted(request.get('probe', [])):
        policy.wait_publisher(cfg['hosts'][name]['url'], [entry['cache_key'] for entry in cfg['toolchains'].values()],
                              PROBE_SECONDS, policy.servicetls.identity(identity), cfg['hosts'][name]['certificate'])
    # The cache service's program of this release checks the staged configuration as the service's user.
    checked = control_run(uid, [(config_root, '/config'), (identity, '/config/identity')],
                          [(catalog, '/config/native-lake-cache'), (state, '/state')],
                          [str(CONTROL_CURRENT / 'bin/cuenca-cache'), 'check', '--config', '/config/' + staged.name], 120)
    if checked.returncode != 0:
        raise ValueError('cache service configuration check failed: ' + checked.stderr.strip()[-500:])
    subprocess.run(['systemctl', 'stop', 'cuenca-cache.service'], capture_output=True, timeout=60)
    os.replace(staged, config_root / 'cache.json')
    subprocess.run(['systemctl', 'enable', 'cuenca-cache.service'], check=True, capture_output=True, timeout=30)
    subprocess.run(['systemctl', 'restart', 'cuenca-cache.service'], check=True, capture_output=True, timeout=60)
    subprocess.run(['systemctl', 'is-active', '--quiet', 'cuenca-cache.service'], check=True, capture_output=True, timeout=30)
    return dict(service='cuenca-cache.service', release=release['image'], hosts=sorted(cfg['hosts']),
                config_sha256=hashlib.sha256((config_root / 'cache.json').read_bytes()).hexdigest())


if __name__ == '__main__':
    try:
        if len(sys.argv) != 3 or sys.argv[1] != '--remote':
            raise ValueError('use cuenca cluster services cache')
        data = sys.stdin.buffer.read(4*1024*1024+1)
        if len(data) > 4*1024*1024:
            raise ValueError('cache service deployment request exceeds bound')
        print(json.dumps(remote(sys.argv[2], json.loads(data)), sort_keys=True))
    except Exception as exc:
        # A request can contain the bucket credential; print only the class
        # and the deployment's own message, never request data.
        message = str(exc) if isinstance(exc, ValueError) and 'credential' not in str(exc).lower() else type(exc).__name__
        print('cache service deployment failed: ' + message, file=sys.stderr)
        sys.exit(1)
