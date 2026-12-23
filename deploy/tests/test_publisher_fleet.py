from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
"""The cache service installation reconciles its hosts and certificates through the control node only."""
import io
import json
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT/'host'))
sys.path.insert(0, str(ROOT/'scripts'))
sys.path.insert(0, str(ROOT/'tests'))
import identity_fixture
import publisher_fleet as p

CONTROL = '00000000-0000-4000-8000-000000000100'
HEAD = '00000000-0000-4000-8000-000000000101'
WORKER = '00000000-0000-4000-8000-000000000102'


def service():
    return dict(listen='10.79.0.10:8096', allow_cidr='10.79.0.0/24',
                stores={'private': dict(endpoint='https://' + 'a'*32 + '.r2.cloudflarestorage.com', bucket='private-cache',
                                        credentials_file='/config/credentials.json')}, build_records_store='private',
                projects={'rh': {'store': 'private', 'scope': 'owner/repo', 'revision_maps': True, 'platform_independent': False}})


class CacheServiceFleetTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(); self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        self.nodes = {'control': dict(id=100, instance_id=CONTROL, role='control', overlay_ipv4='10.79.0.9'),
                      'head': dict(id=101, instance_id=HEAD, role='worker', overlay_ipv4='10.79.0.10', max_running_attempts=1,
                                   preparation=dict(max_preparations=1)),
                      'worker-01': dict(id=102, instance_id=WORKER, role='worker', overlay_ipv4='10.79.0.11')}
        # A deployed.json runtime record includes deployment toolchains.
        self.release = dict(image='sha256:'+'c'*64, toolchains=TABLE, toolchain_set=SET,
                            architecture='amd64')
        # The control node has no runtime: the operator's deployed release names the environment.
        (self.root/'deployed.json').write_text(json.dumps(dict(release=self.release, inputs_sha256='0'*64, commit=None,
                                                               path=None, dirty=True)))
        self.installed = None
        self.calls = []
        # The certificates that the installer's inspection recorded.
        self.certificates = identity_fixture.machines(['head', 'worker-01'])
        (self.root/'service-certificates.json').write_text(json.dumps(self.certificates))

        def ssh(node, args, **kwargs):
            operation = args[-1]; request = json.loads(kwargs['input'])
            self.calls.append((node, operation, request))
            answer = dict(config=self.installed) if operation == 'inspect' else dict(service='cuenca-cache.service')
            return SimpleNamespace(stdout=json.dumps(answer).encode())
        self.fleet = SimpleNamespace(state=self.root, inventory=lambda: self.nodes, check_guard=lambda: None, ssh=ssh,
                                     cache_service=service)
        self.enterContext(patch('sys.stdout', io.StringIO()))

    def initialized(self):
        """The control node has an installed cache service (its cache.json)."""
        self.installed = p.inventory_config(service(), self.nodes, 'control', self.release, self.certificates)

    def test_first_apply_leaves_an_uninitialized_service_pending(self):
        result = p.reconcile_configured(self.fleet, nodes=self.nodes, unavailable={'worker-01'})
        self.assertEqual(result, dict(configured=False, node='control', pending=p.INITIALIZE))
        self.assertEqual([call[1] for call in self.calls], ['inspect'])

    def test_explicit_installation_initializes_with_credentials(self):
        credential = json.dumps(dict(access_key='a', secret_key='s')).encode()
        result = p.reconcile_configured(self.fleet, require=True, nodes=self.nodes, credentials={"/config/credentials.json": credential})
        self.assertEqual([call[1] for call in self.calls], ['inspect', 'install'])
        request = self.calls[-1][2]
        self.assertEqual(request['credentials'], {'/config/credentials.json': dict(access_key='a', secret_key='s')})
        # Every member is new to the service: each answers the readiness probe.
        self.assertEqual(request['probe'], ['head', 'worker-01'])
        self.assertTrue(result['configured'])

    def test_stores_share_or_separate_credentials_without_copying_project_data(self):
        configured = service()
        configured['stores']['public'] = dict(configured['stores']['private'], bucket='public-cache', public=True, region='eu-west-2')
        configured['stores']['other'] = dict(endpoint='https://objects.example.org', bucket='other-cache',
                                           credentials_file='/config/other-credentials.json')
        configured['projects']['rh']['store'] = 'public'
        self.fleet.cache_service = lambda: configured
        credentials = {installed: json.dumps(dict(access_key=key, secret_key='s')).encode()
                       for installed, key in [('/config/credentials.json', 'a'), ('/config/other-credentials.json', 'b')]}
        p.reconcile_configured(self.fleet, require=True, nodes=self.nodes, credentials=credentials)
        request = self.calls[-1][2]
        self.assertEqual(set(request['credentials']), set(credentials))
        self.assertEqual(request['credentials']['/config/other-credentials.json']['access_key'], 'b')
        self.assertEqual(request['config']['projects']['rh']['store'], 'public')
        self.assertEqual(request['config']['build_records_store'], 'private')
        self.assertEqual(request['config']['stores'], configured['stores'])
        self.assertNotIn('public', request['config']['projects']['rh'])
        # Exercise the control-side write and a repeat with installed credentials.
        import control_install
        import publisher_config
        config_root = self.root / 'installed-config'
        current = self.root / 'current'
        current.symlink_to('release')
        for target, name, value in [(p, 'CONTROL_CURRENT', current),
                                     (publisher_config, 'CACHE_CONFIG', config_root),
                                     (control_install, 'CACHE_STATE', self.root / 'cache-state'),
                                     (control_install, 'CATALOG', self.root / 'catalog')]:
            self.enterContext(patch.object(target, name, value))
        self.enterContext(patch.object(p.os, 'geteuid', return_value=0))
        self.enterContext(patch.object(p.os, 'chown'))
        self.enterContext(patch.object(p, 'trusted', side_effect=lambda path, directory=False: Path(path)))
        run = self.enterContext(patch.object(p, 'control_run', return_value=SimpleNamespace(returncode=0)))
        self.enterContext(patch.object(p.subprocess, 'run', return_value=SimpleNamespace(returncode=0)))
        probes = self.enterContext(patch.object(publisher_config, 'wait_publisher'))
        self.enterContext(patch.object(control_install, 'CONTROLLER_CONFIG', self.root))
        controller = self.root / 'controller.json'
        with self.assertRaisesRegex(ValueError, 'apply --full'):
            p.remote('install', request)
        controller.write_text(json.dumps(dict(cache_service=dict(url='https://127.0.0.1:8098'))))
        with self.assertRaisesRegex(ValueError, 'apply --full'):
            p.remote('install', request)
        self.assertFalse(config_root.exists())
        controller.write_text(json.dumps(dict(cache_service=dict(url='https://' + request['config']['export_listen']))))
        p.remote('install', request)
        for installed, value in request['credentials'].items():
            path = config_root / Path(installed).name
            self.assertEqual(json.loads(path.read_text()), value)
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        # The export API trusts the controller's certificate as the role controller.
        self.assertEqual(json.loads((config_root / 'export-trust.json').read_text()),
                         [dict(name='control/controller', role='controller', certificate=self.certificates['control']['controller'])])
        # Each probe calls a host as the cache service (role cache) and trusts exactly that host's certificate.
        identity = control_install.IDENTITY / 'cache'
        self.assertEqual([call.args[0] for call in probes.call_args_list], ['https://10.79.0.10:8090', 'https://10.79.0.11:8090'])
        self.assertEqual([call.args[3:] for call in probes.call_args_list],
                         [((identity / 'key.pem', identity / 'cert.pem'), self.certificates[name]['host']) for name in ('head', 'worker-01')])
        # The check reads the identity at its place in the unit.
        self.assertIn((identity, '/config/identity'), run.call_args.args[1])
        self.assertTrue((config_root / 'identity').is_dir())
        del request['credentials']
        p.remote('install', request)
        self.assertEqual(json.loads((config_root / 'cache.json').read_text()), request['config'])

    def test_installed_service_failures_are_not_pending(self):
        self.initialized()
        failing = self.fleet.ssh

        def ssh(node, args, **kwargs):
            if args[-1] == 'install':
                raise RuntimeError('the control node refused the installation')
            return failing(node, args, **kwargs)
        self.fleet.ssh = ssh
        with self.assertRaisesRegex(RuntimeError, 'refused'):
            p.reconcile_configured(self.fleet, nodes=self.nodes)

    def test_the_staged_configuration_replaces_cache_json_only_after_its_check(self):
        source = Path(p.__file__).read_text()
        self.assertLess(source.index("'check', '--config', '/config/' + staged.name"),
                        source.index("os.replace(staged, config_root / 'cache.json')"))

    def test_reconcile_installs_the_current_membership_through_the_control_node(self):
        self.initialized()
        result = p.reconcile_configured(self.fleet, nodes=self.nodes)
        self.assertEqual(result['enrolled'], ['head', 'worker-01'])
        self.assertEqual([call[1] for call in self.calls], ['inspect', 'install'])
        self.assertTrue(all(call[0] == self.nodes['control'] for call in self.calls))
        request = self.calls[-1][2]
        self.assertEqual(set(request), {'config', 'trust', 'probe'})
        self.assertEqual(request['trust'], [dict(name='control/controller', role='controller',
                                                 certificate=self.certificates['control']['controller'])])
        config = request['config']
        self.assertEqual(config['hosts']['worker-01'], dict(url='https://10.79.0.11:8090', certificate=self.certificates['worker-01']['host'],
                                                            instance_id=WORKER))
        self.assertNotIn('control', config['hosts'])
        self.assertEqual(config['controller'], dict(url='https://127.0.0.1:8095', certificate=self.certificates['control']['controller']))
        self.assertEqual(config['identity'], dict(key='/config/identity/key.pem', certificate='/config/identity/cert.pem'))
        self.assertEqual((config['export_listen'], config['export_trust']), ('127.0.0.1:8101', '/config/export-trust.json'))
        self.assertNotIn('token', json.dumps(config))
        self.assertEqual(config['version'], 2)
        self.assertEqual(config['toolchains'], TABLE)
        self.assertEqual(config['platform'], 'x86_64-unknown-linux-gnu')
        self.assertEqual(config['heads'], ['head'])
        self.assertEqual((config['listen'], config['projects']), (service()['listen'], service()['projects']))
        self.assertNotIn('tokens', result)
        # An apply that changes the environment gives its release: deployed.json changes only after this step.
        applied = dict(self.release, toolchains={PIN:dict(TABLE[PIN],sha256='f' * 64)})
        p.reconcile_configured(self.fleet, nodes=self.nodes, release=applied)
        self.assertEqual(self.calls[-1][2]['config']['toolchains'], applied['toolchains'])

    def test_unavailable_unchanged_worker_keeps_its_capability_without_a_probe(self):
        self.initialized()
        p.reconcile_configured(self.fleet, nodes=self.nodes, unavailable={'worker-01'})
        self.assertEqual(self.calls[-1][2]['probe'], ['head'])

    def test_first_installation_needs_the_bucket_credential(self):
        with self.assertRaisesRegex(ValueError, 'needs the secret bucket-credentials.json'):
            p.reconcile_configured(self.fleet, require=True, nodes=self.nodes)
        self.assertEqual([call[1] for call in self.calls], ['inspect'])

    def test_bucket_credential_travels_only_in_the_install_request(self):
        self.initialized()
        credential = json.dumps(dict(access_key='a', secret_key='s')).encode()
        result = p.reconcile_configured(self.fleet, nodes=self.nodes, credentials={"/config/credentials.json": credential})
        request = self.calls[-1][2]
        self.assertEqual(request['credentials'], {'/config/credentials.json': dict(access_key='a', secret_key='s')})
        self.assertNotIn('secret_key', json.dumps(result))

    def test_a_host_without_a_recorded_certificate_never_installs(self):
        self.initialized()
        del self.certificates['worker-01']
        (self.root/'service-certificates.json').write_text(json.dumps(self.certificates))
        with self.assertRaisesRegex(ValueError, 'no recorded certificate of the service host on worker-01'):
            p.reconcile_configured(self.fleet, nodes=self.nodes)
        self.assertFalse(any(call[1] == 'install' for call in self.calls))

    def test_inventory_uses_installation_identities_and_the_control_node(self):
        identity = 'b66e7fef-1d20-410b-8238-1bff998882a4'
        self.nodes['external'] = dict(instance_id=identity, role='worker', overlay_ipv4='10.79.0.12')
        self.certificates['external'] = dict(host=identity_fixture.certificate('host', 'external'))
        config = p.inventory_config(service(), self.nodes, 'control', self.release, self.certificates)
        self.assertEqual(config['hosts']['external']['instance_id'], identity)
        # A provider server ID alone never stands in for an installation identity.
        self.nodes['external'] = dict(id=103, role='worker', overlay_ipv4='10.79.0.12')
        with self.assertRaisesRegex(ValueError, 'installation identity'):
            p.inventory_config(service(), self.nodes, 'control', self.release, self.certificates)
        del self.nodes['external']
        with self.assertRaises((ValueError, KeyError)):
            p.inventory_config(service(), self.nodes, 'another-control', self.release, self.certificates)
        with self.assertRaisesRegex(ValueError, 'runs on the control node'):
            p.inventory_config(service(), self.nodes, 'head', self.release, self.certificates)
        with self.assertRaises(ValueError):
            p.inventory_config(service(), self.nodes, 'control', dict(self.release, architecture='riscv64'), self.certificates)

    def test_control_programs_run_as_their_user_without_network(self):
        with patch.object(p.subprocess, 'run', return_value=SimpleNamespace(returncode=0)) as run:
            p.control_run(10003, [('/etc/cuenca-cache', '/config')], [('/var/lib/cuenca-control/cache', '/state')],
                          ['/opt/cuenca-control/current/bin/cuenca-cache', 'check'], 120)
        argv = run.call_args.args[0]
        self.assertEqual(argv[:5], ['unshare', '--mount', '--net', '--propagation', 'private'])
        script = argv[8]
        self.assertIn('mount --bind -o ro "$1" "$2"', script)
        self.assertIn('mount --bind "$3" "$4"', script)
        self.assertIn('--reuid=10003', script)
        self.assertEqual(argv[-6:], ['/etc/cuenca-cache', '/config', '/var/lib/cuenca-control/cache', '/state',
                                     '/opt/cuenca-control/current/bin/cuenca-cache', 'check'])

    def test_explicit_enrollment_rejects_unknown_and_duplicate_nodes(self):
        for names in (['missing'], ['control'], ['worker-01', 'worker-01']):
            with self.assertRaises(ValueError):
                p.enroll(self.fleet, names)
        self.assertFalse(self.calls)


if __name__ == '__main__':
    unittest.main()
