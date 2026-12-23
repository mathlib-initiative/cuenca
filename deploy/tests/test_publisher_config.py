from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
import copy
import json
import os
import urllib.error
from pathlib import Path
import shutil
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0,str(Path(__file__).resolve().parents[1]/'host'))
sys.path.insert(0,str(Path(__file__).resolve().parents[1]/'scripts'))
import cache_service_config as service_config
import publisher_config as p

EXTERNAL = 'b66e7fef-1d20-410b-8238-1bff998882a4'
OTHER = '00000000-0000-4000-8000-000000000123'


class PublisherConfiguration(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory();self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.destination = dict(endpoint='https://'+'a'*32+'.r2.cloudflarestorage.com', bucket='private-cache')
        self.public = dict(destinations=[self.destination])

    def service(self, **projects):
        return dict(listen='10.79.0.10:8096', allow_cidr='10.79.0.0/24',
                    stores={'private': dict(self.destination, credentials_file='/config/credentials.json')},
                    build_records_store='private',
                    projects=projects or {'rh': {'store': 'private', 'scope': 'leanprover-community/riemann-hypothesis',
                                                'revision_maps': True, 'platform_independent': True}})

    def test_region_is_a_service_setting_only(self):
        service = self.service()
        store = service['stores']['private']
        original = service_config.operator_policy(service)
        store['region'] = 'eu-west-2'
        self.assertEqual(service_config.validate_service(service)['stores']['private']['region'], 'eu-west-2')
        self.assertEqual(service_config.operator_policy(service), original)
        for region in (None, False, 1, '', 'eu west', 'eu-west-2/', 'west\n'):
            store['region'] = region
            with self.subTest(region=region), self.assertRaisesRegex(ValueError, 'region'):
                service_config.validate_service(service)

    def test_operator_policy_is_public_and_every_setting_is_required(self):
        policy = service_config.operator_policy(service_config.validate_service(self.service()))
        self.assertEqual(policy, dict(self.public, version=1))
        for field in service_config.SERVICE_FIELDS:
            value = self.service(); del value[field]
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, 'fields'):
                service_config.validate_service(value)
        for field, value in [('endpoint', 'http://cache.example.org'), ('endpoint', 'https://user@cache.example.org'),
                             ('bucket', 'INVALID'), ('credentials_file', '/secret/key'),
                             ('credentials_file', '/config/cache.json'), ('public', 'yes')]:
            service = self.service()
            service['stores']['private'][field] = value
            with self.subTest(field=field, value=value), self.assertRaises(ValueError):
                service_config.validate_service(service)
        for change in ({'scope': 'a/../b'}, {'store': 'missing'}, {'revision_maps': False}, {'scope': 'not-a-repository'}):
            service = self.service()
            service['projects']['rh'].update(change)
            with self.subTest(change=change), self.assertRaises(ValueError):
                service_config.validate_service(service)
        service = self.service()
        service['stores']['private']['endpoint'] = 'https://s3.us-east-1.amazonaws.com'
        service_config.validate_service(service)

    def test_large_catalog_and_host_policy(self):
        service = self.service()
        for i in range(40):
            name = f'package-{i}'
            service['stores'][name] = dict(service['stores']['private'], bucket=name)
            service['projects'][name] = dict(service['projects']['rh'], scope=f'owner/{name}', store=name)
            service['projects'][name + '-sibling'] = dict(service['projects'][name])
        host = service_config.operator_policy(service_config.validate_service(service))
        self.assertEqual(len(host['destinations']), 41)
        with patch.object(p, 'HOST_POLICY_BYTES', len(json.dumps(host, indent=2)) + 1):
            with self.assertRaisesRegex(ValueError, 'too large'):
                service_config.operator_policy(service)

    def test_monorepo_uses_one_publication_destination(self):
        service = self.service()
        service['stores']['other'] = dict(service['stores']['private'], bucket='another-cache')
        original = service['projects']['rh']
        service['projects']['second'] = dict(original)
        service_config.validate_service(service)
        for change in (dict(scope=original['scope'].upper()), dict(store='other'), dict(platform_independent=False)):
            service['projects']['second'] = dict(original, **change)
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, 'identical'):
                service_config.validate_service(service)

    def test_the_read_gateway_takes_no_port_of_the_control_node(self):
        import contracts
        self.assertEqual(contracts.CONTROL_PORTS, {8095, 8097, 8098, 8101})
        # The read gateway's usual port and another free one stay valid, also with a leading zero.
        for port in ('8096', '8099', '8100', '08096', '1024', '65535'):
            service = self.service()
            service['listen'] = '10.79.0.10:' + port
            with self.subTest(port=port):
                service_config.validate_service(service)
        # The reserved ports are refused as numbers: a leading zero names the same port.
        for port in ('8095', '8097', '8098', '8101', '08098', '008101', '0000008095'):
            service = self.service()
            service['listen'] = '10.79.0.10:' + port
            with self.subTest(port=port), self.assertRaisesRegex(ValueError, 'read gateway: port %d is reserved' % int(port)):
                service_config.validate_service(service)
        # Other text is no port: signs, spaces, non-ASCII digits, out of range.
        for port in ('', '+8096', ' 8096', '8096 ', '٨٠٩٦', '²', '1023', '65536', '0', '9' * 17, '80.96'):
            service = self.service()
            service['listen'] = '10.79.0.10:' + port
            with self.subTest(port=port), self.assertRaisesRegex(ValueError, 'private IPv4 address and port'):
                service_config.validate_service(service)

    def test_credential_files_take_no_name_of_the_configuration_directory(self):
        # The files and mount points of the installation, and the token files of earlier releases.
        for name in ('cache.json', 'cache.next.json', 'export-trust.json', 'identity', 'native-lake-cache',
                     'controller-token', 'export-token', 'hosts'):
            self.assertIn(name, p.RESERVED_CONFIG_NAMES)
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, 'credential under /config'):
                p.credential_secret('/config/' + name)
        for path in ('/config/', '/config/.hidden', '/config/a/b', '/secret/credentials.json', None):
            with self.subTest(path=path), self.assertRaisesRegex(ValueError, 'credential under /config'):
                p.credential_secret(path)
        self.assertEqual(p.credential_secret('/config/credentials.json'), 'bucket-credentials.json')
        self.assertEqual(p.credential_secret('/config/other-credentials.json'), 'other-credentials.json')

    def test_project_store_selects_publication_and_private_records_stay_private(self):
        sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'scripts'))
        from deployment import Deployment
        from publisher_fleet import inventory_config
        policy = json.loads((Path(__file__).resolve().parents[2] / 'examples/deployment/policy-reference.json').read_text())
        policy['projects'] = {'rh': policy['projects']['rh']}
        (self.root / 'policy.json').write_text(json.dumps(policy))
        service = self.service()
        service['stores']['public'] = dict(service['stores']['private'], bucket='example-public-cache', public=True)
        service['projects']['rh']['store'] = 'public'
        (self.root / 'cache-service.json').write_text(json.dumps(service))
        configured = Deployment(self.root).cache_service()
        certificates = {'control': {'controller': 'controller certificate'}}
        config = inventory_config(configured, {'control': {'role': 'control'}}, 'control',
                                  {'architecture': 'amd64', 'toolchains': TABLE}, certificates)
        self.assertEqual(config['stores'], service['stores'])
        self.assertEqual(config['projects']['rh']['store'], 'public')
        self.assertEqual(config['build_records_store'], 'private')
        self.assertEqual(p.credential_files(service), {'/config/credentials.json': 'bucket-credentials.json'})
        destinations = service_config.operator_policy(service)['destinations']
        self.assertEqual([entry['bucket'] for entry in destinations], ['example-public-cache', 'private-cache'])
        for change in ('records', 'no-revisions', 'duplicate-store', 'missing-store'):
            value = copy.deepcopy(service)
            if change == 'records': value['build_records_store'] = 'public'
            elif change == 'no-revisions': value['projects']['rh'].update(revision_maps=False, platform_independent=False)
            elif change == 'duplicate-store': value['stores']['public']['bucket'] = 'private-cache'
            else: value['projects']['rh']['store'] = 'absent'
            with self.subTest(change=change), self.assertRaises(ValueError):
                service_config.validate_service(value)
        for endpoint in (service['stores']['private']['endpoint'] + ':443',
                         service['stores']['private']['endpoint'].upper()):
            duplicate = copy.deepcopy(service)
            duplicate['stores']['public'].update(endpoint=endpoint, bucket='private-cache')
            with self.subTest(endpoint=endpoint), self.assertRaisesRegex(ValueError, 'distinct'):
                service_config.validate_service(duplicate)
        service['stores']['public']['credentials_file'] = '/config/public-credentials.json'
        self.assertEqual(p.credential_files(service), {'/config/credentials.json': 'bucket-credentials.json',
                                                       '/config/public-credentials.json': 'public-credentials.json'})

    def test_projects_do_not_change_the_host_policy_and_match_native_projects(self):
        service = service_config.validate_service(self.service(
            rh={'store': 'private', 'scope': 'cuenca/rh/base', 'revision_maps': False, 'platform_independent': False},
            tauceti={'store': 'private', 'scope': 'TauCetiProject/TauCeti', 'revision_maps': True, 'platform_independent': False}))
        policy = service_config.operator_policy(service)
        self.assertEqual(policy, dict(self.public, version=1))
        service_config.check_projects(service, ['rh', 'tauceti'])
        for native in (['rh'], ['rh', 'tauceti', 'third']):
            with self.subTest(native=native), self.assertRaisesRegex(ValueError, 'differ'):
                service_config.check_projects(service, native)
        service = service_config.validate_service(self.service(a={'store': 'private', 'scope': 'x/y/z', 'revision_maps': False, 'platform_independent': False},
                                                  b={'store': 'private', 'scope': 'u/v/w', 'revision_maps': False, 'platform_independent': False}))
        self.assertEqual(service_config.operator_policy(service), policy)

    def fixture_payload(self):
        payload = self.root/'payload';payload.mkdir()
        (payload/'cache-publisher.json').write_text(json.dumps(dict(self.public,version=1,instance_id=OTHER)))
        return payload,dict(instance_id=OTHER,native_cache_publisher=True,native_cache_outbox=True,toolchains=HOST_TABLE)

    def test_payload_requires_matching_environment_and_outbox(self):
        payload,config = self.fixture_payload()
        p.check_payload(payload,config)
        with self.assertRaises(ValueError):p.check_payload(payload,dict(config,instance_id=EXTERNAL))
        with self.assertRaises(ValueError):p.check_payload(payload,dict(config,native_cache_outbox=False))
        self.assertEqual(p.arguments({}),[])
        with self.assertRaises(ValueError):p.arguments({'native_cache_publisher':1})
        # The policy alone turns on the outbox routes; the cache service calls them with its certificate.
        self.assertEqual(p.arguments(config),['--publisher-config','/config/cache-publisher.json'])

    def test_growth_refuses_policy_change(self):
        payload,config = self.fixture_payload()
        installed = self.root/'installed';installed.mkdir()
        shutil.copy(payload/'cache-publisher.json',installed/'cache-publisher.json')
        p.check_growth(payload,installed,config)
        (installed/'cache-publisher.json').write_text('{}')
        with self.assertRaisesRegex(ValueError,'drained'):p.check_growth(payload,installed,config)

    def test_host_policy_binds_the_installation_identity(self):
        policy=dict(self.public,version=1)
        self.assertEqual(p.host_policy(policy,{'instance_id':EXTERNAL})['instance_id'],EXTERNAL)
        # A provider's server ID is not an installation identity, also not beside one.
        self.assertEqual(p.host_policy(policy,{'id':123,'instance_id':EXTERNAL})['instance_id'],EXTERNAL)
        for node in ({},{'id':123},{'id':0},{'id':'../123'},
                     {'instance_id':'provider:123'},{'instance_id':''},{'instance_id':EXTERNAL.upper()},
                     {'instance_id':'external:'+EXTERNAL},{'instance_id':'not-a-uuid'},
                     {'instance_id':'00000000-0000-0000-0000-000000000000'},{'instance_id':'{'+EXTERNAL+'}'}):
            with self.subTest(node=node),self.assertRaises(ValueError):p.host_policy(policy,node)

    def test_payload_requires_policy_for_the_exact_installation(self):
        payload,config = self.fixture_payload()
        config['instance_id'] = EXTERNAL
        with self.assertRaisesRegex(ValueError, 'differs from host instance'):
            p.check_payload(payload,config)
        policy = p.host_policy(dict(self.public,version=1),config)
        (payload/'cache-publisher.json').write_text(json.dumps(policy))
        p.check_payload(payload,config)

    def test_installation_waits_for_the_publisher_host_api(self):
        cfg = dict(native_cache_publisher=True,overlay_ipv4='10.79.0.11')
        etc = self.root/'etc';(etc/'identity').mkdir(parents=True)
        (etc/'identity/cert.pem').write_text('own certificate')
        with patch.object(p,'locate_probe',return_value={}) as probe:
            p.wait_ready(cfg,TABLE,etc)
            # The machine calls its own host service at its own address with its own identity (role admin).
            url,key,timeout,identity,receiver = probe.call_args.args
            self.assertEqual(url,'https://10.79.0.11:8090')
            self.assertLessEqual(timeout,3)
            self.assertEqual(identity,(etc/'identity/key.pem',etc/'identity/cert.pem'))
            self.assertEqual(receiver,'own certificate')
        with patch.object(p,'locate_probe',side_effect=ConnectionError), \
             patch.object(p.time,'monotonic',side_effect=[0,0,31]):
            with self.assertRaisesRegex(ValueError,'did not answer in 30 seconds'):p.wait_ready(cfg,TABLE,etc)
        # A host busy with another publisher operation answers 503; the wait tries again.
        busy = urllib.error.HTTPError('https://10.79.0.11:8090',503,'busy',{},None)
        with patch.object(p,'locate_probe',side_effect=[busy,{},{}]) as probe, patch.object(p.time,'sleep'):
            p.wait_ready(cfg,TABLE,etc)
            self.assertEqual(probe.call_count,1+len(TABLE))
        # Another answer fails at once.
        with patch.object(p,'locate_probe',return_value={'x':1}) as probe, self.assertRaisesRegex(ValueError,'other than'):
            p.wait_ready(cfg,TABLE,etc)
        self.assertEqual(probe.call_count,1)
        with patch.object(p,'locate_probe') as probe:
            p.wait_ready(dict(cfg,native_cache_publisher=False),TABLE,etc)
            probe.assert_not_called()

    def test_catalog_belongs_to_the_cache_service_without_following_links(self):
        catalog = self.root/'catalog';(catalog/'rh').mkdir(parents=True)
        (catalog/'rh'/'profile.json').write_text('{}');(catalog/'rh'/'profile.json').chmod(0o600)
        with patch.object(os,'fchown') as chown:
            p.own_catalog(catalog,os.getuid())
        self.assertEqual((catalog/'rh'/'profile.json').stat().st_mode&0o777,0o644)
        self.assertEqual(chown.call_count,3)
        # The service can replace a file with a link after root listed it.
        outside = self.root/'outside';outside.write_text('');outside.chmod(0o600)
        opened = os.open
        def replace(path,flags,*args,**kwargs):
            if path == 'profile.json':
                (catalog/'rh'/'profile.json').unlink();(catalog/'rh'/'profile.json').symlink_to(outside)
            return opened(path,flags,*args,**kwargs)
        with patch.object(os,'fchown'),patch.object(p.os,'open',replace),self.assertRaisesRegex(ValueError,'cannot be opened'):
            p.own_catalog(catalog,os.getuid())
        self.assertEqual(outside.stat().st_mode&0o777,0o600)
        (catalog/'rh'/'profile.json').unlink()
        (catalog/'rh'/'link').symlink_to(self.root)
        with patch.object(os,'fchown'),self.assertRaisesRegex(ValueError,'holds a link'):p.own_catalog(catalog,os.getuid())


if __name__=='__main__':unittest.main()
