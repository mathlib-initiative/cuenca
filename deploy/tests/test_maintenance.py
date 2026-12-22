import fcntl
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch
from test_deployment import maintenance, load


class MaintenanceTests(unittest.TestCase):
    def test_installer_entry_point_holds_the_maintenance_lock(self):
        configure = load('configure_test', 'host/configure.py')
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            def install(_, wipe_software):
                with (root/'maintenance.lock').open('a') as f:
                    with self.assertRaises(BlockingIOError):
                        fcntl.flock(f, fcntl.LOCK_SH | fcntl.LOCK_NB)
            with patch.object(maintenance.subprocess, 'check_output', return_value=b''), \
                 patch.object(maintenance.hostapi, 'running', return_value=False), \
                 patch.object(configure, 'maintenance_mode', side_effect=lambda: maintenance.maintenance_mode(root)), \
                 patch.object(configure, 'prepare_data_filesystem') as data, \
                 patch.object(configure, 'install', side_effect=install) as installed:
                configure.main('payload')
                installed.assert_called_once_with('payload', False)
                data.assert_called_once_with('payload')

    def test_maintenance_lock_excludes_another_process(self):
        with tempfile.TemporaryDirectory() as tmp:
            root=Path(tmp)
            with patch.object(maintenance.subprocess,'check_output',return_value=b''), \
                 patch.object(maintenance.hostapi,'running',return_value=False):
                with maintenance.maintenance_mode(root):
                    probe="import fcntl,sys; f=open(sys.argv[1],'a'); fcntl.flock(f,fcntl.LOCK_EX|fcntl.LOCK_NB)"
                    p=subprocess.run([sys.executable,'-c',probe,str(root/'maintenance.lock')],capture_output=True)
                    self.assertNotEqual(p.returncode,0)
                p=subprocess.run([sys.executable,'-c',probe,str(root/'maintenance.lock')],capture_output=True)
                self.assertEqual(p.returncode,0,p.stderr)

    def test_an_activating_attempt_unit_blocks_maintenance_before_container_start(self):
        with tempfile.TemporaryDirectory() as tmp:
            with patch.object(maintenance.subprocess,'check_output',return_value=b'cuenca-attempt@new.service activating'):
                with self.assertRaisesRegex(RuntimeError,'attempt unit is active'):
                    with maintenance.maintenance_mode(Path(tmp)):
                        self.fail('maintenance entered')

    def test_worker_maintenance_lock_blocks_maintenance(self):
        with tempfile.TemporaryDirectory() as tmp:
            with (Path(tmp)/'maintenance.lock').open('a') as f:
                fcntl.flock(f,fcntl.LOCK_SH)
                with self.assertRaises(BlockingIOError):
                    with maintenance.maintenance_mode(Path(tmp)):
                        self.fail('maintenance entered')


class StateDirectoryTests(unittest.TestCase):
    """Builds use the state filesystem, and root tools follow no link there."""

    def test_precheck_reserve_covers_the_state_filesystem(self):
        precheck = load('precheck_test', 'host/precheck.py')
        config = {"slots": 4, "image": "sha256:" + "a" * 64, "cache_key": "e" * 64, "overlay_ipv4": "10.79.0.10", "cpus": 2, "memory_mb": 1024,
                  "source_toolchain": "leanprover/lean4:v4.33.1"}
        native_executor = load('native_executor_test', 'host/native_executor.py')
        self.assertIn('BindPaths=' + precheck.STATE_SOURCE + ':/state\n', native_executor.unit(config, 'attempt'))
        checked = []
        usage = type('usage', (), {'free': 0})
        with patch.object(precheck.shutil, 'disk_usage', side_effect=lambda path: checked.append(path) or usage), \
             patch.object(precheck, 'settings', return_value={'min_free_bytes': 1}):
            with self.assertRaises(SystemExit):
                precheck.ensure_free_space(config)
        self.assertEqual(checked, [precheck.STATE_SOURCE])

    def test_tools_that_run_as_root_follow_no_link_in_the_state_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, target = Path(tmp) / 'state', Path(tmp) / 'target'
            root.mkdir()
            target.write_text('keep')
            target.chmod(0o644)
            # The lock: a link, a file with a second name, a directory.
            for plant in (lambda p: p.symlink_to(target), lambda p: os.link(target, p), lambda p: p.mkdir()):
                lock = root / 'maintenance.lock'
                plant(lock)
                with patch.object(maintenance.subprocess, 'check_output', return_value=b''):
                    with self.assertRaises((RuntimeError, OSError)):
                        with maintenance.maintenance_mode(root):
                            self.fail('maintenance entered')
                self.assertEqual((target.read_text(), target.stat().st_mode & 0o777), ('keep', 0o644))
                lock.rmdir() if lock.is_dir() and not lock.is_symlink() else lock.unlink()
            # A state directory: a link is refused, and what it names keeps its mode.
            away = Path(tmp) / 'away'
            away.mkdir(mode=0o755)
            (root / 'host').symlink_to(away)
            with self.assertRaisesRegex(RuntimeError, 'not a directory of its own'):
                maintenance.own_directory(root / 'host')
            self.assertEqual(away.stat().st_mode & 0o777, 0o755)
            (root / 'cache').mkdir(mode=0o755)
            maintenance.own_directory(root / 'cache')
            self.assertEqual((root / 'cache').stat().st_mode & 0o777, 0o700)
