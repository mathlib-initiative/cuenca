"""Provider-independent deployment commands of the Cuenca tools release.

Users submit builds with the standalone Go client (`cuenca-client`).
"""
from pathlib import Path
import subprocess
import sys

# Commands of the tools release: cluster administration, and the owner's own worker installation.
SCRIPTS = {'cluster': 'cluster.py', 'worker': 'worker.py'}
USAGE = 'usage: cuenca {cluster,worker} ...'


def main():
    if len(sys.argv) < 2 or sys.argv[1] not in SCRIPTS:
        print(USAGE, file=sys.stderr)
        print('Build requests use the standalone cuenca-client binary.', file=sys.stderr)
        return 2
    root = Path(__file__).resolve().parents[2]
    script = root/'deploy/scripts'/SCRIPTS[sys.argv[1]]
    if not script.is_file():
        raise SystemExit('This command needs the Cuenca tools release')
    return subprocess.call([sys.executable, '-B', str(script), *sys.argv[2:]])
