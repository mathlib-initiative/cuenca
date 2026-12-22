"""Service code stays readable when an owner installs with a private umask."""
import os
from pathlib import Path
import stat
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
from configure import copy_units, install_host_files


class HostCodeInstallTests(unittest.TestCase):
    def test_restrictive_umask_and_existing_private_parent(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            source = base / 'source'
            source.mkdir(mode=0o700)
            (source / 'launch.py').write_text('print("ready")\n')
            (source / 'systemd').mkdir(mode=0o700)
            (source / 'systemd/host.service').write_text('[Service]\n')
            root = base / 'cuenca'
            previous = os.umask(0o077)
            try:
                self.assertEqual(install_host_files(source, root), root / 'deployment/host')
                (root / 'deployment').chmod(0o700)
                private = root / 'private-token'
                private.write_text('private')
                install_host_files(source, root)
            finally:
                os.umask(previous)
            for path in (root, root / 'deployment', root / 'deployment/host', root / 'deployment/host/systemd'):
                self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE((root / 'deployment/host/launch.py').stat().st_mode), 0o644)
            self.assertEqual(stat.S_IMODE(private.stat().st_mode), 0o600)

    def test_files_and_units_that_leave_the_payload_do_not_stay(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            old, new, root, systemd = base / 'old', base / 'new', base / 'cuenca', base / 'systemd'
            for source in (old, new):
                (source / 'systemd').mkdir(parents=True)
                (source / 'launch.py').write_text('print("ready")\n')
                (source / 'systemd/cuenca-attempts.path').write_text('[Path]\n')
            (old / 'removed.py').write_text('')
            (old / 'systemd/cuenca-removed.service').write_text('[Service]\n')
            systemd.mkdir()
            (systemd / 'cuenca-other.service').write_text('[Service]\n')
            calls = []
            copy_units(install_host_files(old, root) / 'systemd', systemd, runner=lambda *a, **k: calls.append(a[0]))
            previous = {path.name for path in (root / 'deployment/host/systemd').iterdir()}
            dest = install_host_files(new, root)
            copy_units(dest / 'systemd', systemd, previous, runner=lambda *a, **k: calls.append(a[0]))
            self.assertEqual(sorted(path.name for path in dest.rglob('*')), ['cuenca-attempts.path', 'launch.py', 'systemd'])
            self.assertEqual(sorted(path.name for path in systemd.iterdir()), ['cuenca-attempts.path', 'cuenca-other.service'])
            self.assertEqual(calls, [['systemctl', 'disable', '--now', 'cuenca-removed.service']])
