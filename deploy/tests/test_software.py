"""The software folder of the build user: install, update, a refused archive, and the preflights."""
import copy
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from types import SimpleNamespace
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import native_executor  # noqa: E402
import software  # noqa: E402
import toolchain_fetch  # noqa: E402
from test_toolchains import archive as toolchain_archive  # noqa: E402
from toolchain_fixture import PIN, PIN2, SET  # noqa: E402


def rootfs_archive(label):
    """A zstd root filesystem archive with the executors and host programs of a runtime."""
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode='w') as tar:
        def add(name, data=None, kind=tarfile.REGTYPE, mode=0o755, link=''):
            info = tarfile.TarInfo(name)
            info.type, info.mode, info.linkname = kind, mode, link
            info.size = len(data) if data is not None else 0
            tar.addfile(info, io.BytesIO(data) if data is not None else None)
        for name in ('opt', 'opt/cuenca', 'opt/cuenca/host', 'opt/lean', 'usr', 'usr/bin', 'tmp'):
            add(name, kind=tarfile.DIRTYPE, mode=0o1777 if name == 'tmp' else 0o755)
        for name in native_executor.BINARIES:
            add('opt/cuenca/' + name, label.encode())
        for name in software.HOST_PROGRAMS:
            add('opt/cuenca/host/' + name, b'# ' + label.encode() + b'\n', mode=0o644)
        add('usr/bin/python3', b'python', mode=0o4755)
        add('usr/bin/cc', kind=tarfile.SYMTYPE, link='/etc/alternatives/cc')
    # Popen: the tests replace subprocess.run for the toolchain archives.
    with subprocess.Popen(['zstd', '-q', '-c'], stdin=subprocess.PIPE, stdout=subprocess.PIPE) as child:
        return child.communicate(stream.getvalue())[0]


class Server:
    """The public bucket: HTTPS answers by path, through runtime_fetch's connection."""

    def __init__(self):
        self.objects, self.requests = {}, []

    def connection(self, host, port, timeout):
        server = self

        class Connection:
            sock = None

            def request(self, method, path, headers):
                server.requests.append(path)
                self.body = server.objects.get(path)

            def getresponse(self):
                body = self.body
                headers = {'Content-Length': str(len(body))} if body is not None else {}
                return SimpleNamespace(status=200 if body is not None else 404, getheader=headers.get,
                                       read=io.BytesIO(body or b'').read)

            def close(self):
                pass
        return Connection()


class SoftwareTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve() / 'software'
        self.root.mkdir()
        self.config = Path(temporary.name) / 'config.json'
        self.config.write_text(json.dumps(dict(native_lake_cache=False)))
        self.server = Server()
        self.toolchains = {}
        self.runner = Mock(side_effect=self.probe)
        mocks = [patch.object(toolchain_fetch.urllib.request, 'urlopen',
                              side_effect=lambda request, **kw: io.BytesIO(self.toolchains[request.full_url])),
                 # The toolchain archives are plain tar files (test_toolchains.archive).
                 patch.object(toolchain_fetch.subprocess, 'run',
                              side_effect=lambda command, stdout, **kw: stdout.write(Path(command[-1]).read_bytes()))]
        for mock in mocks:
            mock.start()
            self.addCleanup(mock.stop)

    def probe(self, command, **kwargs):
        """The host program and the sandbox preflights pass; their code is checked in PreflightTests."""
        if command[-1] == '--help':
            return SimpleNamespace(returncode=0, stdout='', stderr='  -update-pin string\n')
        code = command[-1]
        answer = ('overlay preflight passed' if 'overlay' in code else
                  'native preparation passed' if 'native preparation' in code else 'offline executor preflight passed')
        return SimpleNamespace(stdout=answer + '\n')

    def pin(self, label, toolchain_labels):
        data = rootfs_archive(label)
        sha = hashlib.sha256(data).hexdigest()
        self.server.objects['/runtimes/' + sha + '.tar.zst'] = data
        spec = copy.deepcopy(SET)
        for (pin, entry), name in zip(spec['toolchains'].items(), toolchain_labels):
            body = toolchain_archive(name)
            entry['amd64'].update(url='https://cache.example.org/' + name + '.tar.zst', sha256=hashlib.sha256(body).hexdigest(),
                                  bytes=len(body))
            self.toolchains[entry['amd64']['url']] = body
        return software.make_pin(dict(url='https://cache.example.org/runtimes/' + sha + '.tar.zst', sha256=sha, bytes=len(data)), spec)

    def kwargs(self):
        return dict(arch='amd64', runner=self.runner, connection=self.server.connection, config=self.config)

    def test_install_then_update_moves_current_and_removes_the_old_software(self):
        first = self.pin('a', ('rc1-a', 'rc2-a'))
        self.assertEqual(software.install(json.dumps(first), self.root, **self.kwargs()), first['id'])
        current = (self.root / 'current/runtime').resolve()
        self.assertEqual(current, self.root / 'runtimes' / first['runtime']['sha256'])
        self.assertEqual((current / 'opt/cuenca/cuenca-host').read_bytes(), b'a')
        # The unpack keeps no set-ID bit and no link outside the folder is followed.
        self.assertEqual((current / 'usr/bin/python3').stat().st_mode & 0o7777, 0o755)
        self.assertEqual(os.readlink(current / 'usr/bin/cc'), '/etc/alternatives/cc')
        for name in ('state', 'proc', 'dev', 'tmp'):
            self.assertTrue((current / name).is_dir())
        table = json.loads((self.root / 'current/toolchains.json').read_text())
        self.assertEqual(sorted(table), sorted(SET['toolchains']))
        self.assertTrue(all(Path(entry['directory']).parent == self.root / 'toolchains' for entry in table.values()))
        self.assertEqual(software.installed_id(self.root), first['id'])
        # The host program of the runtime ran, and each toolchain passed the offline and the native build preflights.
        self.assertEqual([call.args[0] for call in self.runner.call_args_list][0], [str(current / 'opt/cuenca/cuenca-host'), '--help'])
        self.assertEqual(self.runner.call_count, 5)
        self.assertTrue(all(call.args[0][call.args[0].index('--ro-bind') + 1] == str(current) for call in self.runner.call_args_list[1:]))
        # An installation with the same pin reuses every archive: nothing is downloaded again.
        downloads = len(self.server.requests)
        with patch.object(toolchain_fetch.urllib.request, 'urlopen', side_effect=AssertionError('downloaded again')):
            software.install(json.dumps(first), self.root, **self.kwargs())
        self.assertEqual(len(self.server.requests), downloads)
        self.assertEqual(software.installed_id(self.root), first['id'])
        # The same pin changes nothing.
        (self.root / 'pin.json').write_bytes(software.canonical(first))
        self.assertFalse(software.update(self.root, **self.kwargs()))
        # A new pin with a new runtime and one new toolchain.
        second = self.pin('b', ('rc1-a', 'rc2-b'))
        (self.root / 'pin.json').write_bytes(software.canonical(second))
        (self.root / '.previous-0123').mkdir()
        self.assertTrue(software.update(self.root, **self.kwargs()))
        self.assertEqual((self.root / 'current/runtime/opt/cuenca/cuenca-host').read_bytes(), b'b')
        self.assertEqual(sorted(p.name for p in (self.root / 'runtimes').iterdir()), [second['runtime']['sha256']])
        self.assertEqual(sorted(p.name for p in (self.root / 'toolchains').iterdir()),
                         sorted(entry['amd64']['sha256'] for entry in second['toolchain_set']['toolchains'].values()))
        self.assertEqual(sorted(p.name for p in self.root.iterdir()), ['current', 'pin.json', 'runtimes', 'selections', 'toolchains'])
        self.assertEqual([p.name for p in (self.root / 'selections').iterdir()], [software.selection(self.root).name])
        self.assertEqual(software.installed_id(self.root), second['id'])

    def test_a_wrong_archive_keeps_current_and_the_table(self):
        first = self.pin('a', ('rc1-a', 'rc2-a'))
        software.install(json.dumps(first), self.root, **self.kwargs())
        table = (self.root / 'current/toolchains.json').read_bytes()
        second = self.pin('b', ('rc1-a', 'rc2-a'))
        # The bucket serves other bytes of the same size.
        path = '/runtimes/' + second['runtime']['sha256'] + '.tar.zst'
        self.server.objects[path] = bytes(len(self.server.objects[path]))
        (self.root / 'pin.json').write_bytes(software.canonical(second))
        with self.assertRaisesRegex(ValueError, 'checksum'):
            software.update(self.root, **self.kwargs())
        self.assertEqual((self.root / 'current/runtime/opt/cuenca/cuenca-host').read_bytes(), b'a')
        # pin.json names the installed software again: a later start does not try the failed pin.
        self.assertEqual(software.read_pin(self.root / 'pin.json'), first)
        self.assertFalse(software.update(self.root, **self.kwargs()))
        self.assertEqual((self.root / 'current/toolchains.json').read_bytes(), table)
        self.assertEqual(software.installed_id(self.root), first['id'])
        self.assertEqual(sorted(p.name for p in (self.root / 'runtimes').iterdir()), [first['runtime']['sha256']])
        # A failed preflight also keeps the installed software.
        self.server.objects[path] = rootfs_archive('b')
        (self.root / 'pin.json').write_bytes(software.canonical(second))
        self.runner.side_effect = subprocess.CalledProcessError(1, 'bwrap')
        with self.assertRaises(subprocess.CalledProcessError):
            software.update(self.root, **self.kwargs())
        self.assertEqual((self.root / 'current/runtime/opt/cuenca/cuenca-host').read_bytes(), b'a')
        self.assertEqual(software.installed_id(self.root), first['id'])

    def test_a_failure_at_any_step_before_the_switch_keeps_the_installed_selection(self):
        first = self.pin('a', ('rc1-a', 'rc2-a'))
        software.install(json.dumps(first), self.root, **self.kwargs())
        selected = software.selection(self.root)
        files = {path: path.read_bytes() for path in sorted(selected.iterdir()) if path.is_file()}
        used = [self.root / 'runtimes' / first['runtime']['sha256']] + [
            Path(entry['directory']) for entry in json.loads((selected / 'toolchains.json').read_text()).values()]
        second = self.pin('b', ('rc1-b', 'rc2-b'))
        real_write = software.write_json

        def write_selection(path, value):
            if 'selections' in str(path):
                raise OSError('disk full')
            return real_write(path, value)
        steps = dict(runtime=patch.object(software, 'fetch_runtime', side_effect=OSError('download')),
                     toolchains=patch.object(software.toolchain_fetch, 'install', side_effect=ValueError('digest')),
                     host=patch.object(software, 'check_host_program', side_effect=ValueError('host')),
                     preflights=patch.object(software, 'checks', side_effect=ValueError('preflight')),
                     selection=patch.object(software, 'write_json', side_effect=write_selection),
                     link=patch.object(software, 'switch', side_effect=OSError('rename')))
        for step, failure in steps.items():
            with self.subTest(step=step):
                (self.root / 'pin.json').write_bytes(software.canonical(second))
                with failure, self.assertRaises((OSError, ValueError)):
                    software.update(self.root, **self.kwargs())
                self.assertEqual(software.selection(self.root), selected)
                self.assertEqual({path: path.read_bytes() for path in files}, files)
                self.assertEqual(software.installed_id(self.root), first['id'])
                self.assertEqual(software.read_pin(self.root / 'pin.json'), first)
                # The next start removes what the failed step left, and nothing that the selection uses.
                self.assertFalse(software.update(self.root, **self.kwargs()))
                self.assertTrue(all(path.is_dir() for path in used))
                self.assertEqual([p.name for p in (self.root / 'selections').iterdir()], [selected.name])

    def test_a_pin_must_match_its_id_and_fields(self):
        pin = self.pin('a', ('rc1-a', 'rc2-a'))
        software.check_pin(pin)
        for change in (dict(id='0' * 64), dict(extra=1), dict(runtime=dict(pin['runtime'], url='http://cache.example.org/r')),
                       dict(runtime=dict(pin['runtime'], bytes=0))):
            with self.subTest(change=change), self.assertRaises(ValueError):
                software.check_pin(dict(pin, **change))
        self.assertIsNone(software.read_pin(self.root / 'pin.json'))
        self.assertFalse(software.update(self.root, **self.kwargs()))


class FolderTests(unittest.TestCase):
    """Root makes the software folder once and never reads, runs or removes a file below it."""

    def test_the_installer_runs_the_build_user_in_the_folder(self):
        import configure
        with tempfile.TemporaryDirectory() as temporary:
            folder = Path(temporary).resolve() / 'software'
            calls = []

            def runner(command, **kwargs):
                calls.append((command, kwargs['input']))
                return SimpleNamespace(returncode=0, stdout='', stderr='')
            pin = dict(id='a' * 64)
            with patch.object(configure.os, 'chown') as chown:
                self.assertTrue(configure.install_software(pin, False, folder, Path('/opt/cuenca/deployment/host/software.py'), runner))
                chown.assert_called_once_with(folder, 10001, 10001)
                # The folder stays; the owner's full installation lets the build user empty it.
                self.assertTrue(configure.install_software(pin, True, folder, Path('/opt/cuenca/deployment/host/software.py'), runner))
                chown.assert_called_once()
            command, data = calls[0]
            self.assertEqual(json.loads(data), pin)
            self.assertEqual(command[-4:], ['/usr/bin/python3', '-I', '/opt/cuenca/deployment/host/software.py', 'install'])
            self.assertEqual(calls[1][0][-2:], ['install', '--wipe'])
            for value in ('User=10001', 'NoNewPrivileges=yes', 'CapabilityBoundingSet=', 'ProtectSystem=strict',
                          'BindPaths=/var/lib/cuenca:/state', 'ReadWritePaths=/state /opt/cuenca/software'):
                self.assertIn('--property=' + value, command)
            with patch('sys.stderr', io.StringIO()):
                self.assertFalse(configure.install_software(pin, False, folder, Path('/x/software.py'),
                                                            lambda *a, **k: SimpleNamespace(returncode=1, stdout='', stderr='checksum')))

    def test_a_wipe_empties_the_folder_before_the_installation(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            (root / 'runtimes/old').mkdir(parents=True)
            (root / 'runtimes/old').chmod(0o555)
            with patch.object(software, 'attempt') as attempt:
                pin = software.make_pin(dict(url='https://cache.example.org/r.tar.zst', sha256='e' * 64, bytes=1), SET)
                software.install(json.dumps(pin), root, wipe=True)
            attempt.assert_called_once()
            self.assertEqual(sorted(p.name for p in root.iterdir()), ['pin.json'])


class PreflightTests(unittest.TestCase):
    def test_offline_preflight_runs_the_toolchain_in_the_offline_sandbox(self):
        runner = Mock(return_value=SimpleNamespace(stdout='offline executor preflight passed\n'))
        software.preflight(Path('/software/runtime'), Path('/trusted/bwrap'), Path('/software/lean'), runner)
        args = runner.call_args.args[0]
        self.assertEqual(args[0], '/trusted/bwrap')
        for flag in ('--disable-userns', '--assert-userns-disabled', '--unshare-net', '--unshare-pid', '--proc', '--dev', '--clearenv'):
            self.assertIn(flag, args)
        self.assertEqual(args[args.index('--ro-bind') + 1:args.index('--ro-bind') + 3], ['/software/runtime', '/'])
        self.assertIn('/opt/lean', args)
        self.assertNotIn('/var/lib/cuenca', args)
        compile(args[-1], '<offline-probe>', 'exec')
        with self.assertRaises(ValueError):
            software.preflight(Path('/r'), Path('/b'), Path('/l'), Mock(return_value=SimpleNamespace(stdout='wrong')))

    def test_preparation_probe_builds_with_the_pinned_lean(self):
        with tempfile.TemporaryDirectory() as directory:
            lean = Path(directory) / 'lean'
            (lean / 'bin').mkdir(parents=True)
            for name in ('clang', 'llvm-ar', 'leanc'):
                (lean / 'bin' / name).touch()
            runner = Mock(return_value=SimpleNamespace(stdout='native preparation passed\n'))
            software.preparation_preflight(Path('/r'), Path('/b'), lean, runner)
            args = runner.call_args.args[0]
            compile(args[-1], '<preparation-probe>', 'exec')
            self.assertIn('--unshare-net', args)
            (lean / 'bin/clang').unlink()
            with self.assertRaisesRegex(ValueError, 'lacks clang'):
                software.preparation_preflight(Path('/r'), Path('/b'), lean, runner)

    def test_overlay_preflight_mounts_a_private_upper_over_a_read_only_shared_lower(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory).resolve()

            def passed(args, **kwargs):
                upper = Path(args[args.index('--overlay') + 1])
                (upper / '0000000000000001.art').write_bytes(b'new')
                (upper / '0000000000000000.art').write_bytes(b'changed')
                return SimpleNamespace(stdout='overlay preflight passed\n')
            runner = Mock(side_effect=passed)
            software.overlay_preflight(Path('/software/runtime'), Path('/trusted/bwrap'), runner, state)
            args = runner.call_args.args[0]
            for flag in ('--disable-userns', '--assert-userns-disabled', '--unshare-pid', '--clearenv', '--overlay-src'):
                self.assertIn(flag, args)
            # The Lake sandbox keeps the network; it has no /config and an empty /state.
            self.assertNotIn('--unshare-net', args)
            self.assertNotIn('/etc/cuenca', ' '.join(args))
            self.assertEqual(args[args.index('--tmpfs', args.index('/tmp')) + 1], '/state')
            overlay = args.index('--overlay')
            self.assertEqual(args[overlay + 3], '/state/view/artifacts')
            probe = Path(args[args.index('--overlay-src') + 1]).parent
            self.assertEqual(probe.parent, state)
            self.assertEqual([args[overlay + 1], args[overlay + 2]], [str(probe / 'upper'), str(probe / 'work')])
            self.assertEqual(list(state.iterdir()), [])
            # No result in the private upper means the mount did not isolate writes.
            runner = Mock(return_value=SimpleNamespace(stdout='overlay preflight passed\n'))
            with self.assertRaisesRegex(ValueError, 'private upper'):
                software.overlay_preflight(Path('/r'), Path('/b'), runner, state)
            self.assertEqual(list(state.iterdir()), [])

    def test_a_native_cache_head_also_runs_the_overlay_preflight(self):
        calls = []
        layouts = {Path('/l1'): [Path('/l1'), Path('/l1/stock')], Path('/l2'): [Path('/l2/stock')]}
        with patch.object(software, 'preflight', side_effect=lambda *a: calls.append(('offline', a[2]))), \
             patch.object(software, 'preparation_preflight', side_effect=lambda *a: calls.append(('preparation', a[2]))), \
             patch.object(software, 'overlay_preflight', side_effect=RuntimeError('overlay refused')), \
             patch.object(software.toolchain_fetch, 'capabilities', side_effect=layouts.__getitem__):
            software.checks(Path('/r'), Path('/b'), ['/l1', '/l2'], False)
            self.assertEqual(calls, [(step, root) for root in [Path('/l1'), Path('/l1/stock'), Path('/l2/stock')]
                                     for step in ['offline', 'preparation']])
            with self.assertRaisesRegex(RuntimeError, 'overlay refused'):
                software.checks(Path('/r'), Path('/b'), ['/l1'], True)


if __name__ == '__main__':
    unittest.main()
