from contextlib import ExitStack, redirect_stderr
import io
from pathlib import Path
import stat
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from test_deployment import load


worker = load('prerequisites', 'host/prerequisites.py')
GIB = 1024**3
IDENTITY = '6f1d8c3e-2b7a-4c55-9e0f-0123456789ab'


class HostPrerequisiteTests(unittest.TestCase):
    def setUp(self):
        self.args = SimpleNamespace(cpus=4, memory_mb=4096, data_gib=20, min_free_bytes=5 * GIB,
                                    instance_id=IDENTITY, architecture='amd64', toolchains=2)
        # The data image and the fixed margin.
        self.free = 52 * GIB
        self.devices = {}
        self.image = None
        mocks = self.enterContext(ExitStack())
        self.uid = mocks.enter_context(patch.object(worker.os, 'geteuid', return_value=0))
        self.system = mocks.enter_context(patch.object(worker.platform, 'system', return_value='Linux'))
        self.machine = mocks.enter_context(patch.object(worker.platform, 'machine', return_value='x86_64'))
        self.release = mocks.enter_context(patch.object(worker.platform, 'freedesktop_os_release',
                                                          return_value={'ID': 'debian', 'VERSION_ID': '13'}))
        self.systemd = mocks.enter_context(patch.object(Path, 'is_dir', return_value=True))
        mocks.enter_context(patch.object(Path, 'is_file', return_value=True))
        mocks.enter_context(patch.object(worker.os, 'sched_getaffinity', return_value=set(range(4)), create=True))
        mocks.enter_context(patch.object(worker, 'memory_bytes', return_value=8 * GIB))
        mocks.enter_context(patch.object(Path, 'stat', autospec=True, side_effect=self.path_stat))
        mocks.enter_context(patch.object(Path, 'lstat', autospec=True, side_effect=self.image_stat))
        mocks.enter_context(patch.object(worker.shutil, 'disk_usage', side_effect=self.disk_usage))
        self.run = mocks.enter_context(patch.object(worker.subprocess, 'run', side_effect=self.command))
        self.config = mocks.enter_context(patch.object(worker, 'HOST_CONFIG', Path('/nonexistent/cuenca/config.json')))
        ports = Path(self.enterContext(tempfile.TemporaryDirectory())) / 'ip_local_port_range'
        ports.write_text('32768\t60999\n')
        mocks.enter_context(patch.object(worker, 'PORT_RANGE', ports))
        self.installed = False
        self.driver = 'systemd'

    def path_stat(self, path, *, follow_symlinks=True):
        return SimpleNamespace(st_dev=self.devices.get(path, 1))

    def image_stat(self, path):
        self.assertEqual(path, worker.DATA_IMAGE)
        if self.image is None:
            raise FileNotFoundError(path)
        return self.image

    def disk_usage(self, path):
        free = self.free.get(path, 0) if isinstance(self.free, dict) else self.free
        return SimpleNamespace(free=free, total=128 * GIB)

    def command(self, args, **kwargs):
        if args[0] == 'dpkg-query':
            return subprocess.CompletedProcess(args, 0 if self.installed else 1,
                                               'installed\n' * (len(args) - 3) if self.installed else '')
        if args[:2] == ['apt-get', 'install']:
            self.installed = True
        if args[0] == 'docker':
            return subprocess.CompletedProcess(args, 0, self.driver + '\n')
        return subprocess.CompletedProcess(args, 0)

    def test_peer_update_does_not_budget_another_software_installation(self):
        self.devices[Path('/opt')] = 2
        self.free = {Path('/opt'): 20 * GIB, Path('/var/lib'): 52 * GIB}
        with self.assertRaisesRegex(ValueError, '/opt needs'):
            worker.check(self.args)
        self.args.existing = True
        worker.check(self.args)

    def test_head_does_not_start_docker_or_require_a_missing_cli(self):
        self.args.head = True
        def run(argv, **kwargs):
            if argv[0] == 'systemctl':
                return subprocess.CompletedProcess(argv, int(not active))
            if argv[0] == 'docker':
                return subprocess.CompletedProcess(argv, 0, '[["driver-type","io.containerd.snapshotter.v1"]]')
            return self.command(argv, **kwargs)
        self.run.side_effect = run
        for active, cli in ((False, '/usr/bin/docker'), (True, None), (True, '/usr/bin/docker')):
            self.run.reset_mock()
            with self.subTest(active=active, cli=cli), patch.object(worker.shutil, 'which', return_value=cli):
                result = worker.check(self.args)
                self.assertEqual('docker_driver_status' in result, bool(active and cli))
                self.assertEqual(any(c.args[0][0] == 'docker' for c in self.run.call_args_list), bool(active and cli))

    def test_firewall_must_admit_a_new_connection_from_the_ssh_source(self):
        self.args.ssh_cidr = ['10.0.1.0/24', '10.1.1.10/32']
        self.args.ssh_port = 2222
        for source in ('10.1.1.10', '10.0.1.3'):
            with patch.dict(worker.os.environ, SSH_CONNECTION=f'{source} 49567 10.1.1.4 2222'):
                worker.check(self.args)
        self.run.reset_mock()
        for connection in ('', '10.0.2.3 49567 10.1.1.4 2222', '10.0.1.3 49567 10.1.1.4 22'):
            with patch.dict(worker.os.environ, SSH_CONNECTION=connection), self.assertRaisesRegex(ValueError, 'SSH'):
                worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_installs_only_the_prerequisites_and_enables_docker(self):
        worker.bootstrap(self.args)
        commands = [call.args[0] for call in self.run.call_args_list]
        self.assertEqual([command[0] for command in commands],
                         ['dpkg-query', 'apt-get', 'apt-get', 'systemctl', 'docker'])
        self.assertEqual(commands[1], ['apt-get', 'update'])
        self.assertEqual(commands[2][-len(worker.PACKAGES):], list(worker.PACKAGES))
        self.assertIn('--no-upgrade', commands[2])
        self.assertEqual(commands[3], ['systemctl', 'enable', '--now', 'docker.service'])
        self.assertEqual(commands[4][1:3], ['--host', 'unix:///var/run/docker.sock'])
        self.run.reset_mock()

        worker.bootstrap(self.args)
        self.assertEqual([call.args[0][0] for call in self.run.call_args_list],
                         ['dpkg-query', 'systemctl', 'docker'])

    def test_rejects_unsupported_hosts_before_running_any_command(self):
        for mock, value, message in (
            (self.uid, 1000, 'requires root'),
            (self.system, 'Darwin', 'requires 64-bit Linux amd64'),
            (self.machine, 'aarch64', 'requires Linux amd64'),
            (self.machine, 'riscv64', 'requires 64-bit Linux amd64'),
            (self.release, {'ID': 'debian', 'VERSION_ID': '12'}, 'requires Debian 13'),
            (self.systemd, False, 'requires systemd and cgroup v2'),
        ):
            with self.subTest(message=message):
                old = mock.return_value
                mock.return_value = value
                try:
                    with self.assertRaisesRegex(ValueError, message):
                        worker.bootstrap(self.args)
                    self.run.assert_not_called()
                finally:
                    mock.return_value = old

    def test_ubuntu_2604_uses_docker_io_cli_and_apparmor(self):
        self.release.return_value = {'ID': 'ubuntu', 'VERSION_ID': '26.04'}
        worker.bootstrap(self.args)
        commands = [call.args[0] for call in self.run.call_args_list]
        install = next(command for command in commands if command[:2] == ['apt-get', 'install'])
        self.assertIn('docker.io', install)
        self.assertIn('apparmor', install)
        self.assertNotIn('docker-cli', install)
        self.run.reset_mock()
        self.release.return_value = {'ID': 'ubuntu', 'VERSION_ID': '24.04'}
        with self.assertRaisesRegex(ValueError, 'Debian 13 or Ubuntu 26.04'):
            worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_rejects_invalid_budgets_before_running_any_command(self):
        for field, value, message in (
            ('cpus', 5, 'cpus'), ('cpus', 0, 'cpus'),
            ('memory_mb', 8193, 'memory-mb'), ('memory_mb', 1023, 'memory-mb'),
            ('data_gib', -1, 'data-gib'), ('data_gib', 21, 'GiB free'),
            ('min_free_bytes', 20 * GIB, 'min-free-bytes'), ('min_free_bytes', 0, 'min-free-bytes'),
            ('instance_id', 'not-a-uuid', 'UUID'), ('architecture', 'arm64', 'requires Linux arm64'),
        ):
            with self.subTest(field=field, value=value):
                args = SimpleNamespace(**(vars(self.args) | {field: value}))
                with self.assertRaisesRegex(ValueError, message):
                    worker.bootstrap(args)
                self.run.assert_not_called()

    def test_allows_retry_with_an_existing_preallocated_data_image(self):
        self.image = SimpleNamespace(st_mode=stat.S_IFREG | 0o600, st_uid=0,
                                     st_size=20 * GIB, st_blocks=20 * GIB // 512)
        # A full image takes no more space: the software that the host runs
        # used the margin, and an installation needs only what it writes.
        self.free = 1 * GIB
        with self.assertRaisesRegex(ValueError, 'has 1.0 GiB free beside the data image .*; an installation needs 5 GiB'):
            worker.preflight(self.args)
        self.free = 5 * GIB
        self.assertEqual(worker.preflight(self.args), dict(path='/var/lib', free_gib=5.0, to_reserve_gib=0.0,
                                                           free_after_gib=5.0, margin_gib=32.0))
        # A file system can report more blocks than the file size.
        self.image.st_blocks += 8
        worker.preflight(self.args)
        self.run.assert_not_called()

    def test_a_sparse_data_image_needs_free_space_for_its_holes(self):
        # Discard on the mounted image punches holes; the data stays and is not rewritten.
        self.image = SimpleNamespace(st_mode=stat.S_IFREG | 0o600, st_uid=0,
                                     st_size=20 * GIB, st_blocks=15 * GIB // 512)
        self.free = 37 * GIB
        worker.preflight(self.args)
        self.free = 37 * GIB - 1
        with self.assertRaisesRegex(ValueError, '32 GiB must stay free'):
            worker.bootstrap(self.args)
        self.image.st_blocks = 0
        self.free = 52 * GIB
        worker.preflight(self.args)
        self.free = 52 * GIB - 1
        with self.assertRaisesRegex(ValueError, '32 GiB must stay free'):
            worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_rejects_an_existing_data_image_of_another_kind(self):
        good = dict(st_mode=stat.S_IFREG | 0o600, st_uid=0, st_size=20 * GIB, st_blocks=20 * GIB // 512)
        for field, value in (('st_mode', stat.S_IFLNK | 0o777), ('st_mode', stat.S_IFDIR | 0o700),
                             ('st_uid', 1000), ('st_size', 20 * GIB - 1), ('st_size', 21 * GIB)):
            with self.subTest(field=field, value=value):
                self.image = SimpleNamespace(**(good | {field: value}))
                with self.assertRaisesRegex(ValueError, 'root-owned file of the requested size'):
                    worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_checks_staging_disk_separately_when_var_tmp_is_mounted(self):
        self.devices[Path('/var/tmp')] = 2
        self.free = {Path('/var/lib'): 52 * GIB, Path('/var/tmp'): 3 * GIB - 1}
        with self.assertRaisesRegex(ValueError, '/var/tmp needs 3.0 GiB free'):
            worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_reports_a_preconfigured_incompatible_docker_driver(self):
        self.installed = True
        self.driver = 'cgroupfs'
        with self.assertRaisesRegex(ValueError, 'local Docker service must use its systemd cgroup driver'):
            worker.bootstrap(self.args)

    def test_command_line_requires_acknowledgment_of_a_dedicated_host(self):
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            worker.main(['--cpus', '4', '--memory-mb', '4096', '--data-gib', '20', '--instance-id', IDENTITY,
                         '--architecture', 'amd64', '--min-free-bytes', str(5 * GIB)])
        self.run.assert_not_called()

    def test_arm64_release_needs_an_arm64_host(self):
        self.machine.return_value = 'aarch64'
        args = SimpleNamespace(**(vars(self.args) | {'architecture': 'arm64'}))
        worker.preflight(args)
        self.run.assert_not_called()

    def test_a_new_data_image_must_leave_the_margin_free(self):
        self.free = 40 * GIB
        with self.assertRaises(ValueError) as refused:
            worker.bootstrap(self.args)
        self.assertEqual(str(refused.exception), 'data image /var/lib/cuenca-data.img (20 GiB) leaves 20.0 GiB free on /var/lib; '
                         '32 GiB must stay free for runtime images, toolchains and logs; set data_gib to 8 or less')
        self.run.assert_not_called()
        self.args.data_gib = 8
        self.assertEqual(worker.preflight(self.args)['free_after_gib'], 32.0)

    def test_hosts_without_a_data_filesystem_keep_the_space_of_a_runtime(self):
        args = SimpleNamespace(**(vars(self.args) | {'data_gib': 0, 'min_free_bytes': 1}))
        self.free = 13 * GIB
        self.assertEqual(worker.preflight(args)['to_reserve_gib'], 0.0)
        self.free = 13 * GIB - 1
        with self.assertRaisesRegex(ValueError, '/var/lib needs 13.0 GiB free'):
            worker.preflight(args)

    def test_software_on_another_filesystem_counts_the_runtime_and_every_toolchain(self):
        self.devices[Path('/opt')] = 2
        # Also with a full data image: the software downloads go to /opt.
        self.image = SimpleNamespace(st_mode=stat.S_IFREG | 0o600, st_uid=0, st_size=20 * GIB, st_blocks=20 * GIB // 512)
        self.free = {Path('/var/lib'): 32 * GIB, Path('/opt'): 37 * GIB - 1}
        with self.assertRaisesRegex(ValueError, '/opt needs 37.0 GiB free'):
            worker.preflight(self.args)
        self.image = None
        # A runtime (13 GiB) and two toolchains (12 GiB each).
        self.free = {Path('/var/lib'): 52 * GIB, Path('/opt'): 37 * GIB}
        worker.preflight(self.args)
        self.free[Path('/opt')] = 37 * GIB - 1
        with self.assertRaisesRegex(ValueError, '/opt needs 37.0 GiB free'):
            worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_host_of_another_installation_is_refused_before_any_command(self):
        import json, tempfile
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp) / 'config.json'
            with patch.object(worker, 'HOST_CONFIG', config):
                config.write_text(json.dumps({'instance_id': IDENTITY}))
                worker.preflight(self.args)
                config.write_text(json.dumps({'instance_id': '0f1d8c3e-2b7a-4c55-9e0f-0123456789ab'}))
                with self.assertRaisesRegex(ValueError, 'another Cuenca installation'):
                    worker.bootstrap(self.args)
                config.write_text('{}')
                with self.assertRaisesRegex(ValueError, 'another Cuenca installation'):
                    worker.bootstrap(self.args)
                config.write_text('not json')
                with self.assertRaisesRegex(ValueError, 'not readable host configuration'):
                    worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_check_reports_missing_packages_without_installing(self):
        disk = dict(path='/var/lib', free_gib=52.0, to_reserve_gib=20.0, free_after_gib=32.0, margin_gib=32.0)
        self.assertEqual(worker.check(self.args), dict(ready=False, missing_packages=list(worker.PACKAGES), disk=disk))
        self.assertEqual([call.args[0][0] for call in self.run.call_args_list], ['dpkg-query', 'dpkg-query'])
        self.installed = True
        self.run.reset_mock()
        self.assertEqual(worker.check(self.args)['missing_packages'], [])
        self.assertEqual([call.args[0][0] for call in self.run.call_args_list], ['dpkg-query'])

    def test_arguments_come_from_the_inventory_node(self):
        node = dict(instance_id=IDENTITY, cpus=4, memory_mb=4096, data_gib=20, min_free_bytes=5 * GIB)
        node.update(ssh_host_key='fixture', ssh_port=2222, operator_cidrs=['192.0.2.3/32'], preparation={})
        argv = worker.arguments(node, 'amd64', check_only=True, toolchains=2)
        parsed = []
        with patch.object(worker, 'check', side_effect=lambda args: parsed.append(args) or {}), \
             redirect_stderr(io.StringIO()), patch('builtins.print'):
            worker.main(argv)
        for field, value in vars(self.args).items():
            self.assertEqual(getattr(parsed[0], field), value, field)
        self.assertTrue(parsed[0].dedicated_host and parsed[0].check and parsed[0].head)
        self.assertEqual((parsed[0].ssh_cidr, parsed[0].ssh_port), (node['operator_cidrs'], node['ssh_port']))


class ControlPrerequisiteTests(unittest.TestCase):
    """The control profile: no Docker, no data image, no runtime space; a small floor."""
    # The same machine fixture as the host profile.
    path_stat = HostPrerequisiteTests.path_stat
    image_stat = HostPrerequisiteTests.image_stat
    disk_usage = HostPrerequisiteTests.disk_usage
    command = HostPrerequisiteTests.command

    def setUp(self):
        HostPrerequisiteTests.setUp(self)
        self.args = SimpleNamespace(role='control', instance_id=IDENTITY, architecture='amd64')
        self.free = 20 * GIB
        self.mounted = self.enterContext(patch.object(worker.os.path, 'ismount', return_value=True))
        self.enterContext(patch.object(worker, 'CONTROL_RECEIPT', Path('/nonexistent/cuenca-control/install.json')))

    def test_installed_control_only_needs_its_state_budget(self):
        self.free = {Path('/var/lib'): 19 * GIB, worker.CONTROL_STATE: 10 * GIB}
        with self.assertRaisesRegex(ValueError, '/var/lib needs'):
            worker.check(self.args)
        self.args.existing = True
        self.assertEqual(worker.check(self.args)['disk']['free_bytes'], 10 * GIB)

    def test_checks_the_state_device_and_requires_a_mount_or_test_marker(self):
        self.free = {Path('/var/lib'): 100 * GIB, worker.CONTROL_STATE: GIB}
        self.assertEqual(worker.check(self.args)['disk']['free_bytes'], GIB)
        self.run.reset_mock()
        self.mounted.return_value = False
        with patch.object(Path, 'exists', return_value=False):
            with self.assertRaisesRegex(ValueError, 'not a mount point'):
                worker.bootstrap(self.args)
        self.run.assert_not_called()
        with patch.object(Path, 'exists', lambda p: p == worker.STATE_ON_ROOT_DISK):
            self.assertEqual(worker.check(self.args)['disk']['free_gib'], 100)

    def test_installs_only_the_control_packages_and_no_docker(self):
        worker.bootstrap(self.args)
        commands = [call.args[0] for call in self.run.call_args_list]
        self.assertEqual([command[0] for command in commands], ['dpkg-query', 'apt-get', 'apt-get'])
        self.assertEqual(commands[2][-len(worker.CONTROL_PACKAGES):], list(worker.CONTROL_PACKAGES))
        self.assertEqual(set(worker.CONTROL_PACKAGES), {'ca-certificates', 'wireguard-tools', 'nftables', 'python3', 'curl', 'openssl'})
        self.run.reset_mock()
        worker.bootstrap(self.args)
        self.assertEqual([call.args[0][0] for call in self.run.call_args_list], ['dpkg-query'])

    def test_ubuntu_2604_uses_the_same_packages(self):
        self.release.return_value = {'ID': 'ubuntu', 'VERSION_ID': '26.04'}
        worker.bootstrap(self.args)
        install = next(call.args[0] for call in self.run.call_args_list if call.args[0][:2] == ['apt-get', 'install'])
        self.assertEqual(install[-len(worker.CONTROL_PACKAGES):], list(worker.CONTROL_PACKAGES))
        self.assertFalse(any('docker' in part for part in install))
        self.release.return_value = {'ID': 'debian', 'VERSION_ID': '12'}
        with self.assertRaisesRegex(ValueError, 'Debian 13 or Ubuntu 26.04'):
            worker.bootstrap(self.args)

    def test_rejects_a_machine_below_the_floor_before_running_any_command(self):
        for name, mock, message in (
            ('cpus', patch.object(worker.os, 'sched_getaffinity', return_value={0}, create=True), 'at least 2 CPUs'),
            ('memory', patch.object(worker, 'memory_bytes', return_value=3 * GIB), 'at least 4 GiB'),
            ('disk', patch.object(worker.shutil, 'disk_usage', return_value=SimpleNamespace(free=20 * GIB - 1)), '/var/lib needs 20.0 GiB'),
        ):
            with self.subTest(budget=name), mock:
                with self.assertRaisesRegex(ValueError, message):
                    worker.bootstrap(self.args)
                self.run.assert_not_called()
        # The kernel's reserve: a machine with 4 GB reports less than 4 GiB.
        with patch.object(worker, 'memory_bytes', return_value=int(3.8 * GIB)):
            worker.preflight(self.args)
        with patch.object(worker.os, 'sched_getaffinity', return_value={0, 1}, create=True):
            worker.preflight(self.args)

    def test_needs_no_image_archive_or_data_space(self):
        # The host profile needs 13 GiB more for the image and the archive.
        self.free = {Path('/var/lib'): 20 * GIB, worker.CONTROL_STATE: 2 * GIB}
        worker.preflight(self.args)
        self.image = SimpleNamespace(st_mode=stat.S_IFREG | 0o644, st_uid=1000, st_size=1, st_blocks=0)
        worker.preflight(self.args)
        # Docker's cgroup driver does not matter: the control node runs no Docker.
        self.driver = 'cgroupfs'
        worker.bootstrap(self.args)

    def test_another_installation_is_refused_before_any_command(self):
        import json, tempfile
        with tempfile.TemporaryDirectory() as tmp:
            config, receipt = Path(tmp) / 'config.json', Path(tmp) / 'install.json'
            with patch.object(worker, 'HOST_CONFIG', config), patch.object(worker, 'CONTROL_RECEIPT', receipt):
                worker.preflight(self.args)
                receipt.write_text(json.dumps({'instance_id': IDENTITY}))
                worker.preflight(self.args)
                receipt.write_text(json.dumps({'instance_id': '0f1d8c3e-2b7a-4c55-9e0f-0123456789ab'}))
                with self.assertRaisesRegex(ValueError, 'another Cuenca control installation'):
                    worker.bootstrap(self.args)
                receipt.write_text('not json')
                with self.assertRaisesRegex(ValueError, 'not a readable control installation receipt'):
                    worker.bootstrap(self.args)
                receipt.unlink()
                # A build machine is not a control node.
                config.write_text(json.dumps({'instance_id': IDENTITY, 'role': 'worker'}))
                with self.assertRaisesRegex(ValueError, 'host service installation'):
                    worker.bootstrap(self.args)
        self.run.assert_not_called()

    def test_check_reports_missing_packages_without_installing(self):
        disk = dict(path='/var/lib/cuenca-control', free_gib=20, free_bytes=20 * GIB, total_bytes=128 * GIB)
        self.assertEqual(worker.check(self.args), dict(ready=False, missing_packages=list(worker.CONTROL_PACKAGES), disk=disk))
        self.installed = True
        self.assertEqual(worker.check(self.args), dict(ready=True, missing_packages=[], disk=disk))
        self.assertFalse(any(call.args[0][0] in ('apt-get', 'docker', 'systemctl') for call in self.run.call_args_list))

    def test_arguments_come_from_the_inventory_node(self):
        node = dict(role='control', instance_id=IDENTITY)
        argv = worker.arguments(node, 'amd64', check_only=True)
        self.assertEqual(argv, ['--role', 'control', '--dedicated-host', '--instance-id', IDENTITY, '--architecture', 'amd64', '--check'])
        parsed = []
        with patch.object(worker, 'check', side_effect=lambda args: parsed.append(args) or {}), \
             redirect_stderr(io.StringIO()), patch('builtins.print'):
            worker.main(argv)
        self.assertEqual(parsed[0].role, 'control')
        self.assertIsNone(parsed[0].cpus)
        # A host still needs its budget arguments.
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            worker.main(['--dedicated-host', '--instance-id', IDENTITY, '--architecture', 'amd64'])
