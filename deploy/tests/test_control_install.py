"""The control node installs the controller and the cache service as sandboxed systemd services, without Docker."""
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import urllib.error

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / 'host'))
sys.path.insert(0, str(ROOT / 'tests'))
import configure  # noqa: E402
import control_install as ci  # noqa: E402
sys.path.insert(0, str(ROOT / 'scripts'))
import cluster_install  # noqa: E402
import identity_fixture  # noqa: E402
import publisher_config  # noqa: E402

UNITS = ROOT / 'host/systemd/control'
IDENTITY = '6f1d8c3e-2b7a-4c55-9e0f-0123456789ab'
KEY = base64.b64encode(b'k' * 32).decode()


def unit(name):
    """The [Service] and [Unit] entries of a unit; repeated keys keep every value."""
    entries = {}
    section = None
    for line in (UNITS / name).read_text().splitlines():
        if line.startswith('['):
            section = line.strip('[]')
        elif '=' in line and not line.startswith('#'):
            key, value = line.split('=', 1)
            entries.setdefault((section, key), []).append(value)
    return entries


def artifact(path, members=None):
    """A control artifact of fixture members; give its SHA-256."""
    if members is None:
        members = [('cuenca-source.json', b'{"revision": "fixture"}'), ('bin/', None),
                   ('bin/cuenca-controller', b'controller fixture'), ('bin/cuenca-cache', b'cache fixture')]
    with tarfile.open(path, 'w:gz') as tar:
        for name, content in members:
            entry = tarfile.TarInfo(name.rstrip('/'))
            if content is None:
                entry.type = tarfile.DIRTYPE
                entry.mode = 0o755
                tar.addfile(entry)
            elif isinstance(content, tuple):
                entry.type, entry.linkname = content
                tar.addfile(entry)
            else:
                entry.size = len(content)
                entry.mode = 0o755
                tar.addfile(entry, io.BytesIO(content))
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


class ControlUnitTests(unittest.TestCase):
    def test_units_name_the_programs_and_their_paths(self):
        controller, cache = unit('cuenca-controller.service'), unit('cuenca-cache.service')
        command = controller[('Service', 'ExecStart')][0].split()
        self.assertEqual(command[0], '/opt/cuenca-control/current/bin/cuenca-controller')
        self.assertEqual(command[1:], ['--config', '/config/controller.json', '--state', '/state/controller',
                                       '--listen', '127.0.0.1:8095', '--public-listen', '127.0.0.1:8097'])
        self.assertEqual(cache[('Service', 'ExecStart')], ['/opt/cuenca-control/current/bin/cuenca-cache serve --config /config/cache.json'])
        # Each service reads its own identity of the state volume at /config/identity.
        self.assertEqual(controller[('Service', 'BindReadOnlyPaths')], ['%s:/config' % ci.CONTROLLER_CONFIG,
                                                                         '%s/controller:/config/identity' % ci.IDENTITY])
        self.assertEqual(controller[('Service', 'BindPaths')], ['%s:/state/controller' % ci.CONTROLLER_STATE])
        self.assertEqual(controller[('Service', 'TemporaryFileSystem')], ['/state:ro'])
        self.assertEqual(cache[('Service', 'BindReadOnlyPaths')], ['%s:/config' % ci.CACHE_CONFIG, '%s/cache:/config/identity' % ci.IDENTITY])
        self.assertEqual(cache[('Service', 'BindPaths')], ['%s:%s' % (ci.CATALOG, publisher_config.CONTAINER_CATALOG),
                                                           '%s:/state' % ci.CACHE_STATE])
        for entries in (controller, cache):
            self.assertEqual(entries[('Unit', 'Requires')], ['wg-quick@cuenca.service cuenca-firewall.service'])

    def test_units_run_as_static_users_with_limits(self):
        for name, user, uid, memory, cpu in (('cuenca-controller.service', 'cuenca-controller', ci.CONTROLLER_USER, '512M', '100%'),
                                             ('cuenca-cache.service', 'cuenca-cache', publisher_config.CACHE_USER, '2G', '200%')):
            with self.subTest(unit=name):
                entries = unit(name)
                text = (UNITS / name).read_text()
                self.assertEqual(ci.ACCOUNTS[user], uid)
                self.assertEqual(entries[('Service', 'User')], [user])
                self.assertEqual(entries[('Service', 'Group')], [user])
                for key, value in (('NoNewPrivileges', 'yes'), ('CapabilityBoundingSet', ''), ('AmbientCapabilities', ''),
                                   ('ProtectSystem', 'strict'), ('ProtectHome', 'yes'), ('PrivateTmp', 'yes'),
                                   ('MemoryMax', memory), ('MemorySwapMax', '0'), ('CPUQuota', cpu), ('TasksMax', '512'),
                                   ('Restart', 'on-failure'), ('UMask', '0077')):
                    self.assertEqual(entries[('Service', key)], [value], key)
                self.assertNotIn('docker', text.lower())
                self.assertNotIn('DynamicUser', text)
                self.assertNotIn('launch.py', text)

    def test_each_service_cannot_see_the_other_services_files(self):
        controller = unit('cuenca-controller.service')[('Service', 'InaccessiblePaths')][0].split()
        cache = unit('cuenca-cache.service')[('Service', 'InaccessiblePaths')][0].split()
        self.assertIn('-/etc/cuenca-cache', controller)
        self.assertIn('-' + str(ci.CATALOG), controller)
        self.assertIn('-' + str(ci.CACHE_STATE), controller)
        self.assertIn('-/etc/cuenca-controller', cache)
        self.assertIn('-' + str(ci.CONTROLLER_STATE), cache)
        for hidden in (controller, cache):
            self.assertIn('-/etc/wireguard', hidden)
            self.assertIn('-' + str(ci.WIREGUARD), hidden)

    def test_host_installation_copies_no_control_unit(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp)
            configure.copy_units(ROOT / 'host/systemd', target)
            self.assertFalse((target / 'control').exists())
            self.assertFalse((target / 'cuenca-controller.service').exists())
            self.assertFalse((target / 'cuenca-cache.service').exists())


class ControlInstallTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve() / 'root'
        self.payload = Path(temp.name).resolve() / 'payload'
        (self.root / 'var/tmp').mkdir(parents=True)
        (self.root / 'etc/wireguard').mkdir(parents=True)
        (self.root / 'etc/systemd/system').mkdir(parents=True)
        (self.root / 'etc/wireguard/cuenca.key').write_text(KEY + '\n')
        # The fixture keeps the state in the temporary directory, not on a volume.
        (self.root / 'etc/cuenca-control').mkdir(parents=True)
        (self.root / 'etc/cuenca-control/state-on-root-disk').touch()
        credentials = self.payload / 'controller/credentials'
        credentials.mkdir(parents=True)
        (self.payload / 'controller/controller.json').write_text('{"fixture": true, "reserve_bytes": 1048576}')
        (self.payload / 'controller/policy.json').write_text('{"version": 1}')
        (credentials / 'principal-ci').write_text('dummy-fixture-token\n')
        self.certificates = {service: identity_fixture.certificate(service, 'control') for service in ci.IDENTITIES}
        (self.payload / 'controller/trust.json').write_text(json.dumps([
            dict(name='control/cache', role='cache', certificate=self.certificates['cache']),
            dict(name='control/observer', role='observer', certificate=self.certificates['observer']),
            dict(name='control/controller', role='admin', certificate=self.certificates['controller'])]))
        # The installer's inspection made the identities of the control services on the state volume.
        for service, certificate in self.certificates.items():
            directory = self.root / str(ci.IDENTITY / service).lstrip('/')
            directory.mkdir(parents=True)
            (directory / 'key.pem').write_text('key of ' + service)
            (directory / 'cert.pem').write_text(certificate)
        (self.payload / 'wireguard.conf').write_text('[Interface]\nPrivateKey = @PRIVATE_KEY@\n')
        (self.payload / 'firewall.nft').write_text('table inet cuenca {}\n')
        self.digest = artifact(self.payload / ci.ARTIFACT)
        self.control(artifact_sha256=self.digest)
        self.calls, self.owners, self.accounts, self.ready = [], {}, [], []
        self.answers = {}
        self.enterContext(patch.object(ci, 'require_root'))
        self.enterContext(patch.object(os, 'chown', side_effect=self.chown))
        self.enterContext(patch.object(os, 'fchown'))
        self.enterContext(patch.object(ci, 'ensure_account', side_effect=lambda name, uid, runner: self.accounts.append((name, uid))))

    def control(self, **changes):
        value = dict(version=1, instance_id=IDENTITY, artifact_sha256='0' * 64)
        value.update(changes)
        (self.payload / 'control.json').write_text(json.dumps(value))

    def chown(self, path, uid, gid, follow_symlinks=True):
        self.owners[str(Path(path).relative_to(self.root)) if str(path).startswith(str(self.root)) else 'outside'] = (uid, gid)

    def runner(self, args, **kwargs):
        self.calls.append(list(args))
        returncode, stderr = self.answers.get(args[0], (0, ''))
        if args[0] == 'unshare' and kwargs.get('check') is None:
            return subprocess.CompletedProcess(args, returncode, '', stderr)
        if returncode and kwargs.get('check'):
            raise subprocess.CalledProcessError(returncode, args)
        return subprocess.CompletedProcess(args, returncode, '', stderr)

    def install(self):
        return ci.install(self.payload, self.root, self.runner, ready=lambda runner, cache: self.ready.append(cache))

    def systemctl(self):
        return [call[1:] for call in self.calls if call[0] == 'systemctl']

    def test_refuses_state_that_is_not_on_a_mounted_volume(self):
        (self.root / 'etc/cuenca-control/state-on-root-disk').unlink()
        with self.assertRaisesRegex(ValueError, 'not a mount point'):
            self.install()
        self.assertEqual(self.calls, [])

    def test_installs_release_users_directories_units_and_services_without_docker(self):
        result = self.install()
        base = self.root / 'opt/cuenca-control/releases' / self.digest
        self.assertEqual((base / 'bin/cuenca-controller').read_bytes(), b'controller fixture')
        self.assertEqual(stat.S_IMODE((base / 'bin/cuenca-cache').stat().st_mode), 0o755)
        self.assertEqual(stat.S_IMODE((base / 'cuenca-source.json').stat().st_mode), 0o644)
        self.assertEqual(os.readlink(self.root / 'opt/cuenca-control/current'), 'releases/' + self.digest)
        self.assertEqual(self.accounts, [('cuenca-controller', 10002), ('cuenca-cache', 10003)])
        for path, uid, gid, mode in ci.DIRECTORIES:
            relative = str(path.relative_to('/'))
            self.assertEqual(self.owners[relative], (uid, gid), relative)
            self.assertEqual(stat.S_IMODE((self.root / relative).stat().st_mode), mode, relative)
        self.assertEqual(self.owners['var/lib/cuenca-control/controller'], (10002, 10002))
        self.assertEqual(self.owners['etc/cuenca-controller/credentials/principal-ci'], (0, 10002))
        self.assertEqual(stat.S_IMODE((self.root / 'etc/cuenca-controller').stat().st_mode), 0o750)
        for name in ('cuenca-controller.service', 'cuenca-cache.service'):
            self.assertEqual((self.root / 'etc/systemd/system' / name).read_bytes(), (UNITS / name).read_bytes())
        self.assertTrue((self.root / 'opt/cuenca-control/deployment/host/control_install.py').is_file())
        self.assertEqual((self.root / 'etc/cuenca/firewall.nft').read_text(), 'table inet cuenca {}\n')
        self.assertFalse((self.root / 'etc/cuenca/config.json').exists())
        self.assertIn('PrivateKey = ' + KEY, (self.root / 'etc/wireguard/cuenca.conf').read_text())
        self.assertEqual(os.readlink(self.root / 'etc/wireguard/cuenca.key'), str(ci.WIREGUARD_KEY))
        self.assertEqual((self.root / 'var/lib/cuenca-control/wireguard/cuenca.key').read_text(), KEY + '\n')
        self.assertFalse(any('docker' in ' '.join(call) for call in self.calls))
        self.assertEqual(self.calls[0], ['nft', '-c', '-f', str(self.payload / 'firewall.nft')])
        # The new controller checks the payload's configuration as its own user, without network.
        check = next(call for call in self.calls if call[0] == 'unshare')
        self.assertIn('--net', check)
        self.assertIn('--reuid=10002', check[check.index('-c') + 1])
        self.assertEqual(check[-4:], [str(base / 'bin/cuenca-controller'), '--config', '/config/controller.json', '--check'])
        # The check reads the controller's identity as the service will.
        self.assertIn(str(ci.IDENTITY / 'controller'), check)
        self.assertEqual(check[check.index(str(ci.IDENTITY / 'controller')) + 1], '/config/identity')
        systemctl = self.systemctl()
        self.assertLess(systemctl.index(['stop', 'cuenca-controller.service']), systemctl.index(['daemon-reload']))
        self.assertEqual(systemctl[-2:], [['enable', 'cuenca-controller.service'], ['restart', 'cuenca-controller.service']])
        self.assertNotIn(['restart', 'cuenca-cache.service'], systemctl)
        self.assertIn(['disable', '--now', 'nftables.service'], systemctl)
        self.assertEqual(self.ready, [False])
        self.assertEqual(result['cache'], 'not configured')
        self.assertEqual(result['release'], self.digest)
        receipt = json.loads((self.root / 'etc/cuenca-control/install.json').read_text())
        self.assertEqual(receipt['instance_id'], IDENTITY)
        self.assertNotIn('dummy-fixture-token', json.dumps(result) + json.dumps(receipt))

    def test_the_identities_are_kept_with_their_owners_and_modes(self):
        self.install()
        for service, (group, mode) in dict(controller=(10002, 0o640), cache=(10003, 0o640), observer=(0, 0o600)).items():
            directory = 'var/lib/cuenca-control/identity/' + service
            for path, expected in ((directory, 0o750), (directory + '/key.pem', mode), (directory + '/cert.pem', 0o644)):
                self.assertEqual(self.owners[path], (0, group), path)
                self.assertEqual(stat.S_IMODE((self.root / path).stat().st_mode), expected, path)
            # The installation never makes or replaces an identity.
            self.assertEqual((self.root / directory / 'key.pem').read_text(), 'key of ' + service)
        self.assertEqual(stat.S_IMODE((self.root / 'var/lib/cuenca-control/identity').stat().st_mode), 0o755)
        # The controller's trust file is installed beside its configuration; its identity has a mount point.
        config = self.root / 'etc/cuenca-controller'
        self.assertEqual(json.loads((config / 'trust.json').read_text()), json.loads((self.payload / 'controller/trust.json').read_text()))
        self.assertEqual(self.owners['etc/cuenca-controller/trust.json'], (0, 10002))
        self.assertTrue((config / 'identity').is_dir())
        self.assertEqual(list((config / 'identity').iterdir()), [])

    def test_a_node_without_its_identities_is_refused(self):
        key = self.root / 'var/lib/cuenca-control/identity/cache/key.pem'
        key.unlink()
        self.assertRefusedBeforeAnyChange('no identity of the cache')
        key.symlink_to(self.root / 'var/lib/cuenca-control/identity/controller/key.pem')
        self.assertRefusedBeforeAnyChange('no identity of the cache')

    def test_readiness_is_a_successful_status_call(self):
        runner = lambda args, **kwargs: subprocess.CompletedProcess(args, 0)
        ci.wait_ready(runner, False, status=lambda: dict(queued=0), timeout=5)
        refused = urllib.error.HTTPError(ci.PRIVATE_URL + '/v1/status', 401, 'unauthorized', {}, None)
        with self.assertRaisesRegex(RuntimeError, 'did not become ready'):
            ci.wait_ready(runner, False, status=lambda: (_ for _ in ()).throw(refused), timeout=0.1)

    def test_reinstall_is_idempotent_and_keeps_the_state(self):
        self.install()
        store = self.root / 'var/lib/cuenca-control/controller/requests'
        store.mkdir()
        owners, calls = dict(self.owners), list(self.calls)
        self.owners.clear()
        self.calls.clear()
        self.install()
        self.assertTrue(store.is_dir())
        self.assertEqual(os.readlink(self.root / 'opt/cuenca-control/current'), 'releases/' + self.digest)
        # The configuration check stages its copy in a new private directory each time.
        installed = lambda found: {key: value for key, value in found.items() if not key.startswith('var/tmp/')}
        self.assertEqual(installed(self.owners), installed(owners))
        self.assertEqual([call for call in self.calls if call[0] != 'unshare'], [call for call in calls if call[0] != 'unshare'])
        self.assertEqual(os.listdir(self.root / 'opt/cuenca-control/releases'), [self.digest])

    def test_an_installed_profile_is_rewritten_or_refused_before_a_service_stops(self):
        import native_cache_config
        environment = 'a' * 64
        operator = self.payload.parent / 'operator' / 'rh'
        operator.mkdir(parents=True)
        config = (b'[[cache.service]]\nname = "cuenca"\nkind = "s3"\nartifactEndpoint = "https://cache.example.org/a"\n'
                  b'revisionEndpoint = "https://cache.example.org/r"\n')
        (operator / 'reader.toml').write_bytes(config)
        (operator / 'profile.json').write_text(json.dumps(dict(
            config='reader.toml', config_sha256=hashlib.sha256(config).hexdigest(),
            scope='cuenca/rh/' + environment, mappings=[])))
        native_cache_config.stage_catalog(operator.parent, self.payload / 'native-lake-cache', {"test/lean:v1":dict(cache_key=environment,sha256="d"*64)}, ['rh'])
        self.control(artifact_sha256=self.digest, toolchains={"test/lean:v1":dict(cache_key=environment,sha256="d"*64)})
        self.install()
        profile = self.root / str(ci.CATALOG).lstrip('/') / environment / 'rh' / 'profile.json'
        current = json.loads(profile.read_text())
        # The control node gives the project its catalog generation, and a reinstall keeps it.
        self.assertRegex(current['catalog_generation'], r'^[a-f0-9]{32}$')
        self.install()
        self.assertEqual(json.loads(profile.read_text()), current)
        # A profile of an earlier release holds a field that the current schema refuses.
        profile.write_text(json.dumps(dict(current, remote_pack=True)))
        self.calls.clear()
        with self.assertRaisesRegex(ValueError, 'fields differ'):
            self.install()
        self.assertFalse(any(call[:2] == ['systemctl', 'stop'] for call in self.calls))
        # An installed profile that cannot be kept stops no service.
        profile.write_text(json.dumps(dict(current, config_sha256='0' * 64, config=current['config'].rsplit('/', 1)[0] + '/' + '0' * 64 + '.toml')))
        self.calls.clear()
        with self.assertRaisesRegex(ValueError, 'No such file'):
            self.install()
        self.assertFalse(any(call[:2] == ['systemctl', 'stop'] for call in self.calls))

    def test_a_new_release_switches_the_link_and_removes_the_old_release(self):
        self.install()
        newer = artifact(self.payload / ci.ARTIFACT, [('cuenca-source.json', b'{}'), ('bin/cuenca-controller', b'new'),
                                                      ('bin/cuenca-cache', b'new cache')])
        self.control(artifact_sha256=newer)
        self.install()
        self.assertEqual(os.readlink(self.root / 'opt/cuenca-control/current'), 'releases/' + newer)
        self.assertEqual(os.listdir(self.root / 'opt/cuenca-control/releases'), [newer])

    def test_refuses_a_reserve_that_is_not_below_the_free_space_target(self):
        volume = os.statvfs(self.root)
        target = ci.contracts.free_space_target(volume.f_blocks * volume.f_frsize)
        for reserve in (target, None):
            (self.payload / 'controller/controller.json').write_text(json.dumps({'reserve_bytes': reserve}))
            self.calls.clear()
            with self.assertRaisesRegex(ValueError, 'reserve_bytes'):
                self.install()
            self.assertFalse(any(call[:2] == ['systemctl', 'stop'] for call in self.calls))

    def test_cache_service_starts_only_with_its_configuration(self):
        # The configuration of an earlier release has no mount point for the identity.
        (self.root / 'etc/cuenca-cache').mkdir(parents=True)
        (self.root / 'etc/cuenca-cache/cache.json').write_text('{}')
        runner, targets = self.runner, []

        def check(args, **kwargs):
            if args[0] == 'unshare' and 'check' in args:
                # The bind of the identity needs its mount point at the time of the check.
                targets.append((self.root / 'etc/cuenca-cache/identity').is_dir())
            return runner(args, **kwargs)

        self.runner = check
        result = self.install()
        self.assertEqual(targets, [True])
        checks = [call for call in self.calls if call[0] == 'unshare']
        self.assertEqual(len(checks), 2)
        self.assertIn('--reuid=10003', checks[1][checks[1].index('-c') + 1])
        self.assertIn('/etc/cuenca-cache', checks[1])
        self.assertEqual(checks[1][checks[1].index(str(ci.IDENTITY / 'cache')) + 1], '/config/identity')
        self.assertTrue((self.root / 'etc/cuenca-cache/identity').is_dir())
        self.assertEqual(checks[1][-4:], [str(self.root / 'opt/cuenca-control/releases' / self.digest / 'bin/cuenca-cache'),
                                          'check', '--config', '/config/cache.json'])
        self.assertEqual(self.systemctl()[-2:], [['enable', 'cuenca-cache.service'], ['restart', 'cuenca-cache.service']])
        self.assertEqual(result['cache'], 'active')
        self.assertEqual(self.ready, [True])

    def test_old_export_address_waits_for_automatic_reconciliation(self):
        config = self.root / 'etc/cuenca-cache/cache.json'
        config.parent.mkdir(parents=True)
        config.write_text(json.dumps(dict(export_listen='127.0.0.1:8098')))
        runner = self.runner

        def stale_address(args, **kwargs):
            result = runner(args, **kwargs)
            if args[0] == 'unshare' and 'check' in args:
                diagnostic = 'WARN host certificate expired\ncuenca-cache: this release requires export_listen ' + ci.EXPORT_LISTEN
                return subprocess.CompletedProcess(args, 3, '', diagnostic)
            return result

        self.runner = stale_address
        self.assertEqual(self.install()['cache'], ci.CACHE_PENDING)
        self.assertIn(['disable', ci.CACHE_UNIT], self.systemctl())
        self.assertNotIn(['restart', ci.CACHE_UNIT], self.systemctl())
        self.assertEqual(self.ready, [False])

    def test_refused_cache_configuration_leaves_the_service_disabled(self):
        (self.root / 'etc/cuenca-cache').mkdir(parents=True)
        (self.root / 'etc/cuenca-cache/cache.json').write_text('{}')
        runner = self.runner

        def cache_refusal(args, **kwargs):
            result = runner(args, **kwargs)
            if args[0] == 'unshare' and 'check' in args:
                return subprocess.CompletedProcess(args, 1, '', 'WARN host certificate expired\ncuenca-cache: unknown field old_setting')
            return result

        self.runner = cache_refusal
        result = self.install()
        self.assertEqual(result['cache'], 'configuration refused; run services cache')
        self.assertEqual(result['cache_message'], 'cuenca-cache: unknown field old_setting')
        self.assertIn(['disable', ci.CACHE_UNIT], self.systemctl())
        self.assertNotIn(['restart', ci.CACHE_UNIT], self.systemctl())
        self.assertEqual(self.ready, [False])
        self.calls.clear()

        def failed_check(args, **kwargs):
            result = runner(args, **kwargs)
            if args[0] == 'unshare' and 'check' in args:
                return subprocess.CompletedProcess(args, 1, '', 'unshare: operation not permitted')
            return result

        self.runner = failed_check
        with self.assertRaisesRegex(ValueError, 'could not be checked \\(1\\): unshare: operation not permitted'):
            self.install()
        self.assertNotIn(['stop', ci.CACHE_UNIT], self.systemctl())

    def assertRefusedBeforeAnyChange(self, message):
        with self.assertRaisesRegex(ValueError, message):
            self.install()
        self.assertFalse(any(call[:2] == ['systemctl', 'stop'] for call in self.calls))
        self.assertFalse((self.root / 'opt/cuenca-control/current').exists())
        self.assertEqual(os.listdir(self.root / 'etc/systemd/system'), [])

    def test_refuses_bad_artifacts(self):
        good = [('cuenca-source.json', b'{}'), ('bin/cuenca-controller', b'c'), ('bin/cuenca-cache', b'c')]
        cases = (
            ('symbolic link', good[:2] + [('bin/cuenca-cache', (tarfile.SYMTYPE, '/bin/sh'))], 'unexpected member'),
            ('hard link', good[:2] + [('bin/cuenca-cache', (tarfile.LNKTYPE, 'bin/cuenca-controller'))], 'unexpected member'),
            ('extra member', good + [('bin/sh', b'x')], 'unexpected member'),
            ('traversal', good + [('../etc/passwd', b'x')], 'unexpected member'),
            ('absolute path', good + [('/opt/x', b'x')], 'unexpected member'),
            ('duplicate', good + [('bin/cuenca-cache', b'again')], 'unexpected member'),
            ('device', good + [('bin/null', (tarfile.CHRTYPE, ''))], 'unexpected member'),
            ('missing binary', good[:2], 'lacks bin/cuenca-cache'),
            ('invalid source', [('cuenca-source.json', b'[]')] + good[1:], 'cuenca-source.json'),
        )
        for name, members, message in cases:
            with self.subTest(case=name):
                self.calls.clear()
                self.control(artifact_sha256=artifact(self.payload / ci.ARTIFACT, members))
                self.assertRefusedBeforeAnyChange(message)
                self.assertFalse((self.root / 'opt/cuenca-control/releases').exists() and
                                 os.listdir(self.root / 'opt/cuenca-control/releases'))

    def test_refuses_a_digest_mismatch_a_link_and_a_non_archive(self):
        self.control(artifact_sha256='1' * 64)
        self.assertRefusedBeforeAnyChange('digest mismatch')
        (self.payload / ci.ARTIFACT).write_bytes(b'not a tar')
        self.control(artifact_sha256=hashlib.sha256(b'not a tar').hexdigest())
        self.assertRefusedBeforeAnyChange('not a readable gzip tar')
        real = self.payload / 'real.tar.gz'
        self.control(artifact_sha256=artifact(real))
        (self.payload / ci.ARTIFACT).unlink()
        (self.payload / ci.ARTIFACT).symlink_to(real)
        with self.assertRaises(OSError):
            self.install()
        self.assertEqual(self.systemctl(), [])

    def test_an_installed_release_is_immutable(self):
        base = self.root / 'opt/cuenca-control/releases' / self.digest
        (base / 'bin').mkdir(parents=True)
        (base / 'cuenca-source.json').write_text('{"revision": "other"}')
        self.assertRefusedBeforeAnyChange('immutable control release differs')

    def test_refuses_a_host_installation(self):
        (self.root / 'etc/cuenca').mkdir()
        for role, message in (('worker', 'host service installation'), (None, 'host service installation')):
            with self.subTest(role=role):
                (self.root / 'etc/cuenca/config.json').write_text(json.dumps({'role': role}))
                self.assertRefusedBeforeAnyChange(message)
                self.assertEqual(self.calls, [])

    def test_refuses_an_invalid_controller_configuration_and_another_installation(self):
        self.answers['unshare'] = (1, 'cuenca-controller: unknown field\n')
        self.assertRefusedBeforeAnyChange('configuration is not valid: cuenca-controller: unknown field')
        self.answers['unshare'] = (2, '')
        self.assertRefusedBeforeAnyChange('could not be checked')
        del self.answers['unshare']
        self.install()
        self.calls.clear()
        self.control(artifact_sha256=self.digest, instance_id='0f1d8c3e-2b7a-4c55-9e0f-0123456789ab')
        with self.assertRaisesRegex(ValueError, 'another control installation'):
            self.install()
        self.assertEqual(self.calls, [])
        for changes, message in ((dict(version=2), 'version 1'), (dict(instance_id='x'), 'UUID'),
                                 (dict(artifact_sha256='A' * 64), 'hexadecimal')):
            self.control(**dict(dict(artifact_sha256=self.digest), **changes))
            with self.assertRaisesRegex(ValueError, message):
                self.install()

    def test_the_wireguard_key_stays_on_the_state_volume(self):
        self.install()
        # A replaced machine with the old volume: the key step made a new key.
        link = self.root / 'etc/wireguard/cuenca.key'
        link.unlink()
        other = base64.b64encode(b'o' * 32).decode()
        link.write_text(other + '\n')
        self.calls.clear()
        with self.assertRaisesRegex(ValueError, 'differs from the key on the state volume'):
            self.install()
        self.assertEqual([call for call in self.calls if call[:2] == ['systemctl', 'stop']], [])
        link.unlink()
        self.install()
        self.assertEqual(os.readlink(link), str(ci.WIREGUARD_KEY))
        self.assertIn('PrivateKey = ' + KEY, (self.root / 'etc/wireguard/cuenca.conf').read_text())

    def test_a_new_empty_volume_gets_the_new_key_of_the_key_step(self):
        self.install()
        # The VM stays and gets a new empty volume: its link to the volume key dangles.
        volume = self.root / 'var/lib/cuenca-control'
        link = self.root / 'etc/wireguard/cuenca.key'
        (volume / 'wireguard/cuenca.key').unlink()
        (volume / 'wireguard').rmdir()
        link.unlink()
        link.symlink_to(volume / 'wireguard/cuenca.key')
        fresh = base64.b64encode(b'n' * 32).decode()
        tools = self.root.parent / 'tools'
        tools.mkdir()
        (tools / 'wg').write_text('#!/bin/sh\ntest "$1" = genkey && echo %s || echo public\n' % fresh)
        (tools / 'wg').chmod(0o755)
        script = cluster_install.CONTROL_KEY_SCRIPT.replace('/etc/wireguard', str(self.root / 'etc/wireguard'))
        script = script.replace('/var/lib/cuenca-control', str(volume))
        result = subprocess.run(['sh', '-c', script], capture_output=True, text=True,
                                env=dict(os.environ, PATH='%s:%s' % (tools, os.environ['PATH'])))
        self.assertEqual((result.returncode, result.stdout), (0, 'public\n'), result.stderr)
        self.install()
        self.assertEqual(os.readlink(link), str(ci.WIREGUARD_KEY))
        self.assertEqual((volume / 'wireguard/cuenca.key').read_text(), fresh + '\n')

    def test_a_node_without_a_wireguard_key_is_refused(self):
        (self.root / 'etc/wireguard/cuenca.key').unlink()
        self.assertRefusedBeforeAnyChange('no WireGuard key')


class AccountTests(unittest.TestCase):
    def lookups(self, users=(), groups=()):
        def find(items, field, value):
            for item in items:
                if getattr(item, field) == value:
                    return item
            raise KeyError(value)
        return (patch.object(ci.pwd, 'getpwnam', side_effect=lambda v: find(users, 'pw_name', v)),
                patch.object(ci.pwd, 'getpwuid', side_effect=lambda v: find(users, 'pw_uid', v)),
                patch.object(ci.grp, 'getgrnam', side_effect=lambda v: find(groups, 'gr_name', v)),
                patch.object(ci.grp, 'getgrgid', side_effect=lambda v: find(groups, 'gr_gid', v)))

    def run_with(self, users=(), groups=()):
        calls = []
        patches = self.lookups(users, groups)
        for item in patches:
            item.start()
            self.addCleanup(item.stop)
        ci.ensure_account('cuenca-controller', 10002, lambda args, **kwargs: calls.append(args))
        return calls

    def test_creates_a_locked_system_account_with_the_fixed_id(self):
        calls = self.run_with()
        self.assertEqual(calls[0], ['groupadd', '--system', '--gid', '10002', 'cuenca-controller'])
        self.assertEqual(calls[1][:6], ['useradd', '--system', '--uid', '10002', '--gid', '10002'])
        self.assertIn('/usr/sbin/nologin', calls[1])

    def test_keeps_the_existing_account_and_refuses_another(self):
        user = SimpleNamespace(pw_name='cuenca-controller', pw_uid=10002, pw_gid=10002, pw_shell='/usr/sbin/nologin')
        group = SimpleNamespace(gr_name='cuenca-controller', gr_gid=10002, gr_mem=[])
        self.assertEqual(self.run_with([user], [group]), [])
        for users, groups in (([SimpleNamespace(user.__dict__ | {'pw_name': 'other'})], [group]),
                              ([user], [SimpleNamespace(group.__dict__ | {'gr_gid': 10005})]),
                              ([SimpleNamespace(user.__dict__ | {'pw_shell': '/bin/sh'})], [group]),
                              ([user], [SimpleNamespace(group.__dict__ | {'gr_mem': ['someone']})])):
            with self.subTest(users=users, groups=groups), self.assertRaises(ValueError):
                self.run_with(users, groups)


if __name__ == '__main__':
    unittest.main()
