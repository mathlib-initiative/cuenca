#!/usr/bin/env python3
"""Install the pinned Cloudflare Tunnel connector of the controller's public API on the control node.

The connector forwards only /v1/repo-builds, /v1/sessions and /v1/auth to the controller's public
listener (127.0.0.1:8097). Its service is cuenca-intake-tunnel.service.
"""
import base64
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import re
import stat
import subprocess
import sys
import tempfile
import time
import uuid

VERSION = '2026.11.2'
ASSETS = {
    'amd64': (40334417, '56f13335143ec0e22772963290683a84a04114a35ec64cbc794a4d39ff9bb8cf'),
    'arm64': (37820665, '04a7b7f08bce85d56b26ffe1fdbfbb21a074495a363d16f0783c40e25b5c5281'),
}
SERVICE = 'cuenca-intake-tunnel.service'
ORIGIN = 'http://127.0.0.1:8097'
METRICS_PORT = 20247
ROUTE = r'^/v1/(repo-builds|sessions|auth)(/.*)?$'
MAX_HEADER = 16384


class ActivationFailure(RuntimeError):
    """Sanitized activation outcome, safe to report without subprocess output."""


def check_hostname(host):
    if (not isinstance(host, str) or len(host) > 253 or host != host.lower() or '.' not in host
            or any(not re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?', part) for part in host.split('.'))):
        raise ValueError('tunnel hostname must be an exact DNS name')
    return host


def validate(config, credentials):
    if not isinstance(config, dict) or set(config) != {'hostname', 'tunnel_id', 'account_id', 'architecture'}:
        raise ValueError('invalid intake tunnel configuration')
    check_hostname(config['hostname'])
    if (not isinstance(config['tunnel_id'], str) or str(uuid.UUID(config['tunnel_id'])) != config['tunnel_id']
            or not re.fullmatch(r'[a-f0-9]{32}', config['account_id']) or config['architecture'] not in ASSETS):
        raise ValueError('invalid tunnel identity or architecture')
    if not isinstance(credentials, dict) or set(credentials) != {'AccountTag', 'TunnelID', 'TunnelSecret'}:
        raise ValueError('invalid tunnel credentials')
    if credentials['AccountTag'] != config['account_id'] or credentials['TunnelID'] != config['tunnel_id']:
        raise ValueError('tunnel credentials do not match configuration')
    try:
        secret = base64.b64decode(credentials['TunnelSecret'], validate=True)
        if len(secret) != 32: raise ValueError()
    except Exception:
        raise ValueError('tunnel credentials need a 32-byte secret') from None
    return config


def canonical(value):
    return (json.dumps(value, sort_keys=True, separators=(',', ':')) + '\n').encode()


def directory(path, mode):
    path.mkdir(parents=True, mode=mode, exist_ok=True)
    info = path.stat()
    if path.resolve() != path or not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid():
        raise ValueError('untrusted tunnel installation directory')
    path.chmod(mode)


def read_owned(path, maximum=65536):
    if not path.exists() and not path.is_symlink(): return None
    info = path.lstat()
    if (path.resolve() != path or not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid()
            or info.st_mode & 0o022 or info.st_size > maximum):
        raise ValueError('untrusted tunnel installation file')
    return path.read_bytes()


def write(path, data, mode):
    previous = read_owned(path, max(len(data), 65536))
    if previous == data and stat.S_IMODE(path.stat().st_mode) == mode: return
    fd, name = tempfile.mkstemp(prefix='.tunnel-', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(data); stream.flush(); os.fsync(stream.fileno())
        os.chmod(name, mode); os.replace(name, path)
        fd = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try: os.fsync(fd)
        finally: os.close(fd)
    finally: Path(name).unlink(missing_ok=True)


def configuration(config):
    # JSON is a YAML subset. Only the fixed public API can reach the origin.
    return canonical({'tunnel': config['tunnel_id'],
        'credentials-file': '/run/credentials/' + SERVICE + '/tunnel.json',
        'metrics': '127.0.0.1:' + str(METRICS_PORT),
        'ingress': [{'hostname': config['hostname'], 'path': ROUTE, 'service': ORIGIN,
                     'originRequest': {'connectTimeout': '5s'}}, {'service': 'http_status:404'}]})


def unit(base):
    return f'''[Unit]
Description=HTTPS transport for the cuenca controller's public API
Wants=network-online.target
After=network-online.target cuenca-controller.service
ConditionPathExists=/etc/cuenca-intake-tunnel/credentials.json

[Service]
Type=simple
DynamicUser=yes
LoadCredential=tunnel.json:/etc/cuenca-intake-tunnel/credentials.json
ExecStart={base}/cloudflared tunnel --config {base}/config.json --no-autoupdate run
Restart=on-failure
RestartSec=5
TimeoutStopSec=40
UMask=0077
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
LockPersonality=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
MemoryMax=256M
TasksMax=64
LimitNOFILE=4096
CPUQuota=100%

[Install]
WantedBy=multi-user.target
'''.encode()


def get_status(port, path):
    connection = http.client.HTTPConnection('127.0.0.1', port, timeout=2)
    try:
        connection.request('GET', path)
        response = connection.getresponse()
        response.read(4096)
        return response.status
    finally: connection.close()


def healthy(runner=subprocess.run, timeout=60):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        active = runner(['systemctl', 'is-active', '--quiet', SERVICE], check=False, capture_output=True, timeout=5)
        try:
            if active.returncode == 0 and get_status(METRICS_PORT, '/ready') == 200:
                return
        except (OSError, http.client.HTTPException): pass
        time.sleep(min(1, max(0, deadline - time.monotonic())))
    raise RuntimeError('tunnel connector readiness timed out')


def activate(unit_path, receipt_path, desired_unit, desired_receipt, runner=subprocess.run, readiness=healthy):
    previous_unit = read_owned(unit_path)
    previous_receipt = read_owned(receipt_path)
    was_active = runner(['systemctl', 'is-active', '--quiet', SERVICE], check=False, capture_output=True, timeout=5).returncode == 0
    was_enabled = runner(['systemctl', 'is-enabled', '--quiet', SERVICE], check=False, capture_output=True, timeout=5).returncode == 0
    changed = previous_unit != desired_unit or previous_receipt != canonical(desired_receipt)
    try:
        write(unit_path, desired_unit, 0o644)
        runner(['systemctl', 'daemon-reload'], check=True, capture_output=True, timeout=15)
        runner(['systemctl', 'enable', SERVICE], check=True, capture_output=True, timeout=15)
        runner(['systemctl', 'restart' if changed else 'start', SERVICE], check=True, capture_output=True, timeout=45)
        readiness(runner)
        write(receipt_path, canonical(desired_receipt), 0o600)
    except Exception:
        # Restore only the connector. Do not restart the controller or a build service.
        rollback_ok = True
        operations = [['systemctl', 'stop', SERVICE]]
        for args in operations:
            try: runner(args, check=True, capture_output=True, timeout=45)
            except Exception: rollback_ok = False
        try:
            if not was_enabled:
                runner(['systemctl', 'disable', SERVICE], check=True, capture_output=True, timeout=15)
            if previous_unit is None: unit_path.unlink(missing_ok=True)
            else: write(unit_path, previous_unit, 0o644)
            if previous_receipt is None: receipt_path.unlink(missing_ok=True)
            else: write(receipt_path, previous_receipt, 0o600)
            runner(['systemctl', 'daemon-reload'], check=True, capture_output=True, timeout=15)
            if was_enabled: runner(['systemctl', 'enable', SERVICE], check=True, capture_output=True, timeout=15)
            if was_active: runner(['systemctl', 'start', SERVICE], check=True, capture_output=True, timeout=45)
        except Exception: rollback_ok = False
        raise ActivationFailure('tunnel activation failed; previous connector configuration restored' if rollback_ok
                                else 'tunnel activation failed; connector rollback requires attention') from None


def install(payload, stream, root=Path('/'), runner=subprocess.run, readiness=healthy):
    if not isinstance(payload, dict) or set(payload) != {'version', 'config', 'credentials'} or payload['version'] != 1:
        raise ValueError('invalid tunnel install payload')
    config = validate(payload['config'], payload['credentials'])
    architecture = {'x86_64': 'amd64', 'aarch64': 'arm64'}.get(platform.machine())
    if architecture != config['architecture']: raise ValueError('tunnel binary architecture differs from host')
    # Do not expose an absent public API or a listener that does not enforce auth.
    if get_status(8097, '/v1/repo-builds/ready') != 401: raise ValueError('authenticated loopback public API is not ready')
    releases = root/'opt/cuenca-intake-tunnel/releases'
    private = root/'etc/cuenca-intake-tunnel'
    for path, mode in ((releases.parent, 0o755), (releases, 0o755), (private, 0o700)):
        directory(path, mode)
    credential_path = private/'credentials.json'
    credentials = canonical(payload['credentials'])
    prior_credentials = read_owned(credential_path)
    if prior_credentials is not None and prior_credentials != credentials:
        raise ValueError('tunnel credential replacement requires an explicit rotation')
    cfg = configuration(config)
    identity = hashlib.sha256(canonical({'config': config, 'rendered_config': hashlib.sha256(cfg).hexdigest(), 'binary': ASSETS[architecture],
                                        'unit_template': unit(Path('/PINNED-RELEASE')).decode()})).hexdigest()
    base = releases/identity
    size, expected = ASSETS[architecture]
    with tempfile.TemporaryDirectory(prefix='.tunnel-', dir=releases) as temporary:
        stage = Path(temporary); binary = stage/'cloudflared'; digest = hashlib.sha256(); remaining = size
        with binary.open('wb') as output:
            while remaining:
                chunk = stream.read(min(1024*1024, remaining))
                if not chunk: raise ValueError('truncated tunnel binary')
                output.write(chunk); digest.update(chunk); remaining -= len(chunk)
            output.flush(); os.fsync(output.fileno())
        if stream.read(1) or digest.hexdigest() != expected: raise ValueError('tunnel binary checksum differs')
        binary.chmod(0o755); write(stage/'config.json', cfg, 0o644)
        result = runner([str(binary), '--version'], check=True, capture_output=True, timeout=10)
        if not result.stdout.decode().startswith('cloudflared version ' + VERSION + ' '):
            raise ValueError('tunnel binary version differs')
        runner([str(binary), 'tunnel', '--config', str(stage/'config.json'), 'ingress', 'validate'],
               check=True, capture_output=True, timeout=10)
        if base.exists():
            directory(base, 0o755)
            if read_owned(base/'config.json') != cfg or hashlib.sha256(read_owned(base/'cloudflared', size)).hexdigest() != expected:
                raise ValueError('immutable tunnel release differs')
        else:
            stage.chmod(0o755); stage.rename(base)
    write(credential_path, credentials, 0o600)
    desired_unit = unit(base)
    receipt = {'version': 1, 'release': identity, 'hostname': config['hostname'], 'tunnel_id': config['tunnel_id'],
               'cloudflared_version': VERSION, 'binary_sha256': expected, 'origin': ORIGIN,
               'unit_sha256': hashlib.sha256(desired_unit).hexdigest(),
               'config_sha256': hashlib.sha256(cfg).hexdigest(), 'connector_ready': True,
               'public_https_verified': False}
    activate(root/'etc/systemd/system'/SERVICE, private/'install.json', desired_unit, receipt, runner, readiness)
    return receipt


def main():
    if os.geteuid() != 0: raise ValueError('tunnel installation requires root operator authentication')
    os.umask(0o077)
    header = sys.stdin.buffer.readline(MAX_HEADER + 1)
    if len(header) > MAX_HEADER or not header.endswith(b'\n'): raise ValueError('invalid tunnel install header')
    result = install(json.loads(header), sys.stdin.buffer)
    print(json.dumps(result, sort_keys=True))


if __name__ == '__main__':
    try: main()
    except ActivationFailure as error:
        print(str(error), file=sys.stderr)
        sys.exit(1)
    except Exception:
        # subprocess output can contain configuration details; keep it private.
        print('intake tunnel installation failed; inspect the connector on the control node', file=sys.stderr)
        sys.exit(1)
