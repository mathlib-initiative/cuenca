from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
import hashlib
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0,str(Path(__file__).resolve().parents[1]/'host'))
sys.path.insert(0,str(Path(__file__).resolve().parents[1]/'scripts'))
import hostapi
import launch
import native_executor as native


def config():
    return dict(overlay_ipv4='10.79.0.20',slots=8,max_workers=2,cpus=8,memory_mb=16384,
                attempt_memory_mb=8192,attempt_head_worker_slots=0)


class NativeExecutorTests(unittest.TestCase):
    def test_install_modes_do_not_depend_on_the_umask(self):
        import configure
        with tempfile.TemporaryDirectory() as temp:
            previous = os.umask(0o077)
            try:
                # The build user runs the sandbox launcher: every directory down to it is 0755.
                sandbox = Path(temp)/'opt/cuenca/sandbox/bwrap-0.11.0/amd64'
                with patch.object(native, 'trusted'):
                    native.private_directory(sandbox)
                os.umask(0)
                # A secret has its mode before it gets content.
                configure.write(Path(temp)/'etc/wireguard/cuenca.conf', 'PrivateKey = secret\n')
            finally:
                os.umask(previous)
            for path in [sandbox, *sandbox.parents[:4]]:
                self.assertEqual(oct(path.stat().st_mode & 0o777), '0o755', path)
            self.assertEqual(oct((Path(temp)/'etc/wireguard/cuenca.conf').stat().st_mode & 0o777), '0o600')

    def test_worker_input_cache_policy_is_per_host_and_only_reaches_host_supervisor(self):
        limits = dict(max_bytes=100 * 1024**3, max_entries=400000, min_free_bytes=8 * 1024**3)
        # The inventory states the limits of each worker.
        nodes = {
            'head': dict(config(), role='worker', max_running_attempts=1, data_gib=700),
            'worker-01': dict(config(), role='worker', data_gib=700, worker_input_cache=limits),
            'external-test': dict(config(), role='worker', data_gib=200, instance_id='00000000-0000-4000-8000-000000000099',
                               worker_input_cache=limits),
        }
        for name in ('worker-01', 'external-test'):
            args = launch.command(nodes[name], 'host')
            for field, value in limits.items():
                flag = '--input-cache-' + field.replace('_', '-')
                self.assertEqual(args[args.index(flag) + 1], str(value))
            self.assertNotIn('--input-cache', args)
            unit = native.unit(nodes[name], 'host')
            self.assertNotIn('worker-input-cache', unit)
            self.assertNotIn('input-cache', unit)
        for node, mode, label in ((nodes['head'], 'host', None),
                                  (nodes['external-test'], 'attempt', 'request-a1')):
            self.assertFalse(any(arg.startswith('--input-cache') for arg in launch.command(node, mode, label)))

    def test_worker_input_cache_rejects_invalid_host_policy(self):
        limits = dict(max_bytes=100 * 1024**3, max_entries=400000, min_free_bytes=8 * 1024**3)
        for node in (dict(config(), data_gib=100, worker_input_cache=limits),
                     dict(config(), worker_input_cache={'max_bytes': 1, 'max_entries': 2}),
                     dict(config(), worker_input_cache=dict(limits, min_free_bytes=0)),
                     dict(config(), worker_input_cache=dict(limits, max_entries=True)),
                     dict(config(), worker_input_cache=dict(limits, max_bytes=2**63)),
                     dict(config(), worker_input_cache=dict(limits, path='/state/workspaces'))):
            with self.subTest(node=node), self.assertRaisesRegex(ValueError, 'worker input cache'):
                launch.command(node, 'host')

    def test_every_host_runs_native_supervisors_with_pinned_offline_flags(self):
        for mode,name in [('host',None),('attempt','request-a1')]:
            args=launch.command(config(),mode,name)
            self.assertNotIn('docker',args)
            self.assertEqual(args[args.index('--executor-mode')+1],'offline')
            # The runtime in use, as a path without links: the sandbox refuses a link.
            self.assertEqual(args[args.index('--executor-rootfs')+1],os.path.realpath('/opt/cuenca/software/current/runtime'))
            self.assertEqual(args[args.index('--toolchains')+1],os.path.realpath('/opt/cuenca/software/current')+'/toolchains.json')
            self.assertIn('--executor-bubblewrap',args)
        for mode in ('controller','cache','session'):
            with self.assertRaises(ValueError):launch.command(config(),mode,'old-session')

    def test_compiler_oom_leaves_the_supervisor_running(self):
        for node in (config(), dict(config(), preparation={'max_preparations': 1})):
            for mode in ('host', 'attempt'):
                self.assertEqual(native.unit(node, mode).splitlines().count('OOMPolicy=continue'), 1)

    def test_host_and_attempt_units_delegate_memory_and_pids_to_a_supervisor_leaf(self):
        # Each compiler try gets a sibling cgroup of the supervisor leaf.
        for node in (config(), dict(config(), preparation={'max_preparations': 1})):
            for mode in ('host', 'attempt'):
                lines = native.unit(node, mode).splitlines()
                for setting in ('Delegate=memory pids', 'DelegateSubgroup=supervisor'):
                    self.assertEqual(lines.count(setting), 1, (mode, setting))
                self.assertFalse([line for line in lines if line.startswith('Delegate=') and line != 'Delegate=memory pids'])
                # Delegation keeps the unit's aggregate limits.
                self.assertIn('MemorySwapMax=0', lines)
                self.assertTrue(any(line.startswith('MemoryMax=') for line in lines))
                self.assertTrue(any(line.startswith('TasksMax=') for line in lines))
        # The service lines precede [Install] on the host unit.
        host = native.unit(config(), 'host').splitlines()
        self.assertLess(host.index('DelegateSubgroup=supervisor'), host.index('[Install]'))

    def test_native_unit_retains_limits_and_binds_only_individual_runtime_binaries(self):
        value=native.unit(config(),'attempt')
        for line in ('User=10001','Group=10001','NoNewPrivileges=yes','CapabilityBoundingSet=',
                     'Slice=cuenca.slice','CPUQuota=800%','MemoryMax=8192M','MemorySwapMax=0',
                     'TasksMax=65536','LimitNOFILE=65536','LimitSTACK=1G','KillMode=control-group',
                     'BindPaths=/var/lib/cuenca:/state','ProtectSystem=strict','ProtectHome=tmpfs',
                     'ExecStartPre=+/usr/bin/python3 -I /opt/cuenca/deployment/host/precheck.py preflight',
                     'ExecStart=/usr/bin/python3 -I /opt/cuenca/software/current/runtime/opt/cuenca/host/launch.py attempt %i',
                     'ReadWritePaths=/state','Restart=no','CollectMode=inactive-or-failed',
                     'Environment=LAKE_NO_CACHE=true MATHLIB_NO_CACHE_ON_UPDATE=1 LEAN_ABORT_ON_PANIC=1 RUST_MIN_STACK=268435456'):
            self.assertIn(line+'\n',value)
        for forbidden in ('RootDirectory=','PrivateUsers=','RestrictNamespaces=','ExecStop=','/opt/cuenca:/opt/cuenca'):
            self.assertNotIn(forbidden,value)
        # The executors of the runtime in use keep their paths of the sandbox. No line names a release.
        # systemd, as root, follows no link of the software folder: no bind names it.
        self.assertNotIn('BindReadOnlyPaths=/opt/cuenca/software',value)
        self.assertEqual([line for line in value.splitlines() if 'software' in line],
                         ['ExecStart=/usr/bin/python3 -I /opt/cuenca/software/current/runtime/opt/cuenca/host/launch.py attempt %i'])
        self.assertIn('/opt/cuenca/deployment/host:/deployment',value)
        self.assertNotRegex(value,'[0-9a-f]{64}')
        host=native.unit(config(),'host')
        # Only the host service writes the software folder, and its unit starts again after every end.
        for line in ('ReadWritePaths=/state /opt/cuenca/software','Restart=always',
                     'ExecStart=/usr/bin/python3 -I /opt/cuenca/software/current/runtime/opt/cuenca/host/launch.py host'):
            self.assertIn(line+'\n',host)
        self.assertEqual(native.unit(dict(config(),cpus=4),'host').replace('400%','800%'),host)
        self.assertIn('MemoryMax=16384M',host)
        self.assertNotIn('CollectMode=',host)
        self.assertIn('LimitSTACK=1G\n',host)
        self.assertIn('RUST_MIN_STACK=268435456\n',host)
        # The host service frees space, so its unit checks only the data filesystem.
        self.assertEqual([line for line in host.splitlines() if line.startswith('ExecStartPre=')],
                         ['ExecStartPre=+/usr/bin/python3 -I /opt/cuenca/deployment/host/precheck.py data-check'])

    def test_userns_exception_is_exact_and_service_group_only(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binary = root/'bwrap'; binary.touch()
            restriction = root/'restriction'; restriction.write_text('1\n')
            runner = Mock()
            with patch.object(native, 'trusted'), patch.object(native, 'bubblewrap_path', return_value=binary), \
                 patch.object(native.shutil, 'which', return_value='/usr/sbin/apparmor_parser'), \
                 patch.object(native.os, 'chown') as chown:
                native.allow_bubblewrap_userns(binary, runner, restriction, root)
            chown.assert_called_once_with(binary, 0, 10001)
            self.assertEqual(binary.stat().st_mode & 0o7777, 0o750)
            content = (root/'cuenca-bubblewrap').read_text()
            self.assertIn('"'+str(binary)+'" flags=(unconfined)', content)
            self.assertIn('userns,', content)
            self.assertNotIn('*', content)
            self.assertEqual(restriction.read_text(), '1\n')
            self.assertEqual(runner.call_args.args[0],
                             ['apparmor_parser', '--replace', '--write-cache', str(root/'cuenca-bubblewrap')])
            runner.reset_mock()
            restriction.write_text('0\n')
            native.allow_bubblewrap_userns(binary, runner, restriction, root)
            runner.assert_not_called()

    def test_userns_exception_refuses_unpinned_launcher(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            restriction = root/'restriction'; restriction.write_text('1')
            runner = Mock()
            with self.assertRaisesRegex(ValueError, 'pinned bubblewrap path'):
                native.allow_bubblewrap_userns(Path('/usr/bin/bwrap'), runner, restriction, root)
            runner.assert_not_called()

    def test_existing_bubblewrap_hash_is_verified_without_download(self):
        with tempfile.TemporaryDirectory() as temporary:
            root=Path(temporary);binary=root/'bwrap';binary.write_bytes(b'pinned')
            receipt=dict(version=native.BWRAP_VERSION,package=native.BWRAP_PACKAGE,architecture='amd64',
                         package_sha256=native.BWRAP_PACKAGES['amd64'][1],binary_sha256=hashlib.sha256(b'pinned').hexdigest())
            (root/'verified.json').write_text(json.dumps(receipt))
            with patch.object(native,'trusted'), patch.object(native.http.client,'HTTPSConnection') as connection:
                native.install_bubblewrap('amd64',binary)
                binary.write_bytes(b'changed')
                with self.assertRaises(ValueError):native.install_bubblewrap('amd64',binary)
                connection.assert_not_called()

    def test_native_host_detection_does_not_miss_live_workers(self):
        with tempfile.TemporaryDirectory() as temporary:
            path=Path(temporary)/'config.json';path.write_text(json.dumps(config()))
            with patch.object(hostapi,'CONFIG',path),patch.object(hostapi.subprocess,'check_output') as docker:
                for status,expected in ((0,True),(3,False),(4,False)):
                    with patch.object(hostapi.subprocess,'run',return_value=SimpleNamespace(returncode=status)):
                        self.assertEqual(hostapi.running(),expected)
                docker.assert_not_called()
                with patch.object(hostapi.subprocess,'run',return_value=SimpleNamespace(returncode=1)):
                    with self.assertRaises(RuntimeError):hostapi.running()

    def test_pins_reject_writable_symlink_or_setuid_inputs(self):
        with tempfile.TemporaryDirectory() as temporary:
            path=Path(temporary)/'bwrap';path.write_bytes(b'fixture');path.chmod(0o4755)
            with self.assertRaises(ValueError):native.trusted(path)
            path.chmod(0o777)
            with self.assertRaises(ValueError):native.trusted(path)
            link=Path(temporary)/'link';link.symlink_to(path)
            with self.assertRaises(ValueError):native.trusted(link)

    def test_runtime_account_is_created_locked_without_a_home(self):
        user=SimpleNamespace(pw_name=native.RUNTIME_USER,pw_uid=10001,pw_gid=10001,pw_dir='/nonexistent',pw_shell='/usr/sbin/nologin')
        group=SimpleNamespace(gr_name=native.RUNTIME_USER,gr_gid=10001,gr_mem=[])
        runner=Mock(return_value=SimpleNamespace(stdout=native.RUNTIME_USER+' L 2026-11-24 0 99999 7 -1\n'))
        with patch.object(native.pwd,'getpwnam',side_effect=[KeyError(),user]),patch.object(native.pwd,'getpwuid',side_effect=KeyError()), \
             patch.object(native.grp,'getgrnam',side_effect=[KeyError(),group]),patch.object(native.grp,'getgrgid',side_effect=KeyError()), \
             patch.object(native.os,'getgrouplist',return_value=[10001]):
            native.ensure_runtime_user(runner)
        commands=[call.args[0] for call in runner.call_args_list]
        self.assertEqual(commands[0],['groupadd','--system','--gid','10001',native.RUNTIME_USER])
        self.assertIn('--no-create-home',commands[1]);self.assertIn('/usr/sbin/nologin',commands[1])
        self.assertEqual(commands[2],['passwd','--status',native.RUNTIME_USER])

    def test_runtime_account_reuse_is_strict_and_idempotent(self):
        user=SimpleNamespace(pw_name=native.RUNTIME_USER,pw_uid=10001,pw_gid=10001,pw_dir='/nonexistent',pw_shell='/usr/sbin/nologin')
        group=SimpleNamespace(gr_name=native.RUNTIME_USER,gr_gid=10001,gr_mem=[])
        with patch.object(native.pwd,'getpwnam',return_value=user),patch.object(native.pwd,'getpwuid',return_value=user), \
             patch.object(native.grp,'getgrnam',return_value=group),patch.object(native.grp,'getgrgid',return_value=group), \
             patch.object(native.os,'getgrouplist',return_value=[10001]):
            runner=Mock(return_value=SimpleNamespace(stdout=native.RUNTIME_USER+' L\n'))
            native.ensure_runtime_user(runner);self.assertEqual(runner.call_count,1)
            with patch.object(native.pwd,'getpwuid',return_value=SimpleNamespace(pw_name='another-user')):
                with self.assertRaises(ValueError):native.ensure_runtime_user(runner)
            with patch.object(native.os,'getgrouplist',return_value=[10001,999]):
                with self.assertRaises(ValueError):native.ensure_runtime_user(runner)
            with self.assertRaises(ValueError):native.ensure_runtime_user(Mock(return_value=SimpleNamespace(stdout=native.RUNTIME_USER+' P\n')))


class RootPartTests(unittest.TestCase):
    def test_prepare_installs_the_account_and_bubblewrap_and_no_software(self):
        calls=[]
        with patch.object(native.os,'geteuid',return_value=0), patch.object(native.shutil,'which',return_value='/usr/bin/tool'), \
             patch.object(native,'ensure_runtime_user',side_effect=lambda *a:calls.append('account')), \
             patch.object(native,'install_bubblewrap',side_effect=lambda *a:calls.append('bwrap')), \
             patch.object(native,'allow_bubblewrap_userns',side_effect=lambda *a:calls.append('apparmor')):
            native.prepare(native.architecture())
            self.assertEqual(calls,['account','bwrap','apparmor'])
            with self.assertRaises(ValueError):native.prepare('arm64' if native.architecture()=='amd64' else 'amd64')
            with patch.object(native.shutil,'which',return_value=None), self.assertRaisesRegex(ValueError,'git, curl, zstd'):
                native.prepare(native.architecture())

    def test_prune_removes_only_untagged_runtime_images_outside_keep(self):
        runtime = dict(Config=dict(Cmd=native.RUNTIME_COMMAND))
        images = {'sha256:'+'1'*64: dict(runtime, RepoTags=[]), 'sha256:'+'2'*64: dict(runtime, RepoTags=[]),
                  'sha256:'+'3'*64: dict(runtime, RepoTags=['cuenca-runtime:build-abc']),
                  'sha256:'+'4'*64: dict(Config=dict(Cmd=['/bin/sh']), RepoTags=[])}
        commands = []
        def runner(command, **kwargs):
            commands.append(command)
            if command[:3] == ['docker', 'image', 'ls']:
                return SimpleNamespace(returncode=0, stdout='\n'.join(images) + '\n', stderr='')
            if command[:3] == ['docker', 'image', 'inspect']:
                return SimpleNamespace(returncode=0, stdout=json.dumps([images[command[3]]]), stderr='')
            return SimpleNamespace(returncode=0, stdout='', stderr='')
        with patch('builtins.print'):
            # A host that prepares sources keeps its images; every other host keeps none.
            self.assertEqual(native.prune_runtimes({'sha256:'+'2'*64}, True, runner), ['sha256:'+'1'*64])
            self.assertEqual(native.prune_runtimes(set(), True, runner), ['sha256:'+'1'*64, 'sha256:'+'2'*64])
            commands.clear()
            self.assertEqual(native.prune_runtimes(set(), False, runner), [])
        self.assertEqual(commands, [])

    def test_install_reads_the_installed_image_and_rechecks_idle(self):
        import configure
        import maintenance
        with tempfile.TemporaryDirectory() as temporary:
            path = Path(temporary)/'release.json'
            self.assertIsNone(configure.installed_image(path))
            path.write_text('{"image": "sha256:' + '2'*64 + '"}')
            self.assertEqual(configure.installed_image(path), 'sha256:'+'2'*64)
            path.write_text('[]')
            self.assertIsNone(configure.installed_image(path))
        self.assertTrue(configure.host_idle(lambda: None))
        def busy():
            raise maintenance.Busy('a worker is active')
        with patch('builtins.print'):
            self.assertFalse(configure.host_idle(busy))
            self.assertFalse(configure.host_idle(Mock(side_effect=RuntimeError('no answer'))))


if __name__=='__main__':unittest.main()
