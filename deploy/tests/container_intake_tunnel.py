#!/usr/bin/env python3
"""Check the ingress rules of the connector. Run it in a container without network that holds only the
installer, this file and the pinned cloudflared binary."""
import hashlib
import os
from pathlib import Path
import subprocess
import sys
import tempfile

sys.path.insert(0, '/fixture')
import intake_tunnel_install as tunnel

binary = Path('/fixture/cloudflared-linux-arm64')
expected = tunnel.ASSETS['arm64'][1]
assert os.getuid() == 10001
assert hashlib.sha256(binary.read_bytes()).hexdigest() == expected
with tempfile.TemporaryDirectory() as directory:
    config = Path(directory)/'config.json'
    config.write_bytes(tunnel.configuration(dict(hostname='build.example.org',
        tunnel_id='11111111-1111-4111-8111-111111111111', account_id='a'*32, architecture='arm64')))
    base = [str(binary), 'tunnel', '--config', str(config), 'ingress']
    subprocess.run(base+['validate'], check=True, capture_output=True, timeout=10)
    cases = [('https://build.example.org/v1/repo-builds', 0),
             ('https://build.example.org/v1/repo-builds/run-1/cache/map', 0),
             ('https://build.example.org/v1/sessions', 0),
             ('https://build.example.org/v1/sessions/fix-1', 0),
             ('https://build.example.org/v1/auth/config', 0),
             ('https://build.example.org/v1/sessions-extra', 1),
             ('https://build.example.org/v1/authentication', 1),
             ('https://build.example.org/v1/repo-buildsevil', 1),
             ('https://other.example.org/v1/repo-builds', 1)]
    for url, index in cases:
        result = subprocess.run(base+['rule', url], check=True, capture_output=True, text=True, timeout=10)
        assert 'Matched rule #'+str(index) in result.stdout, url
print(f'cloudflared: validation and {len(cases)} ingress checks passed as UID 10001')
