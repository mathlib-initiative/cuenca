#!/usr/bin/env python3
"""Install the read-only build observer on the control node. Builds continue.

The operator runs this program over SSH with a JSON payload on stdin: the pinned
observer source, its configuration and the dashboard's token. The observer listens on
a private address. An operator-supplied HTTPS reverse proxy or tunnel exposes it;
this installer creates neither. A separate dashboard reads the observer API with
the bearer token and receives no host or storage authority.

The observer runs as a dynamic user without capabilities. It reads no build
state: it calls the owners' observation routes with mutual TLS. Its files reach
the service only as systemd credentials:

  token                 the dashboard's bearer token for the observer API, a root-only
                        file in /etc/cuenca-observer/credentials
  identity-key          the observer's key and certificate on the state volume
  identity-certificate  (control_install.IDENTITY/observer), which the installer's
                        inspection makes
"""
import base64
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

FILES = {'build_observer.py', 'servicetls.py'}
# The configuration includes the certificates of all build machines.
MAX_INSTALL_BYTES = 4 * 1024 * 1024
SERVICE = 'cuenca-observer.service'
ETC = Path('/etc/cuenca-observer')
SECRETS = ETC / 'credentials'
RELEASES = Path('/opt/cuenca-observer/releases')
CREDENTIALS = '/run/credentials/' + SERVICE + '/'
# The observer's identity (control_install.IDENTITY/observer): systemd gives its files to the service.
IDENTITY = Path('/var/lib/cuenca-control/identity/observer')
IDENTITY_FILES = {'identity-key': 'key.pem', 'identity-certificate': 'cert.pem'}
# A machine name of the inventory (contracts.NAME).
NAME = re.compile(r'[a-z0-9][a-z0-9-]{0,63}\Z')
# Build state and the private files of other services stay out of the observer's view.
# The observer's own credential directory is root-only (0700); systemd copies its files.
HIDDEN = ('/var/lib/cuenca-control', '/etc/cuenca', '/etc/cuenca-control', '/etc/cuenca-controller', '/etc/cuenca-cache')


def atomic(path, content, mode):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    if path.is_symlink() or path.parent.resolve() != path.parent:
        raise ValueError('installation path is redirected')
    fd, temporary = tempfile.mkstemp(prefix='.observer-', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(content); stream.flush(); os.fsync(stream.fileno())
        os.chmod(temporary, mode); os.replace(temporary, path)
    finally:
        Path(temporary).unlink(missing_ok=True)


def credentials():
    """The systemd credentials of the observer: name and source file."""
    return dict({'token': SECRETS / 'token'}, **{name: IDENTITY / file for name, file in IDENTITY_FILES.items()})


def unit(base):
    """The observer's unit: a dynamic user without capabilities, with its token and identity as systemd credentials only."""
    loaded = ''.join('LoadCredential=' + name + ':' + str(path) + '\n' for name, path in credentials().items())
    hidden = ' '.join('-' + path for path in HIDDEN)
    return f'''[Unit]
Description=Read-only Cuenca build observer
Wants=network-online.target
After=network-online.target

[Service]
Type=simple
DynamicUser=yes
CapabilityBoundingSet=
AmbientCapabilities=
{loaded}ExecStart=/usr/bin/python3 {base}/build_observer.py --config {ETC}/config.json
Restart=on-failure
RestartSec=5
UMask=0077
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
InaccessiblePaths={hidden}
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectProc=invisible
RestrictSUIDSGID=yes
LockPersonality=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
MemoryMax=384M
TasksMax=32
CPUQuota=100%
LimitNOFILE=256

[Install]
WantedBy=multi-user.target
'''.encode()


def wait_http(address, port, path, status, timeout=30):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        connection = http.client.HTTPConnection(address, port, timeout=2)
        try:
            connection.request('GET', path)
            response = connection.getresponse()
            response.read(4096)
            if response.status == status: return
        except (OSError, http.client.HTTPException): pass
        finally: connection.close()
        time.sleep(0.5)
    raise RuntimeError('observer did not become ready')


def credential(value, what):
    if not isinstance(value, str) or not 32 <= len(value) <= 4096 or any(ord(c) < 33 or ord(c) > 126 for c in value):
        raise ValueError('invalid observer credential: ' + what)
    return value


def check_payload(payload):
    """Validate the payload; give the files, the dashboard's token and the configuration."""
    if not isinstance(payload, dict) or set(payload) != {'files', 'config', 'token'}:
        raise ValueError('invalid observer installation payload')
    if not isinstance(payload['files'], dict) or set(payload['files']) != FILES:
        raise ValueError('invalid observer release files')
    files = {name: base64.b64decode(content, validate=True) for name, content in payload['files'].items()}
    if any(len(content) > 256 * 1024 for content in files.values()):
        raise ValueError('observer release file exceeds bound')
    return files, credential(payload['token'], 'token'), payload['config']


def install(payload, runner=subprocess.run):
    if os.geteuid() != 0: raise ValueError('observer installation requires root')
    files, token, config = check_payload(payload)
    identity = hashlib.sha256(json.dumps({k: hashlib.sha256(v).hexdigest() for k, v in files.items()}, sort_keys=True).encode()).hexdigest()
    base = RELEASES / identity
    base.mkdir(parents=True, exist_ok=True, mode=0o755)
    for directory in (base, base.parent, base.parent.parent): directory.chmod(0o755)
    for name, content in files.items():
        path = base / name
        if path.exists() and path.read_bytes() != content: raise ValueError('immutable observer release differs')
        atomic(path, content, 0o644)
    ETC.mkdir(exist_ok=True, mode=0o755); ETC.chmod(0o755)
    SECRETS.mkdir(exist_ok=True, mode=0o700); SECRETS.chmod(0o700)
    if SECRETS.is_symlink() or SECRETS.resolve() != SECRETS:
        raise ValueError('observer credential directory is redirected')
    atomic(SECRETS / 'token', (token + '\n').encode(), 0o600)
    atomic(ETC / 'config.json', (json.dumps(config, sort_keys=True) + '\n').encode(), 0o644)
    # Validate the dormant release and configuration before activation.
    check = 'import sys,json;sys.path.insert(0,sys.argv[1]);import build_observer;build_observer.validate(json.load(open(sys.argv[2])))'
    runner(['/usr/bin/python3', '-c', check, str(base), str(ETC / 'config.json')], check=True, capture_output=True, timeout=15)
    content = unit(base)
    atomic('/etc/systemd/system/' + SERVICE, content, 0o644)
    runner(['systemctl', 'daemon-reload'], check=True)
    runner(['systemctl', 'enable', SERVICE], check=True, capture_output=True)
    runner(['systemctl', 'restart', SERVICE], check=True)
    runner(['systemctl', 'is-active', '--quiet', SERVICE], check=True)
    address, port = config['listen'].rsplit(':', 1)
    wait_http(address, int(port), '/', 401)
    return dict(service=SERVICE, release=identity, listen=config['listen'], read_only=True, dynamic_user=True,
                unit_sha256=hashlib.sha256(content).hexdigest(),
                machines=sorted(m['name'] for m in config['machines']))


def main():
    os.umask(0o077)
    raw = sys.stdin.buffer.read(MAX_INSTALL_BYTES + 1)
    if len(raw) > MAX_INSTALL_BYTES: raise ValueError('installation exceeds bound')
    print(json.dumps(install(json.loads(raw)), sort_keys=True))


if __name__ == '__main__': main()
