"""Worker topology. Only operator-signed data can reach the network installer."""
import base64
from contextlib import contextmanager
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import prerequisites
import servicetls
from contracts import NAME
from host_identity import is_instance_id

HOST_PORT = 8090
LIMIT = 8 * 1024**2
ETC = Path('/etc/cuenca')
INBOX = Path('/var/lib/cuenca/topology.pending')


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':')).encode()


def digest(data):
    return hashlib.sha256(data).hexdigest()


def verify(data, signature, public):
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        (root / 'public.pem').write_text(public)
        (root / 'signature').write_bytes(base64.b64decode(signature, validate=True))
        (root / 'snapshot').write_bytes(data)
        result = subprocess.run(['openssl', 'pkeyutl', '-verify', '-rawin', '-pubin',
                                 '-inkey', root / 'public.pem', '-sigfile', root / 'signature',
                                 '-in', root / 'snapshot'], capture_output=True)
        if result.returncode:
            raise ValueError('invalid topology signature')


def address(value):
    ip = ipaddress.IPv4Address(value)
    if str(ip) != value or ip.is_unspecified or ip.is_loopback or ip.is_multicast:
        raise ValueError('invalid peer address')
    return value


def render(data, pin, config, admin):
    """Return the three network files. SSH policy and the admin role stay local."""
    view = json.loads(data)
    if (set(view) != {'version', 'cluster', 'revision', 'audience', 'members', 'callers'}
            or view['version'] != 1 or view['cluster'] != digest(pin['public'].encode())
            or view['audience'] != pin['audience'] or type(view['revision']) is not int
            or view['revision'] < 1 or not isinstance(view['members'], dict)):
        raise ValueError('wrong topology scope')
    name = pin['name']
    network, keys, addresses = {}, {}, set()
    for peer, item in view['members'].items():
        if (not NAME.fullmatch(peer) or set(item) != {'id', 'key', 'overlay', 'endpoint'}
                or not is_instance_id(item['id']) or not re.fullmatch(r'[A-Za-z0-9+/]{43}=', item['key'])
                or item['overlay'] in addresses):
            raise ValueError('invalid topology peer')
        addresses.add(item['overlay'])
        network[peer] = dict(overlay_ipv4=address(item['overlay']), public_ipv4=address(item['endpoint']))
        keys[peer] = item['key']
    own = view['members'].get(name)
    if (not own or own['id'] != config['instance_id'] or own['key'] != pin['key']
            or own['overlay'] != config['overlay_ipv4'] or admin['role'] != 'admin'
            or admin['name'] != name + '/host'):
        raise ValueError('topology is for a different worker')
    network[name] = config
    trust = servicetls.check_trust([admin, *view['callers']])
    for entry in trust[1:]:
        machine, service = entry['name'].split('/')
        role = entry['role']
        if (machine not in network or machine == name or role not in ('head', 'controller', 'cache', 'observer')
                or service != ('host' if role == 'head' else role)):
            raise ValueError('invalid topology caller')
    for role in ('controller', 'cache', 'observer'):
        if sum(e['role'] == role for e in trust) != 1:
            raise ValueError('missing control identity')
    return view['revision'], wireguard(name, network, keys), firewall(config, network), trust


def reconcile(envelope, etc=ETC, apply=None):
    """The inbox is writable by the build user. Never follow its paths or run its code."""
    pin = json.loads((etc / 'topology-pin.json').read_bytes())
    receipt = etc / 'topology.json'
    old = json.loads(receipt.read_bytes())
    data = base64.b64decode(envelope['data'], validate=True)
    sha = digest(data)
    if sha != envelope['sha256']:
        raise ValueError('invalid topology digest')
    if old['complete'] and sha == old['sha256']:
        return
    verify(data, envelope['signature'], pin['public'])
    config = json.loads((etc / 'config.json').read_bytes())
    admin, = [e for e in json.loads((etc / 'trust.json').read_bytes()) if e['role'] == 'admin']
    rev, wg, nft, trust = render(data, pin, config, admin)
    if rev != envelope['revision'] or rev < old['revision'] or (rev == old['revision'] and sha != old['sha256']):
        raise ValueError('stale or conflicting topology')
    record = dict(revision=rev, sha256=sha, complete=False)
    with tempfile.TemporaryDirectory() as temp:
        payload = Path(temp)
        (payload / 'wireguard.conf').write_text(wg)
        (payload / 'firewall.nft').write_text(nft)
        servicetls.atomic_write(receipt, canonical(record), 0o644)
        if apply is None:
            from configure import install_network
            apply = install_network
        apply(payload, trust)
    servicetls.atomic_write(receipt, canonical(dict(record, complete=True)), 0o644)


@contextmanager
def locked(etc=ETC):
    if not (etc / 'topology-pin.json').exists():
        yield  # No updater on a head or before first enrollment.
        return
    with (etc / '.topology.lock').open('a') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        yield


def check_install(payload, etc=ETC):
    """An invitation can be older than the configuration already delivered."""
    pin = etc / 'topology-pin.json'
    if not pin.exists():
        return
    incoming = payload / 'topology-pin.json'
    if not incoming.exists():
        if (etc / 'invitation.json').exists():
            raise ValueError('the invitation lacks the installed topology pin')
        return  # Managed machine becoming a head during a full installation.
    if json.loads(incoming.read_bytes()) != json.loads(pin.read_bytes()):
        raise ValueError('the topology pin changed; enroll this machine again')
    if (etc / 'topology.json').exists():
        old = json.loads((etc / 'topology.json').read_bytes())
        new = json.loads((payload / 'topology.json').read_bytes())
        if new['revision'] < old['revision'] or (new['revision'] == old['revision'] and new['sha256'] != old['sha256']):
            raise ValueError('stale or conflicting topology in installation')


def process(path=INBOX, etc=ETC):
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except FileNotFoundError:
        return
    with os.fdopen(fd, 'rb') as stream:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != 10001 or info.st_size > LIMIT:
            raise ValueError('invalid topology inbox')
        raw = stream.read(LIMIT + 1)
        if len(raw) > LIMIT:
            raise ValueError('oversized topology')
    with locked(etc):
        envelope = json.loads(raw)
        # A full installation can supersede the last staged update. The
        # build user owns this inbox, so never unlink or rewrite its path.
        if envelope['revision'] < json.loads((etc / 'topology.json').read_bytes())['revision']:
            return
        reconcile(envelope, etc)


def private_link(a, b):
    """True when two nodes reach each other over a shared private network."""
    return "private_network" in a and a.get("private_network") == b.get("private_network")


def endpoint(source, target):
    """The address at which `source` reaches `target` for WireGuard."""
    return target["private_ipv4"] if private_link(source, target) else target["public_ipv4"]


def firewall(node, inventory, control_ports=()):
    """The nftables ruleset of a node. The overlay reaches only the TCP ports of the cluster's services.

    A control node accepts overlay TCP on `control_ports`. A build machine accepts it on the
    host service port and on the ports of the build workers and the build coordinator, which
    listen on ephemeral ports (prerequisites.WORKER_PORTS). SSH comes only from the operator
    networks."""
    operators = ", ".join(node["operator_cidrs"])
    peers = ", ".join(endpoint(node, n) for n in inventory.values())
    overlay = ", ".join(n["overlay_ipv4"] for n in inventory.values())
    port = node.get("ssh_port", 22)
    if node["role"] == "control":
        # The controller listens on loopback; the overlay reaches only the listed services.
        ports = ", ".join(str(port) for port in sorted(set(control_ports)))
    else:
        low, high = prerequisites.WORKER_PORTS
        if port == HOST_PORT or low <= port <= high:
            raise ValueError("ssh_port must not be %d or in %d-%d: the overlay reaches those ports" % (HOST_PORT, low, high))
        ports = "%d, %d-%d" % (HOST_PORT, low, high)
    services = f'iifname "cuenca" ip saddr {{ {overlay} }} tcp dport {{ {ports} }} accept' if ports else ""
    return f'''destroy table inet cuenca
 table inet cuenca {{
  chain input {{
    type filter hook input priority -10; policy drop;
    iifname "lo" accept
    ct state established,related accept
    ip protocol icmp accept
    meta l4proto ipv6-icmp accept
    udp sport 67 udp dport 68 accept
    ip saddr {{ {operators} }} tcp dport {port} accept
    ip saddr {{ {peers} }} udp dport 51820 accept
    {services}
  }}
}}
'''


def wireguard(name, inventory, public_keys):
    node = inventory[name]
    config = f'[Interface]\nAddress = {node["overlay_ipv4"]}/32\nListenPort = 51820\nPrivateKey = @PRIVATE_KEY@\nMTU = 1380\n'
    for peer, info in sorted(inventory.items()):
        if peer != name:
            key = public_keys[peer]
            if not re.fullmatch(r"[A-Za-z0-9+/]{43}=", key):
                raise ValueError("invalid WireGuard public key")
            config += f'\n[Peer]\nPublicKey = {key}\nAllowedIPs = {info["overlay_ipv4"]}/32\nEndpoint = {endpoint(node, info)}:51820\nPersistentKeepalive = 25\n'
    return config



if __name__ == '__main__':
    try:
        process()
    except Exception as error:
        # The inbox belongs to the build user. Never log its contents.
        sys.exit('Topology update failed (' + type(error).__name__ + ')')
