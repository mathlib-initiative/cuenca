"""Create immutable, signed peer views, one per network. Only the deployment operator has the signing key."""
import base64
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile

from contracts import is_head
import servicetls
from topology import LIMIT, canonical, digest, endpoint

ISSUED = 'topology-issued.json'
APPLIED = 'topology-applied.json'
KEY = 'topology-key.pem'


def load(state, filename=APPLIED):
    path = Path(state) / filename
    return json.loads(path.read_bytes()) if path.exists() else {}


def store(state, filename, value):
    servicetls.atomic_write(Path(state) / filename, canonical(value))


def openssl(*args):
    return subprocess.run(['openssl', *args], check=True, capture_output=True).stdout


def check_support():
    """Exercise the required algorithm without writing a deployment key."""
    try:
        openssl('genpkey', '-algorithm', 'ML-DSA-87')
    except (OSError, subprocess.CalledProcessError) as error:
        raise ValueError('the operator needs OpenSSL 3.5 or later with ML-DSA-87 support') from error


def sign(key, data):
    with tempfile.NamedTemporaryFile() as stream:
        stream.write(data)
        stream.flush()
        return openssl('pkeyutl', '-sign', '-rawin', '-inkey', key, '-in', stream.name)


def issue(state, roster, inventory, keys, certificates):
    """Sign the views of the roster and save them before the first transfer. A retry can skip a revision but never reuses one."""
    previous = load(state, ISSUED)
    key = Path(state) / KEY
    if not os.path.lexists(key):
        if previous or (Path(state) / APPLIED).exists():
            raise ValueError('restore the missing topology signing key')
        servicetls.atomic_write(key, openssl('genpkey', '-algorithm', 'ML-DSA-87'))
    info = key.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
        raise ValueError('topology signing key must be a private regular file')
    public = openssl('pkey', '-in', key, '-pubout').decode()
    if previous and previous['public'] != public:
        raise ValueError('the topology signing key changed')
    if previous and previous['roster'] == roster:
        return previous
    control, = [name for name, node in inventory.items() if node['role'] == 'control']
    heads = sorted(n for n, node in inventory.items() if is_head(node))
    callers = [dict(name=n + '/host', role='head', certificate=certificates[n]['host']) for n in heads]
    callers += [dict(name=control + '/' + role, role=role, certificate=certificates[control][role])
                for role in ('controller', 'cache', 'observer')]
    views, targets = {}, {}
    for name, node in sorted(inventory.items()):
        if name == control or name in heads:
            continue
        audience = 'lan:' + node['private_network'] if 'private_network' in node else 'public'
        targets[name] = audience
        if audience in views:
            continue
        members = {n: dict(id=item['instance_id'], key=keys[n], overlay=item['overlay_ipv4'],
                           endpoint=endpoint(node, item)) for n, item in inventory.items()}
        data = canonical(dict(version=1, cluster=digest(public.encode()), revision=roster['revision'],
                              audience=audience, members=members, callers=callers))
        packet = dict(revision=roster['revision'], sha256=digest(data),
                      data=base64.b64encode(data).decode(), signature=base64.b64encode(sign(key, data)).decode())
        if len(canonical(packet)) > LIMIT:
            raise ValueError('signed topology exceeds transport size')
        views[audience] = packet
    issued = dict(public=public, roster=roster, views=views, targets=targets)
    store(state, ISSUED, issued)
    return issued


def bootstrap(issued, name, key):
    audience = issued['targets'][name]
    view = issued['views'][audience]
    return dict(public=issued['public'], name=name, key=key, audience=audience,
                revision=view['revision'], sha256=view['sha256'])


def stage(payload, bootstrap):
    for filename, value in (
            ('topology-pin.json', {k: bootstrap[k] for k in ('public', 'name', 'key', 'audience')}),
            ('topology.json', dict(revision=bootstrap['revision'], sha256=bootstrap['sha256'], complete=True))):
        (payload / filename).write_bytes(canonical(value))
